package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"
)

type memberFixture struct {
	pool                                *pgxpool.Pool
	q                                   *db.Queries
	h                                   http.Handler
	org, owner, target, coOwner         int64
	ownerCookie, targetCookie, coCookie *http.Cookie
}

func newMemberFixture(t *testing.T, enabled bool) memberFixture {
	t.Helper()
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgs := org.NewService(q)
	a := mkUser(t, q, "owner-members@example.test")
	b := mkUser(t, q, "target-members@example.test")
	c := mkUser(t, q, "co-owner-members@example.test")
	o, err := orgs.CreateOrg(ctx, a, "Member fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.CreateMember(ctx, db.CreateMemberParams{OrganizationID: o.ID, UserID: c, Role: "owner"}); err != nil {
		t.Fatal(err)
	}
	srv := server.New(config.Config{AgentAPIEnabled: enabled}, auth.NewService(q), orgs, q, nil, nil, nil, nil)
	tx := deploy.PoolConfigTx(pool)
	srv.SetDraftTransactions(tx)
	if enabled {
		svc := api.NewService(q, nil, nil)
		svc.SetEnvTransactions(tx)
		srv.SetAPI(api.NewAuthenticator(q, orgs), svc)
	}
	return memberFixture{pool, q, srv.Router(), o.ID, a, b, c, loginAs(t, q, "owner-members@example.test"), loginAs(t, q, "target-members@example.test"), loginAs(t, q, "co-owner-members@example.test")}
}

func (f memberFixture) post(path string, cookie *http.Cookie, values url.Values, origin string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "https://panel.example.test"+path, strings.NewReader(values.Encode()))
	req.AddCookie(cookie)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, req)
	return w
}

func (f memberFixture) reference(t *testing.T, orgID int64, role string) string {
	t.Helper()
	w := f.post("/account/member-join", f.targetCookie, url.Values{"org_id": {i64(orgID)}, "role": {role}, "confirm": {"1"}}, "")
	match := regexp.MustCompile(`id="issued-join-ref" value="([0-9a-f]{64})"`).FindStringSubmatch(w.Body.String())
	if w.Code != 200 || len(match) != 2 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("join reference: status %d", w.Code)
	}
	return match[1]
}

func (f memberFixture) mintMember(t *testing.T) string {
	t.Helper()
	w := f.post("/orgs/"+i64(f.org)+"/api-tokens", f.ownerCookie, url.Values{"name": {"member manager"}, "level": {"read"}, "expires": {"30d"}, "member_access": {"manage"}}, "")
	token := regexp.MustCompile(`krill_pat_[A-Za-z0-9_-]{43}`).FindString(w.Body.String())
	if w.Code != 200 || token == "" {
		t.Fatalf("member token: status %d", w.Code)
	}
	return token
}

