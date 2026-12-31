package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/testutil"
	"github.com/proshik/krill/internal/testutil/apimatrix"
)

type surfaceAction struct {
	panel, rest, tool, cli, level, modes string
}

func readActions(t *testing.T) []surfaceAction {
	t.Helper()
	docs, err := apimatrix.Read(os.DirFS("../.."))
	if err != nil {
		t.Fatal(err)
	}
	// Merged taskmoor cards keep status: backlog. Also check Acceptance, even
	// in a source archive or a shallow CI checkout without merge history.
	var merged []string
	if _, err := os.Stat("../../.git"); err == nil {
		out, err := exec.CommandContext(t.Context(), "git", "log", "--first-parent", "--format=%(trailers:key=Task,valueonly)", "HEAD").Output()
		if err != nil {
			t.Fatal(err)
		}
		merged = strings.Fields(string(out))
	}
	var rows []surfaceAction
	seen := map[string]bool{}
	for _, doc := range docs {
		text, coverageFile := doc.Text, doc.Path
		refs := map[string]string{}
		for _, ref := range regexp.MustCompile(`(?m)^\[(KRL-\d{3,})\]: (\S+)$`).FindAllStringSubmatch(text, -1) {
			if seen[ref[1]] {
				t.Fatalf("duplicate task definition: %s", ref[1])
			}
			seen[ref[1]] = true
			refs[ref[1]] = ref[2]
		}
		for _, match := range regexp.MustCompile(`\[(KRL-\d{3,})\]`).FindAllStringSubmatch(text, -1) {
			if refs[match[1]] == "" {
				t.Fatalf("missing task reference: %s", match[1])
			}
		}
		cards := map[string]surfaceCard{}
		for id, path := range refs {
			card, err := readCard(coverageFile, id, path)
			if err != nil {
				t.Fatalf("%s (%s): %v", id, path, err)
			}
			card.merged = slices.Contains(merged, id)
			cards[id] = card
		}
		for _, row := range doc.Rows {
			c := row.Cells
			for j := 1; j <= 8; j++ {
				if c[j] == "" {
					t.Fatalf("%s:%d: empty column %d (use — for absent)", coverageFile, row.Line, j)
				}
				if c[j] == "—" {
					c[j] = ""
				} else if j >= 2 && j <= 5 && (!strings.HasPrefix(c[j], "`") || !strings.HasSuffix(c[j], "`")) {
					t.Fatalf("%s:%d: expected a backtick-quoted entry, got %q", coverageFile, row.Line, c[j])
				}
			}
			a := surfaceAction{strings.Trim(c[2], "`"), strings.Trim(c[3], "`"), strings.Trim(c[4], "`"), strings.Trim(c[5], "`"), c[6], c[7]}
			local := a.cli != "" && a.rest == "" && a.panel == ""
			_, route, _ := strings.Cut(a.rest, " ")
			memberAccess := (a.level == "members:read" || a.level == "members:manage") && a.modes == "S" &&
				(route == "/members" || strings.HasPrefix(route, "/members/"))
			if !slices.Contains([]string{"S", "SF", "SFR", "F", "local"}, a.modes) || (a.modes == "local") != local ||
				a.rest != "" && !api.Level(a.level).Valid() && !memberAccess || a.rest == "" && (a.level != "" || a.tool != "") ||
				c[1] == "" || a.panel+a.rest+a.cli == "" {
				t.Fatalf("%s:%d: invalid action %s", coverageFile, row.Line, c[1])
			}
			if err := a.boundary(coverageFile, c[8], cards); err != nil {
				t.Fatalf("%s:%d: %s: %v", coverageFile, row.Line, c[1], err)
			}
			rows = append(rows, a)
		}
	}
	return rows
}

type surfaceCard struct {
	ID, Status          string
	Touches             []string
	outstanding, merged bool
	context             string
}