func TestKrillCLIMembershipParityAndRevocation(t *testing.T) {
	f := newMemberFixture(t, true)
	token := f.mintMember(t)
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		f.h.ServeHTTP(w, r)
	}))
	defer live.Close()
	cli := buildCLI(t, t.TempDir())
	m := mcp.NewClient(&mcp.Implementation{Name: "membership-test", Version: "1"}, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	session, err := m.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: live.URL + "/mcp", DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(name, body string) string {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: json.RawMessage(body)})
		if err != nil || res.IsError || len(res.Content) != 1 {
			t.Fatalf("MCP %s failed: %v", name, err)
		}
		return res.Content[0].(*mcp.TextContent).Text
	}
	rest := func(method, path, body string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("REST %s %s: %d want %d", method, path, w.Code, want)
		}
		return w.Body.String()
	}
	add := func(ref string) string { return fmt.Sprintf(`{"request_id":%q,"role":"member","confirm":true}`, ref) }
	target := func(revision, role string) string {
		if role == "" {
			return fmt.Sprintf(`{"expected_revision":%q,"confirm":true}`, revision)
		}
		return fmt.Sprintf(`{"expected_revision":%q,"role":%q,"confirm":true}`, revision, role)
	}
	change := func(raw string) api.MemberReceipt {
		t.Helper()
		var r api.MemberReceipt
		if err := json.Unmarshal([]byte(raw), &r); err != nil || r.MemberID <= 0 {
			t.Fatal("invalid member receipt")
		}
		return r
	}
	first, pending := f.reference(t, f.org, "member"), f.reference(t, f.org, "member")
	wrong := f.reference(t, f.org+1000000, "member")
	unknownError := rest("POST", "/members", add(wrong), 404)
	if !strings.Contains(unknownError, `"code":"not_found"`) {
		t.Fatal("unknown reference did not use generic not_found")
	}
	created := change(string(cli(t, live.URL, token, add(first), 0, "members", "add")))
	if !created.Changed || created.Role != "member" {
		t.Fatal("add did not create membership")
	}
	replay := change(call("krill_add_member", add(first)))
	if replay.Changed || replay.MemberID != created.MemberID {
		t.Fatal("identical replay did not return original membership")
	}
	listing := func(raw string) string {
		t.Helper()
		var p api.MemberPage
		if err := json.Unmarshal([]byte(raw), &p); err != nil || len(p.Members) != 3 {
			t.Fatal("wrong list")
		}
		data, _ := json.Marshal(p)
		return string(data)
	}
	same := listing(rest("GET", "/members", "", 200))
	if listing(call("krill_list_members", `{}`)) != same || listing(string(cli(t, live.URL, token, "", 0, "members", "list"))) != same {
		t.Fatal("REST, MCP and CLI disagree")
	}
	id := i64(created.MemberID)
	roleBody := target(created.Revision, "admin")
	updated := change(call("krill_set_member_role", `{"member_id":`+id+`,`+roleBody[1:]))
	if !updated.Changed || updated.MemberID != created.MemberID || updated.Revision == created.Revision {
		t.Fatal("role change did not update revision")
	}
	afterRoleReplay := change(string(cli(t, live.URL, token, add(first), 0, "members", "add")))
	if afterRoleReplay.Changed || afterRoleReplay.MemberID != created.MemberID || afterRoleReplay.Role != "admin" || afterRoleReplay.Revision != updated.Revision {
		t.Fatal("accepted replay did not identify the original live membership after a role change")
	}
	sameRole := change(rest("PUT", "/members/"+id+"/role", target(updated.Revision, "admin"), 200))
	if sameRole.Changed {
		t.Fatal("same role changed the row")
	}
	rest("PUT", "/members/"+id+"/role", roleBody, 409)
	removed := change(string(cli(t, live.URL, token, target(updated.Revision, ""), 0, "members", "remove", id)))
	if !removed.Removed || removed.MemberID != created.MemberID {
		t.Fatal("wrong member removed")
	}
	rest("POST", "/members", add(first), 404)
	rest("POST", "/members", add(pending), 404)
	again := change(rest("POST", "/members", add(f.reference(t, f.org, "member")), 200))
	if !again.Changed || again.MemberID == created.MemberID {
		t.Fatal("re-add reused membership identity")
	}
	rest("POST", "/members/"+id+"/remove", target(updated.Revision, ""), 404)
	var p api.MemberPage
	if err := json.Unmarshal([]byte(rest("GET", "/members", "", 200)), &p); err != nil {
		t.Fatal(err)
	}
	for _, row := range p.Members {
		if row.Self {
			values := url.Values{"role": {"admin"}, "confirm": {"1"}, "expected_revision": {row.Revision}}
			w := f.post("/orgs/"+i64(f.org)+"/members/"+i64(row.MemberID)+"/role", f.coCookie, values, "")
			if w.Code != 303 || hasErrFlash(w) {
				t.Fatalf("cookie owner demotion: %d", w.Code)
			}
		}
	}
	rest("GET", "/members", "", 401)
	if code, _ := mcpCall(t, f.h, token, session.ID(), `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"krill_list_members","arguments":{}}}`); code != 401 {
		t.Fatalf("revoked open member MCP session: %d", code)
	}
	if role, ok, err := org.NewService(f.q).Membership(context.Background(), f.owner, f.org); err != nil || !ok || role != auth.RoleAdmin {
		t.Fatal("expected actual demotion")
	}
}

func assertRoleRevokedPAT(t *testing.T, e *linkEnv, old string, invoke func(string, string) (string, bool)) {
	t.Helper()
	if w := linkREST(e, old, "GET", "/whoami", ""); w.Code != 401 {
		t.Fatalf("old PAT after role change: %d", w.Code)
	}
	if invoke != nil {
		if msg, refused := invoke("krill_whoami", `{}`); !refused || !strings.HasPrefix(msg, "unauthorized:") {
			t.Fatal("open MCP session authenticated with revoked PAT")
		}
	}
}