func readCard(source, id, href string) (surfaceCard, error) {
	var card surfaceCard
	prefix := strings.Repeat("../", strings.Count(source, "/")) + "tasks/"
	name, ok := strings.CutPrefix(href, prefix)
	if !ok || !strings.HasPrefix(name, id+"-") || strings.ContainsAny(name, `/\`) || !strings.HasSuffix(name, ".md") {
		return card, fmt.Errorf("wrong task path %q", href)
	}
	raw, err := os.ReadFile("../../tasks/" + name)
	if err != nil {
		return card, err
	}
	header, body, _ := strings.Cut(strings.TrimPrefix(string(raw), "---\n"), "\n---\n")
	if err := yaml.Unmarshal([]byte(header), &card); err != nil {
		return card, err
	}
	if card.ID != id {
		return card, fmt.Errorf("links to %s instead of %s", card.ID, id)
	}
	_, card.context, _ = strings.Cut(body, "## Context\n")
	_, acceptance, _ := strings.Cut(body, "## Acceptance\n")
	acceptance, _, _ = strings.Cut(acceptance, "\n## ")
	card.outstanding = strings.Contains("\n"+acceptance, "\n- [ ] ")
	return card, nil
}

var gapOwner = regexp.MustCompile(`^Gap \[(KRL-\d{3,})\] \(([a-z_]+)\)$`)

func (a surfaceAction) boundary(fragment, note string, cards map[string]surfaceCard) error {
	kind, reason, _ := strings.Cut(note, ": ")
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("missing reason for %q", kind)
	}
	switch kind {
	case "Covered":
		if a.panel == "" || a.rest == "" || a.tool == "" || a.cli == "" {
			return fmt.Errorf("partial coverage needs a gap owner or explicit exception")
		}
	case "Exception":
		// Intentional boundaries (including local commands and fixed REST-only
		// Deploy) require separate review, not automatic promotion to parity.
	default:
		match := gapOwner.FindStringSubmatch(kind)
		if match == nil {
			return fmt.Errorf("expected Gap [KRL-NNN] (area), got %q", kind)
		}
		id, area := match[1], match[2]
		card, ok := cards[id]
		if !ok || card.Status != "backlog" || !card.outstanding || card.merged {
			return fmt.Errorf("%s must name an open task with outstanding acceptance", id)
		}
		for _, path := range []string{fragment, "internal/krillcli/cli/" + area + "*.go"} {
			if !slices.Contains(card.Touches, path) {
				return fmt.Errorf("%s does not own %s", id, path)
			}
		}
		if a.rest == "" {
			for route := range strings.SplitSeq(a.panel, "`, `") {
				if strings.Contains(card.context, "`"+route+"`") {
					return nil
				}
			}
			return fmt.Errorf("%s: no matching panel route in Context for %s", id, a.panel)
		}
		// For gaps in an existing remote API, check the operation as well
		// as the declared scope, so swapping the entire owner cell fails.
		var want string
		switch {
		case a.level == "provision":
			want = "provision"
		case strings.Contains(a.rest, " /link"), strings.HasSuffix(a.rest, "/link"), strings.HasSuffix(a.rest, "/egress"):
			want = "link"
		case a.tool == "krill_deploy", a.tool == "krill_reload":
			want = "remote_deploy"
		}
		if want != "" && area != want {
			return fmt.Errorf("%s: expected %s owner for %s, got %s", id, want, a.rest, area)
		}
	}
	return nil
}

type inventory map[string]bool

func (want inventory) drift(got inventory) string {
	var diff []string
	for key := range want {
		if !got[key] {
			diff = append(diff, "missing "+key)
		}
	}
	for key := range got {
		if !want[key] {
			diff = append(diff, "unexpected "+key)
		}
	}
	slices.Sort(diff)
	return strings.Join(diff, "\n")
}

func TestSurfaceDriftExamples(t *testing.T) {
	rows := readActions(t)
	stock := expectedMounts(rows, "S", true)
	for _, tc := range []struct {
		name, removed, added string
		want                 inventory
	}{
		{"tool swap", "krill_update_status", "krill_other_status", expectedTools(t, rows, "S")},
		{"fixed ingress grant", "", "krill_deploy", expectedTools(t, rows, "F")},
		{"REST method", "POST /api/v1/updates/install", "PUT /api/v1/updates/install", stock},
		{"new panel action", "", "POST /orgs/{orgID}/new", stock},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := maps.Clone(tc.want)
			delete(got, tc.removed)
			got[tc.added] = true
			diff := tc.want.drift(got)
			if !strings.Contains(diff, "unexpected "+tc.added) || tc.removed != "" && !strings.Contains(diff, "missing "+tc.removed) {
				t.Fatal(diff)
			}
		})
	}
	partial := surfaceAction{panel: "POST /example"}
	for _, note := range []string{"Covered: no clients", "Gap [KRL-999] (missing): missing client", "Exception: "} {
		if partial.boundary("", note, nil) == nil {
			t.Errorf("accepted %q", note)
		}
	}
	const index = "docs/internals/agent-api-coverage.md"
	if _, err := readCard(index, "KRL-999", "../../tasks/KRL-999-missing.md"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing task: %v", err)
	}
	if _, err := readCard("docs/internals/agent-api/apps.md", "KRL-070", "../../../tasks/nonexistent/../KRL-070-app-placement-api.md"); err == nil {
		t.Error("accepted a noncanonical card link")
	}
	if card, err := readCard(index, "KRL-070", "../../tasks/KRL-070-app-placement-api.md"); err != nil || card.outstanding {
		t.Errorf("expected completed placement acceptance even without git: %v", err)
	}
}

func TestSurfaceGapOwner(t *testing.T) {
	const fragment = "docs/internals/agent-api/link.md"
	egress := surfaceAction{rest: "PUT /apps/{ref}/egress", tool: "krill_app_set_egress", level: "write"}
	cards := map[string]surfaceCard{}
	for id, area := range map[string]string{"KRL-101": "provision", "KRL-102": "link"} {
		cards[id] = surfaceCard{ID: id, Status: "backlog", outstanding: true, Touches: []string{
			fragment, "internal/krillcli/cli/" + area + "*.go",
		}}
	}
	const owner = "Gap [KRL-102] (link): no CLI"
	if err := egress.boundary(fragment, owner, cards); err != nil {
		t.Fatal(err)
	}
	for note, want := range map[string]string{
		"Gap [KRL-101] (link): no CLI":      "KRL-101 does not own internal/krillcli/cli/link*.go",
		"Gap [KRL-101] (provision): no CLI": "expected link owner for PUT /apps/{ref}/egress",
	} {
		if err := egress.boundary(fragment, note, cards); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: expected %s, got %v", note, want, err)
		}
	}
	const other = "docs/internals/agent-api/data.md"
	if err := egress.boundary(other, owner, cards); err == nil || !strings.Contains(err.Error(), "does not own "+other) {
		t.Errorf("wrong fragment accepted: %v", err)
	}
	card := cards["KRL-102"]
	card.merged = true
	cards[card.ID] = card
	if egress.boundary(fragment, owner, cards) == nil {
		t.Error("accepted merged owner with outstanding acceptance")
	}
}

func TestPanelGapOwner(t *testing.T) {
	const fragment = "docs/internals/agent-api/domains.md"
	const route = "POST A/domains/{domainID}/basic-auth"
	action := surfaceAction{panel: route}
	cards := map[string]surfaceCard{
		"KRL-074": {Status: "backlog", outstanding: true, Touches: []string{fragment, "internal/krillcli/cli/domain_paths*.go"}, context: "`POST A/domains/{domainID}/exposure`"},
		"KRL-075": {Status: "backlog", outstanding: true, Touches: []string{fragment, "internal/krillcli/cli/domain_protection*.go"}, context: "`" + route + "`"},
	}
	if err := action.boundary(fragment, "Gap [KRL-075] (domain_protection): panel only", cards); err != nil {
		t.Fatal(err)
	}
	if err := action.boundary(fragment, "Gap [KRL-074] (domain_paths): panel only", cards); err == nil || !strings.Contains(err.Error(), "panel route") {
		t.Errorf("wrong owner in the same fragment: %v", err)
	}
}

const chiMethods = "CONNECT DELETE GET HEAD OPTIONS PATCH POST PUT QUERY TRACE"

func (routes inventory) mount(method, path string) {
	if method == "*" {
		// chi.Walk expands Handle into one entry per supported method.
		for m := range strings.FieldsSeq(chiMethods) {
			routes[m+" "+path] = true
		}
		return
	}
	routes[method+" "+path] = true
}

func expectedMounts(rows []surfaceAction, mode string, enabled bool) inventory {
	const o = "/orgs/{orgID}"
	const p = o + "/projects/{projID}"
	const e = p + "/environments/{envID}"
	prefix := map[byte]string{'O': o, 'P': p, 'E': e, 'A': e + "/apps/{appID}"}
	want := inventory{}
	for _, a := range rows {
		if !strings.Contains(a.modes, mode) {
			continue
		}
		if a.panel != "" {
			for route := range strings.SplitSeq(a.panel, "`, `") {
				method, path, _ := strings.Cut(route, " ")
				if len(path) > 0 && prefix[path[0]] != "" {
					path = prefix[path[0]] + path[1:]
				}
				want.mount(method, path)
			}
		}
		if enabled && a.rest != "" && !strings.Contains(a.rest, "/apps/{ref}") {
			method, path, _ := strings.Cut(a.rest, " ")
			if path == "/apps" {
				want.mount(method, "/api/v1/apps/")
				if mode == "S" { // chi Route("/apps") reports only its slash form.
					continue
				}
			}
			want.mount(method, "/api/v1"+path)
		}
	}
	if enabled || mode == "F" {
		want.mount("*", "/mcp")
		want.mount("*", "/mcp/*")
	}
	switch {
	case mode == "F" && !enabled: // Explicit NotFound handlers before the panel catch-all.
		want.mount("*", "/api/v1")
		want.mount("*", "/api/v1/*")
	case enabled && mode == "S":
		for _, m := range []string{"GET", "POST", "PUT"} {
			want.mount(m, "/api/v1/apps/*")
		}
	case enabled:
		want.mount("*", "/api/v1/*")
		if mode == "F" {
			want.mount("*", "/api/v1/apps/*")
		}
	}
	return want
}

func TestAgentSurface(t *testing.T) {
	rows := readActions(t)
	verbs := inventory{}
	for _, a := range rows {
		if _, verb, ok := strings.Cut(a.rest, "/apps/{ref}/"); ok {
			verbs[verb] = true
		}
	}
	// chi cannot enumerate a switch behind /*. Use the live vocabulary only
	// to detect new suffixes, never to infer a method, permission or mode.
	if diff := verbs.drift(apiVerbs); diff != "" {
		t.Errorf("/apps/{ref} suffix drift:\n%s", diff)
	}
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgs := org.NewService(q)
	user, err := q.CreateUser(t.Context(), db.CreateUserParams{Email: "surface@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetUserAdmin(t.Context(), db.SetUserAdminParams{ID: user.ID, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	tenant, err := orgs.CreateOrg(t.Context(), user.ID, "Contract")
	if err != nil {
		t.Fatal(err)
	}
	issue := func(t *testing.T, level string) string {
		t.Helper()
		plain, prefix, hash, err := api.GenerateToken()
		if err != nil {
			t.Fatal(err)
		}
		access, scoped := strings.CutPrefix(level, "members:")
		params := db.CreateAPITokenParams{UserID: user.ID, OrgID: tenant.ID, Name: "contract", TokenHash: hash, Prefix: prefix, Level: level}
		if scoped {
			params.Level = "read"
			params.ExpiresAt = pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true}
		}
		token, err := q.CreateAPIToken(t.Context(), params)
		if err != nil {
			t.Fatal(err)
		}
		if scoped {
			if _, err := pool.Exec(t.Context(), `INSERT INTO api_token_member_grants (token_id,member_id,access) SELECT $1,id,$4 FROM members WHERE organization_id=$2 AND user_id=$3`, token.ID, tenant.ID, user.ID, access); err != nil {
				t.Fatal(err)
			}
		}
		return plain
	}
	for _, mode := range []string{"S", "F", "R"} {
		for _, enabled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/enabled=%t", mode, enabled), func(t *testing.T) {
				cfg := config.Config{AgentAPIEnabled: enabled}
				var svc *api.Service
				if enabled {
					svc = api.NewService(q, nil, nil)
				}
				var h http.Handler
				switch mode {
				case "S":
					s := New(cfg, auth.NewService(q), orgs, q, nil, nil, nil, nil)
					if enabled { // cmd/krill leaves the authenticator unwired when off.
						svc.SetEnvTransactions(deploy.PoolConfigTx(pool))
						s.SetNotifications(api.NewNotifications(deploy.PoolConfigTx(pool), svc.LockResourceWrite, t.Context(), nil, nil))
						s.SetAPI(api.NewAuthenticator(q, orgs), svc)
					}
					h = s.Router()
				case "F":
					h = InstalledIngressHTTP(pool, nil, &ClientIngressBackends{Config: cfg}, panel.Tokens{}, svc)
				case "R":
					h = IngressReturnHTTP(pool, cfg, svc)
				}
				got := inventory{}
				if r, ok := h.(chi.Routes); ok {
					err := chi.Walk(r, func(method, path string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
						got.mount(method, path)
						return nil
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				if diff := expectedMounts(rows, mode, enabled).drift(got); diff != "" {
					t.Errorf("chi routes:\n%s", diff)
				}
				checkREST(t, h, rows, mode, enabled, issue)
				for _, path := range []string{"/mcp", "/mcp/sub"} {
					t.Run(strings.TrimPrefix(path, "/"), func(t *testing.T) {
						checkTools(t, h, rows, mode, enabled, issue(t, "operator"), path)
					})
				}
				if mode == "R" {
					w := httptest.NewRecorder()
					h.ServeHTTP(w, httptest.NewRequest("GET", "/login", nil))
					if w.Code != 404 {
						t.Errorf("return-only login: got %d, want 404", w.Code)
					}
				}
			})
		}
	}
}

func expectedTools(t *testing.T, rows []surfaceAction, mode string) inventory {
	t.Helper()
	want := inventory{}
	for _, a := range rows {
		if a.tool != "" && strings.Contains(a.modes, mode) {
			if want[a.tool] {
				t.Fatalf("duplicate matrix tool %s", a.tool)
			}
			want[a.tool] = true
		}
	}
	return want
}

func checkTools(t *testing.T, h http.Handler, rows []surfaceAction, mode string, enabled bool, token, path string) {
	t.Helper()
	r := httptest.NewRequest("POST", path, nil)
	if !enabled {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if !enabled {
		if w.Code != 404 {
			t.Errorf("disabled %s: got %d, want 404", path, w.Code)
		}
		return
	}
	if w.Code != 401 {
		t.Errorf("unauthenticated %s: got %d, want 401", path, w.Code)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+token)
		h.ServeHTTP(w, r)
	}))
	defer ts.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "surface", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + path, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	want, got := expectedTools(t, rows, mode), inventory{}
	for tool, err := range session.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		if got[tool.Name] {
			t.Errorf("duplicate tools/list entry %s", tool.Name)
		}
		got[tool.Name] = true
	}
	if diff := want.drift(got); diff != "" {
		t.Errorf("MCP tools/list:\n%s", diff)
	}
	if mode == "R" {
		_, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "krill_whoami", Arguments: struct{}{}})
		if rpc, ok := errors.AsType[*jsonrpc.Error](err); !ok || rpc.Code != jsonrpc.CodeInvalidParams {
			t.Errorf("return-only MCP must reject whoami as an unknown tool: %v", err)
		}
	}
}

func checkREST(t *testing.T, h http.Handler, rows []surfaceAction, mode string, enabled bool, issue func(*testing.T, string) string) {
	t.Helper()
	all, allowed := inventory{}, map[string]string{}
	for _, a := range rows {
		if a.rest == "" {
			continue
		}
		all[a.rest] = true
		if enabled && strings.Contains(a.modes, mode) {
			if allowed[a.rest] != "" {
				t.Fatalf("duplicate matrix operation %s", a.rest)
			}
			allowed[a.rest] = a.level
		}
	}
	// Probe the negative space too: adding a method for a known suffix
	// changes neither the dictionary nor the chi route.
	methods := []string{"*"}
	if mode == "S" {
		methods = []string{"GET", "POST", "PUT"}
	}
	for _, method := range methods {
		all.mount(method, "/apps/{ref}")
		for suffix := range apiVerbs {
			all.mount(method, "/apps/{ref}/"+suffix)
		}
	}
	numericID := regexp.MustCompile(`\{[a-zA-Z]+ID\}`)
	params := strings.NewReplacer("{kind}", "database", "{project}", "proj", "{env}", "prod", "{id}", "current", "{name}", "peer")
	tokens, uses := map[string]string{}, map[string]int{}
	probe := func(route, level string, status int, code string) {
		t.Helper()
		if level != "" && uses[level]%40 == 0 { // Keep each real bearer below its one-minute quota.
			tokens[level] = issue(t, level)
		}
		uses[level]++
		method, path, _ := strings.Cut(route, " ")
		if method == "GET" && (strings.HasSuffix(path, "/domain-settings") || strings.HasSuffix(path, "/domain-paths")) {
			path += "?host=example.test"
		}
		path = numericID.ReplaceAllString(path, "1")
		r := httptest.NewRequest(method, "/api/v1"+params.Replace(path), strings.NewReader(`{}`))
		if level != "" {
			r.Header.Set("Authorization", "Bearer "+tokens[level])
		}
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var out struct{ Code string }
		if strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") && w.Code >= 400 {
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatalf("%s: %v", route, err)
			}
		}
		if w.Code != status || out.Code != code {
			t.Errorf("%s as %s: got %d %s, want %d %s", route, level, w.Code, out.Code, status, code)
		}
	}
	check := func(route, level string, status int, code string) {
		t.Helper()
		probe(strings.Replace(route, "{ref}", "1", 1), level, status, code)
		if strings.Contains(route, "{ref}") {
			probe(strings.Replace(route, "{ref}", "proj/prod/deploy", 1), level, status, code)
		}
	}
	for verb := range apiVerbs {
		if allowed["GET /apps/{ref}"] != "" {
			probe("GET /apps/proj/prod/"+verb, "read", 404, "not_found")
		} else {
			probe("GET /apps/proj/prod/"+verb, "operator", 404, "")
		}
	}
	for route := range all {
		if allowed[route] != "" {
			check(route, "", 401, "unauthorized")
		}
		switch allowed[route] {
		case "":
			method, _, _ := strings.Cut(route, " ")
			if enabled && mode != "S" && method != "GET" && method != "HEAD" && method != "OPTIONS" {
				check(route, "operator", 423, "ingress_gateway_locked")
			} else {
				check(route, "operator", 404, "")
			}
		case "read":
			if strings.Contains(route, "{") {
				check(route, "read", 404, "not_found") // Empty tenant, not a router 404.
			} else {
				check(route, "read", 200, "")
			}
		case "write":
			check(route, "read", 403, "forbidden")
			if route == "PUT /apps/{ref}/egress" {
				check(route, "write", 404, "not_found") // Link grant precedes lookup.
			}
		case "provision":
			check(route, "write", 403, "forbidden")
		case "members:read", "members:manage":
			for _, legacy := range []string{"read", "write", "provision", "operator"} {
				check(route, legacy, 403, "forbidden")
			}
			if allowed[route] == "members:read" {
				check(route, "members:read", 200, "")
				check(route, "members:manage", 200, "")
			} else {
				check(route, "members:read", 403, "forbidden")
				check(route, "members:manage", 400, "invalid")
			}
		case "operator":
			check(route, "write", 403, "forbidden")
			check(route, "provision", 403, "forbidden")
		default:
			t.Fatalf("no access probe for %s: %s", route, allowed[route])
		}
	}
}
