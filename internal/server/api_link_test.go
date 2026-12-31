package server_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/server"
)

func withLinkAPI(srv *server.Server, e *linkEnv) {
	srv.SetAPI(api.NewAuthenticator(e.q, e.orgSvc), api.NewService(e.q, nil, nil))
}

func linkREST(e *linkEnv, token, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func linkMCP(t *testing.T, e *linkEnv, token string) func(string, string) (string, bool) {
	t.Helper()
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, mcpRequest("/mcp", mcpInitializeBody, token, ""))
	sid := rec.Header().Get("Mcp-Session-Id")
	if rec.Code != 200 || sid == "" {
		t.Fatalf("MCP initialize failed: HTTP %d", rec.Code)
	}
	t.Cleanup(func() {
		r := mcpRequest("/mcp", "", token, sid)
		r.Method = http.MethodDelete
		e.h.ServeHTTP(httptest.NewRecorder(), r)
	})
	return func(name, args string) (string, bool) {
		t.Helper()
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, mcpRequest("/mcp", fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args), token, sid))
		if rec.Code == http.StatusUnauthorized {
			var denial struct{ Code string }
			if json.Unmarshal(rec.Body.Bytes(), &denial) != nil || denial.Code != "unauthorized" || rec.Header().Get("WWW-Authenticate") != `Bearer realm="krill"` {
				t.Fatalf("invalid bearer refusal for %s", name)
			}
			return "unauthorized: HTTP 401", true
		}
		var envelope mcpRPCEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || envelope.Error != nil {
			// This helper also receives one-time codes; never print response bodies.
			t.Fatalf("invalid JSON-RPC response for %s (HTTP %d)", name, rec.Code)
		}
		var out struct {
			IsError bool                    `json:"isError"`
			Content []struct{ Text string } `json:"content"`
		}
		if err := json.Unmarshal(envelope.Result, &out); err != nil || len(out.Content) != 1 {
			t.Fatalf("invalid tool response for %s: %v", name, err)
		}
		return out.Content[0].Text, out.IsError
	}
}

func TestLinkOperatorEndpointRechecksBothPrivileges(t *testing.T) {
	e := newLinkServer(t, "198.51.100.10", withLinkAPI)
	uid := mkUser(t, e.q, "operator@example.test")
	o, err := e.orgSvc.CreateOrg(t.Context(), uid, "Operator Org")
	if err != nil {
		t.Fatal(err)
	}
	member, err := e.q.GetMembership(t.Context(), db.GetMembershipParams{OrganizationID: o.ID, UserID: uid})
	if err != nil {
		t.Fatal(err)
	}
	setRights := func(role string, admin bool) {
		t.Helper()
		if err := e.q.UpdateMemberRole(t.Context(), db.UpdateMemberRoleParams{ID: member.ID, Role: role}); err != nil {
			t.Fatal(err)
		}
		if err := e.q.SetUserAdmin(t.Context(), db.SetUserAdminParams{ID: uid, IsAdmin: admin}); err != nil {
			t.Fatal(err)
		}
	}
	setRights("admin", true)
	token := issueAPIToken(t, e.q, uid, o.ID, "operator")
	call := linkMCP(t, e, token)
	previousRole := "admin"
	for _, tc := range []struct {
		role    string
		isAdmin bool
		want    int
	}{
		{"admin", true, 200}, {"member", true, 403}, {"owner", false, 403}, {"owner", true, 200},
	} {
		setRights(tc.role, tc.isAdmin)
		if previousRole != tc.role {
			if w := linkREST(e, token, http.MethodGet, "/link", ""); w.Code != 401 {
				t.Fatalf("role change retained old PAT: %d", w.Code)
			}
			if msg, denied := call("krill_link_status", `{}`); !denied || !strings.HasPrefix(msg, "unauthorized:") {
				t.Fatal("open MCP session retained old PAT")
			}
			token = issueAPIToken(t, e.q, uid, o.ID, api.LevelOperator)
			call = linkMCP(t, e, token)
			previousRole = tc.role
		}
		rec := linkREST(e, token, http.MethodGet, "/link", "")
		if rec.Code != tc.want {
			t.Errorf("REST status with %s/is_admin=%v: got %d, want %d", tc.role, tc.isAdmin, rec.Code, tc.want)
		}
		text, failed := call("krill_link_status", `{}`)
		if tc.want == 200 && (failed || text != strings.TrimSpace(rec.Body.String())) {
			t.Errorf("status mismatch between REST and MCP for %s/is_admin=%v", tc.role, tc.isAdmin)
		} else if tc.want == 403 && (!failed || !strings.HasPrefix(text, "forbidden:")) {
			t.Errorf("MCP session retained unauthorized rights for %s/is_admin=%v", tc.role, tc.isAdmin)
		}
	}
}

func TestLinkTrafficUsesLiveOperatorRights(t *testing.T) {
	e := newLinkServer(t, "198.51.100.10", withLinkAPI)
	ctx := t.Context()
	token, orgID := linkOperatorToken(t, e, "traffic-operator@example.test")
	u, err := e.q.GetUserByEmail(ctx, "traffic-operator@example.test")
	if err != nil {
		t.Fatal(err)
	}
	member, err := e.q.GetMembership(ctx, db.GetMembershipParams{OrganizationID: orgID, UserID: u.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.link.SetRelay(ctx, "link.example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.q.CreateLinkPeer(ctx, db.CreateLinkPeerParams{Name: "peer-a", CertSha256: "fixture", CertNotAfter: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	const route = "/link/traffic?peer=peer-a&service_id=7&destination=API.example.com:443"
	const tool = "krill_link_traffic"
	const args = `{"peer":"peer-a","service_id":7,"destination":"API.example.com:443"}`
	call := linkMCP(t, e, token)
	rec := linkREST(e, token, http.MethodGet, route, "")
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("traffic snapshot: HTTP %d, cache %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	type snapshot struct {
		CounterSetID string          `json:"counter_set_id"`
		SampledAt    time.Time       `json:"sampled_at"`
		Peer         string          `json:"peer"`
		PeerRefused  json.RawMessage `json:"peer_refused"`
		Series       json.RawMessage `json:"series"`
	}
	decode := func(raw string) snapshot {
		t.Helper()
		var out snapshot
		if err := json.Unmarshal([]byte(raw), &out); err != nil || out.CounterSetID == "" || out.SampledAt.IsZero() || out.Peer != "peer-a" || string(out.Series) != "[]" || out.PeerRefused != nil {
			t.Fatalf("invalid empty traffic snapshot: %s (%v)", raw, err)
		}
		return out
	}
	first := decode(rec.Body.String())
	text, failed := call(tool, args)
	if failed {
		t.Fatalf("MCP traffic snapshot: %s", text)
	}
	second := decode(text)
	if text, failed := call(tool, `{"peer":"peer-a","service_id":7,"service_id":8}`); !failed || !strings.HasPrefix(text, "invalid:") {
		t.Errorf("MCP accepted a repeated service_id: %s", text)
	}
	if first.CounterSetID != second.CounterSetID || second.SampledAt.Before(first.SampledAt) {
		t.Fatalf("MCP and REST snapshots disagree: %+v, %+v", first, second)
	}
	for path, want := range map[string]int{
		"/link/traffic":                                             http.StatusBadRequest,
		"/link/traffic?peer=missing":                                http.StatusNotFound,
		"/link/traffic?peer=peer-a&service_id=oops":                 http.StatusBadRequest,
		"/link/traffic?peer=peer-a&destination=https://example.com": http.StatusBadRequest,
		"/link/traffic?peer=peer-a&peer=peer-b":                     http.StatusBadRequest,
	} {
		if rec := linkREST(e, token, http.MethodGet, path, ""); rec.Code != want {
			t.Errorf("GET %s: HTTP %d, want %d", path, rec.Code, want)
		}
	}
	orgToken := issueAPIToken(t, e.q, u.ID, orgID, "provision")
	orgCall := linkMCP(t, e, orgToken)
	assertForbidden := func(token string, mcpCall func(string, string) (string, bool)) {
		t.Helper()
		if res := linkREST(e, token, http.MethodGet, route, ""); res.Code != http.StatusForbidden {
			t.Errorf("REST traffic without operator rights: HTTP %d", res.Code)
		}
		if text, failed := mcpCall(tool, args); !failed || !strings.HasPrefix(text, "forbidden:") {
			t.Errorf("MCP traffic without operator rights: %s", text)
		}
	}
	assertForbidden(orgToken, orgCall)
	if err := e.q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: member.ID, Role: "member"}); err != nil {
		t.Fatal(err)
	}
	if w := linkREST(e, token, http.MethodGet, route, ""); w.Code != 401 {
		t.Fatalf("revoked traffic PAT: %d", w.Code)
	}
	if msg, denied := call(tool, args); !denied || !strings.HasPrefix(msg, "unauthorized:") {
		t.Fatal("revoked MCP traffic PAT remained usable")
	}
	memberToken := issueAPIToken(t, e.q, u.ID, orgID, api.LevelOperator)
	assertForbidden(memberToken, linkMCP(t, e, memberToken))
	if err := e.q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: member.ID, Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	if err := e.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: u.ID, IsAdmin: false}); err != nil {
		t.Fatal(err)
	}
	if w := linkREST(e, memberToken, http.MethodGet, route, ""); w.Code != 401 {
		t.Fatalf("promotion retained old PAT: %d", w.Code)
	}
	token = issueAPIToken(t, e.q, u.ID, orgID, api.LevelOperator)
	assertForbidden(token, linkMCP(t, e, token))
}

func TestLinkAgentAppRoutesAreScopedAndDoNotStealAppNames(t *testing.T) {
	e := newLinkServer(t, "198.51.100.10", withLinkAPI, withRollback(gateOpen))
	_, _, orgID, _ := egressOrg(t, e, "tenant@example.test")
	u, err := e.q.GetUserByEmail(t.Context(), "tenant@example.test")
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.orgSvc.CreateProject(t.Context(), orgID, "project", "")
	if err != nil {
		t.Fatal(err)
	}
	env, err := e.orgSvc.CreateEnvironment(t.Context(), p.ID, "prod")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"link", "egress"} {
		if _, err := e.q.CreateApplication(t.Context(), db.CreateApplicationParams{
			EnvironmentID: env.ID, Name: name, Image: "nginx", Tag: "alpine", Domain: name + ".example.test", Port: 80, SourceType: "image", DockerfilePath: "Dockerfile",
		}); err != nil {
			t.Fatal(err)
		}
	}
	read := issueAPIToken(t, e.q, u.ID, orgID, api.LevelRead)
	write := issueAPIToken(t, e.q, u.ID, orgID, api.LevelWrite)
	readTool := linkMCP(t, e, read)
	writeTool := linkMCP(t, e, write)
	for _, name := range []string{"link", "egress"} {
		if rec := linkREST(e, read, "GET", "/apps/project/prod/"+name, ""); rec.Code != 200 {
			t.Errorf("app named %s lost its status route: %d", name, rec.Code)
		}
	}
	ref := "/apps/project/prod/link"
	for _, tc := range []struct {
		token, method, path, body string
		want                      int
	}{
		{read, "GET", ref + "/link", "", 404}, {write, "PUT", ref + "/egress", `{"destinations":[]}`, 404},
		{read, "PUT", ref + "/egress", `{"destinations":[]}`, 403},
		{read, "PUT", "/apps/999999/egress", `{"destinations":[]}`, 403},
	} {
		if rec := linkREST(e, tc.token, tc.method, tc.path, tc.body); rec.Code != tc.want {
			t.Errorf("%s %s: got %d want %d", tc.method, tc.path, rec.Code, tc.want)
		}
	}
	if err := e.link.SetGrant(t.Context(), orgID, true); err != nil {
		t.Fatal(err)
	}
	foreign, err := e.orgSvc.CreateOrg(t.Context(), u.ID, "Foreign Org")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.link.SetGrant(t.Context(), foreign.ID, true); err != nil {
		t.Fatal(err)
	}
	foreignToken := issueAPIToken(t, e.q, u.ID, foreign.ID, api.LevelWrite)
	for _, tc := range []struct {
		token, method, path, body string
		want                      int
	}{
		{read, "GET", ref + "/link", "", 200}, {read, "PUT", ref + "/egress", `{"destinations":[]}`, 403},
		{write, "PUT", ref + "/egress", `{"destinations":[]}`, 200}, {foreignToken, "GET", ref + "/link", "", 404},
		{foreignToken, "PUT", ref + "/egress", `{"destinations":[]}`, 404},
	} {
		if rec := linkREST(e, tc.token, tc.method, tc.path, tc.body); rec.Code != tc.want {
			t.Errorf("%s %s: got %d want %d", tc.method, tc.path, rec.Code, tc.want)
		}
	}
	for _, tc := range []struct {
		call       func(string, string) (string, bool)
		tool, args string
	}{
		{readTool, "krill_app_link", `{"app":"project/prod/link"}`},
		{writeTool, "krill_app_set_egress", `{"app":"project/prod/link","destinations":[]}`},
	} {
		if _, failed := tc.call(tc.tool, tc.args); failed {
			t.Errorf("%s refused a granted org", tc.tool)
		}
	}
	var first int64
	if err := e.pool.QueryRow(t.Context(), `SELECT id FROM applications WHERE environment_id=$1 AND name='link'`, env.ID).Scan(&first); err != nil {
		t.Fatal(err)
	}
	second := seedLookalike(t, e.q, orgID, first, "duplicate")
	if _, err := e.pool.Exec(t.Context(), `INSERT INTO app_link_destinations(application_id,host,port) VALUES ($1,'api.example.test',443),($2,'api.example.test',443)`, first, second); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		token  string
		call   func(string, string) (string, bool)
		status int
		code   string
	}{
		{read, readTool, 403, "forbidden"}, {write, writeTool, 400, "invalid"}, {write, writeTool, 404, "not_found"},
	} {
		if tc.status == 404 {
			if err := e.link.SetGrant(t.Context(), orgID, false); err != nil {
				t.Fatal(err)
			}
		}
		w := linkREST(e, tc.token, "PUT", ref+"/egress", `{"destinations":[]}`)
		text, failed := tc.call("krill_app_set_egress", `{"app":"project/prod/link","destinations":[]}`)
		if w.Code != tc.status || !failed || !strings.HasPrefix(text, tc.code+":") {
			t.Errorf("duplicate egress: HTTP %d, MCP %s, want %s", w.Code, text, tc.code)
		}
		assertAPIErrorCode(t, w, tc.code)
	}
	for _, id := range []int64{first, second} {
		if len(savedDests(t, e, id)) != 1 {
			t.Fatal("refusal changed the selection")
		}
	}
}

func TestLinkReadAndRoleRESTAndMCP(t *testing.T) {
	e := newLinkServer(t, "198.51.100.10", withLinkAPI)
	_, _, oid := nodesOrg(t, e.q, e.orgSvc, "relay@example.test", "Relay Org")
	u, err := e.q.GetUserByEmail(t.Context(), "relay@example.test")
	if err != nil {
		t.Fatal(err)
	}
	token := issueAPIToken(t, e.q, u.ID, oid, "operator")
	call := linkMCP(t, e, token)
	const input = `{"role":"relay","link_host":"link.example.com"}`
	res := linkREST(e, token, "PUT", "/link/role", input)
	if res.Code != 200 {
		t.Fatalf("set role: HTTP %d", res.Code)
	}
	row, err := e.link.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, failed := call("krill_link_set_role", input); failed {
		t.Fatal("repeat set role over MCP failed")
	}
	after, err := e.link.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if row.UpdatedAt != after.UpdatedAt {
		t.Error("repeating identical role changed settings")
	}
	// Seed through the existing relay service: the status API may show the
	// open entry's name and expiry, but never its code or stored hash.
	code, err := e.link.CreatePairingCode(t.Context(), "open-peer", "")
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := link.DecodeCode(code)
	if err != nil {
		t.Fatal("fixture code is invalid")
	}
	text, failed := call("krill_link_status", `{}`)
	if failed {
		t.Fatal("status tool failed")
	}
	status := linkREST(e, token, "GET", "/link", "")
	if status.Code != 200 || text != strings.TrimSpace(status.Body.String()) {
		t.Fatal("REST and MCP status differ")
	}
	var result struct {
		Role         string
		Certificates map[string]struct {
			SHA256   string
			NotAfter string `json:"not_after"`
		}
	}
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		t.Fatal(err)
	}
	if result.Role != link.RoleRelay || result.Certificates["ca"].SHA256 == "" || result.Certificates["ca"].NotAfter == "" {
		t.Error("status does not show role, fingerprint and expiry")
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &raw); err != nil {
		t.Fatal(err)
	}
	for k := range raw {
		if !slices.Contains([]string{"role", "link_host", "certificates", "peers", "open_codes", "destinations", "org_grants", "client", "errors"}, k) {
			t.Errorf("unexpected status field %q", k)
		}
	}
	if !strings.Contains(text, `"peer_name":"open-peer"`) || !strings.Contains(text, `"expires_at":`) {
		t.Error("status lacks metadata for the open code")
	}
	for _, secret := range []string{code, decoded.Secret, link.SecretSHA256(decoded.Secret), "-----BEGIN"} {
		if strings.Contains(text, secret) {
			t.Error("status contains pairing material, a key or a full certificate")
		}
	}
}

func TestLinkRemovePeerAndUnpairAreRepeatable(t *testing.T) {
	e := newLinkServer(t, "198.51.100.10", withLinkAPI)
	_, _, oid := nodesOrg(t, e.q, e.orgSvc, "operator@example.test", "Operator Org")
	u, err := e.q.GetUserByEmail(t.Context(), "operator@example.test")
	if err != nil {
		t.Fatal(err)
	}
	token := issueAPIToken(t, e.q, u.ID, oid, "operator")
	call := linkMCP(t, e, token)
	if err := e.link.SetRelay(t.Context(), "link.example.com"); err != nil {
		t.Fatal(err)
	}
	peer, err := e.q.CreateLinkPeer(t.Context(), db.CreateLinkPeerParams{Name: "peer-a", CertSha256: strings.Repeat("a", 64), CertNotAfter: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if _, failed := call("krill_link_remove_peer", `{"name":"peer-a"}`); failed {
		t.Fatal("MCP remove peer failed")
	}
	if _, err := e.q.GetLinkPeer(t.Context(), peer.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("peer survived removal: %v", err)
	}
	if rec := linkREST(e, token, "POST", "/link/peers/peer-a/remove", ""); rec.Code != 200 {
		t.Errorf("remove replay HTTP %d", rec.Code)
	}
	if err := e.link.SetClient(t.Context()); err != nil {
		t.Fatal(err)
	}
	addr, sni := "relay.example.test:443", "relay.example.test"
	if err := e.q.SetLinkClientPaired(t.Context(), db.SetLinkClientPairedParams{RelayAddr: &addr, RelaySni: &sni}); err != nil {
		t.Fatal(err)
	}
	if rec := linkREST(e, token, "POST", "/link/unpair", ""); rec.Code != 200 {
		t.Errorf("unpair HTTP %d", rec.Code)
	}
	unpaired, err := e.link.Settings(t.Context())
	if err != nil || unpaired.RelayAddr != nil || unpaired.RelaySni != nil || unpaired.PairedAt.Valid {
		t.Fatalf("pairing was not cleared: %v", err)
	}
	if _, failed := call("krill_link_unpair", `{}`); failed {
		t.Error("MCP repeat unpair failed")
	}
	unchanged, err := e.link.Settings(t.Context())
	if err != nil || unchanged.UpdatedAt != unpaired.UpdatedAt {
		t.Fatalf("repeat unpair wrote state: %v", err)
	}
	if rec := linkREST(e, token, "POST", "/link/peers/peer-a/remove", ""); rec.Code != 409 {
		t.Errorf("remove in client role HTTP %d", rec.Code)
	}
}

func TestAppEgressStatusComparesSavedAndAppliedSelection(t *testing.T) {
	gate := gateOlder
	e := newLinkServer(t, "198.51.100.10", withLinkAPI, func(s *server.Server, _ *linkEnv) {
		s.SetSelfUpdate(&fakeUpdateChecker{}, gateFunc{fakeUpdateInstaller: &fakeUpdateInstaller{}, b: &gate})
	})
	_, _, oid, appID := egressOrg(t, e, "app-egress@example.test")
	if err := e.link.SetGrant(t.Context(), oid, true); err != nil {
		t.Fatal(err)
	}
	u, err := e.q.GetUserByEmail(t.Context(), "app-egress@example.test")
	if err != nil {
		t.Fatal(err)
	}
	token := issueAPIToken(t, e.q, u.ID, oid, api.LevelWrite)
	path := "/apps/" + i64(appID) + "/egress"
	const empty = `{"destinations":[]}`
	if _, err := e.pool.Exec(t.Context(), `INSERT INTO app_link_destinations(application_id,host,port) VALUES($1,'api.example.test',443)`, appID); err != nil {
		t.Fatal(err)
	}
	if rec := linkREST(e, token, "PUT", path, empty); rec.Code != 409 {
		t.Errorf("closed rollback gate: HTTP %d", rec.Code)
	}
	if got := savedDests(t, e, appID); len(got) != 1 {
		t.Fatal("closed rollback gate changed the selection")
	}
	gate = gateOpen
	for _, input := range []string{`{}`, `{"destinations":null}`, `{"destinations":["api.example.test:0"]}`, `{"destinations":["other.example.test:443"]}`} {
		if rec := linkREST(e, token, "PUT", path, input); rec.Code != 400 {
			t.Errorf("invalid selection: HTTP %d", rec.Code)
		}
	}
	if got := savedDests(t, e, appID); len(got) != 1 {
		t.Fatal("invalid requests changed the selection")
	}
	if _, err := e.pool.Exec(t.Context(), `INSERT INTO deployments (application_id, status, trigger, applied_config) VALUES ($1,'done','api','{"sections":{"link":"fingerprint"},"egress":["api.example.test:443"]}')`, appID); err != nil {
		t.Fatal(err)
	}
	if rec := linkREST(e, token, "GET", "/apps/"+i64(appID)+"/link", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"pending":false`) {
		t.Errorf("existing selection not reported applied: %d", rec.Code)
	}
	call := linkMCP(t, e, token)
	if text, failed := call("krill_app_set_egress", `{"app":"`+i64(appID)+`","destinations":[]}`); failed || text != `{"pending":true}` {
		t.Error("clearing the selection must be pending until the next deploy")
	}
	if got := savedDests(t, e, appID); len(got) != 0 {
		t.Fatal("clear did not persist")
	}
	if rec := linkREST(e, token, "PUT", path, empty); rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"pending":true}` {
		t.Errorf("repeat clear changed pending state: HTTP %d", rec.Code)
	}
	if _, err := e.pool.Exec(t.Context(), `INSERT INTO deployments (application_id, status, trigger, applied_config) VALUES ($1,'done','api','{"sections":{"link":"fingerprint"}}')`, appID); err != nil {
		t.Fatal(err)
	}
	if text, failed := call("krill_app_link", `{"app":"`+i64(appID)+`"}`); failed || !strings.Contains(text, `"pending":false`) {
		t.Error("new applied selection did not clear pending")
	}
	// Use a real, local relay to offer a new selection, rather than
	// manufacturing saved rows or changing the client cache directly.
	relay := newLinkServer(t, "198.51.100.10")
	if err := relay.link.SetRelay(t.Context(), "link.example.test"); err != nil {
		t.Fatal(err)
	}
	dests := []link.Destination{{Host: "alpha.example.test", Port: 443}, {Host: "beta.example.test", Port: 8443}}
	if err := relay.link.SetDestinations(t.Context(), dests); err != nil {
		t.Fatal(err)
	}
	code, err := relay.link.CreatePairingCode(t.Context(), "fixture-client", localLinkAPIGateway(t, relay))
	if err != nil {
		t.Fatal("could not issue a local fixture code")
	}
	if err := e.link.PairIfUnpaired(t.Context(), code); err != nil {
		t.Fatal("local fixture pairing failed")
	}
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if offered, ok := e.link.ClientRelayDestinations(); ok && slices.Equal(offered, dests) {
			break
		}
		if time.Now().After(until) {
			t.Fatal("client did not receive relay destinations")
		}
	}
	assertStatus := func(raw string, saved string, pending bool) {
		t.Helper()
		var st api.AppLinkStatus
		if json.Unmarshal([]byte(raw), &st) != nil || !slices.Equal(st.Offered, []string{dests[0].String(), dests[1].String()}) ||
			!slices.Equal(st.Saved, []string{saved}) || st.Pending != pending {
			t.Error("incorrect offered, saved, or pending status")
		}
	}
	if rec := linkREST(e, token, "PUT", path, `{"destinations":["ALPHA.example.test:443"]}`); rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"pending":true}` {
		t.Fatalf("REST nonempty save: HTTP %d", rec.Code)
	}
	if got := savedDests(t, e, appID); !slices.Equal(got, dests[:1]) {
		t.Fatal("REST saved the wrong selection")
	}
	if text, failed := call("krill_app_link", `{"app":"`+i64(appID)+`"}`); failed {
		t.Fatal("MCP nonempty status failed")
	} else {
		assertStatus(text, dests[0].String(), true)
	}
	if text, failed := call("krill_app_set_egress", `{"app":"`+i64(appID)+`","destinations":["beta.example.test:8443"]}`); failed || text != `{"pending":true}` {
		t.Fatal("MCP nonempty save did not report pending")
	}
	if got := savedDests(t, e, appID); !slices.Equal(got, dests[1:]) {
		t.Fatal("MCP saved the wrong selection")
	}
	if _, err := e.pool.Exec(t.Context(), `INSERT INTO deployments (application_id, status, trigger, applied_config) VALUES ($1,'done','api','{"sections":{"link":"fingerprint"},"egress":["beta.example.test:8443"]}')`, appID); err != nil {
		t.Fatal(err)
	}
	if rec := linkREST(e, token, "GET", "/apps/"+i64(appID)+"/link", ""); rec.Code != 200 {
		t.Fatalf("REST nonempty status: HTTP %d", rec.Code)
	} else {
		assertStatus(rec.Body.String(), dests[1].String(), false)
	}

}

func TestLinkAgentEndpointPermissionMatrix(t *testing.T) {
	e := newLinkServer(t, "198.51.100.10", withLinkAPI, withRollback(gateOpen))
	_, _, oid, appID := egressOrg(t, e, "matrix@example.test")
	if err := e.link.SetGrant(t.Context(), oid, true); err != nil {
		t.Fatal(err)
	}
	u, err := e.q.GetUserByEmail(t.Context(), "matrix@example.test")
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.q.GetMembership(t.Context(), db.GetMembershipParams{OrganizationID: oid, UserID: u.ID})
	if err != nil {
		t.Fatal(err)
	}
	appPath, ref := "/apps/"+i64(appID), fmt.Sprintf(`"app":%q`, i64(appID))
	type operation struct {
		tool, method, path, body, args, access string
		allowed                                int
	}
	ops := []operation{
		{"krill_link_status", "GET", "/link", "", `{}`, "operator", 200},
		{"krill_link_set_role", "PUT", "/link/role", `{"role":"client"}`, `{"role":"client"}`, "operator", 200},
		{"krill_link_remove_peer", "POST", "/link/peers/peer-a/remove", "", `{"name":"peer-a"}`, "operator", 409}, // client role, not a relay
		{"krill_link_pairing_code", "POST", "/link/pairing-codes", `{"peer_name":"peer-a"}`, `{"peer_name":"peer-a"}`, "operator", 409},
		{"krill_link_pair", "POST", "/link/pair", `{"code":"not-a-code"}`, `{"code":"not-a-code"}`, "operator", 400},
		{"krill_link_set_destinations", "PUT", "/link/destinations", `{"destinations":[]}`, `{"destinations":[]}`, "operator", 409},
		{"krill_link_set_org_grants", "PUT", "/link/org-grants", `{"orgs":[` + i64(oid) + `]}`, `{"orgs":[` + i64(oid) + `]}`, "operator", 200},
		{"krill_link_unpair", "POST", "/link/unpair", "", `{}`, "operator", 200},
		{"krill_app_link", "GET", appPath + "/link", "", `{` + ref + `}`, "read", 200},
		{"krill_app_set_egress", "PUT", appPath + "/egress", `{"destinations":[]}`, `{` + ref + `,"destinations":[]}`, "write", 200},
	}
	for _, level := range []api.Level{"read", "write", "provision", "operator"} {
		for _, role := range []string{"member", "admin", "owner"} {
			for _, admin := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/%t", level, role, admin), func(t *testing.T) {
					if err := e.q.UpdateMemberRole(t.Context(), db.UpdateMemberRoleParams{ID: m.ID, Role: role}); err != nil {
						t.Fatal(err)
					}
					if err := e.q.SetUserAdmin(t.Context(), db.SetUserAdminParams{ID: u.ID, IsAdmin: admin}); err != nil {
						t.Fatal(err)
					}
					token := issueAPIToken(t, e.q, u.ID, oid, level)
					call := linkMCP(t, e, token)
					operator := level == "operator" && role != "member" && admin
					write := role != "member" && (level == "write" || level == "provision" || operator)
					for _, op := range ops {
						want := 403
						if op.access == "read" || op.access == "write" && write || op.access == "operator" && operator {
							want = op.allowed
						}
						rec := linkREST(e, token, op.method, op.path, op.body)
						if rec.Code != want {
							t.Errorf("%s REST: HTTP %d, want %d", op.tool, rec.Code, want)
						}
						text, failed := call(op.tool, op.args)
						switch want {
						case 200:
							if failed || text != strings.TrimSpace(rec.Body.String()) {
								t.Errorf("%s: REST and MCP success differ", op.tool)
							}
						case 400:
							if !failed || !strings.HasPrefix(text, "invalid:") {
								t.Errorf("%s MCP: expected invalid", op.tool)
							}
						case 403:
							if !failed || !strings.HasPrefix(text, "forbidden:") {
								t.Errorf("%s MCP: expected forbidden", op.tool)
							}
						case 409:
							if !failed || !strings.HasPrefix(text, "conflict:") {
								t.Errorf("%s MCP: expected conflict", op.tool)
							}
						}
					}
				})
			}
		}
	}
}

func TestLinkAPIReplacesInstanceListsAtomically(t *testing.T) {
	gate := gateOpen
	e := newLinkServer(t, "198.51.100.10", withLinkAPI, func(s *server.Server, _ *linkEnv) {
		s.SetSelfUpdate(&fakeUpdateChecker{}, gateFunc{fakeUpdateInstaller: &fakeUpdateInstaller{}, b: &gate})
	})
	token, oid := linkOperatorToken(t, e, "lists@example.test")
	call := linkMCP(t, e, token)
	if err := e.link.SetRelay(t.Context(), "link.example.com"); err != nil {
		t.Fatal(err)
	}
	if rec := linkREST(e, token, "PUT", "/link/destinations", `{"destinations":["A.example.test:443","b.example.test:8443"]}`); rec.Code != 200 {
		t.Fatalf("replace destinations HTTP %d", rec.Code)
	}
	if text, failed := call("krill_link_set_destinations", `{"destinations":["c.example.test:443","b.example.test:0"]}`); !failed || !strings.HasPrefix(text, "invalid:") {
		t.Error("MCP accepted an invalid destination")
	}
	if got, err := e.link.Destinations(t.Context()); err != nil || len(got) != 2 || got[0].Host != "a.example.test" || got[1].Host != "b.example.test" {
		t.Fatalf("invalid replacement changed the committed destinations: %v, %v", got, err)
	}
	if _, failed := call("krill_link_set_destinations", `{"destinations":[]}`); failed {
		t.Fatal("MCP clear destinations failed")
	}
	if got, err := e.link.Destinations(t.Context()); err != nil || len(got) != 0 {
		t.Fatal("MCP clear did not persist")
	}
	if err := e.link.SetClient(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := `{"orgs":[` + i64(oid) + `]}`
	if _, failed := call("krill_link_set_org_grants", want); failed {
		t.Fatal("MCP grant failed")
	}
	if rec := linkREST(e, token, "PUT", "/link/org-grants", `{"orgs":[999999]}`); rec.Code != 400 {
		t.Errorf("unknown org HTTP %d", rec.Code)
	}
	if got := grants(t, e); len(got) != 1 || !got[oid] {
		t.Fatal("invalid replacement revoked an existing grant")
	}
	gate = gateOlder
	if rec := linkREST(e, token, "PUT", "/link/org-grants", want); rec.Code != 200 {
		t.Errorf("no-op unnecessarily checked gate: HTTP %d", rec.Code)
	}
	u, err := e.q.GetUserByEmail(t.Context(), "lists@example.test")
	if err != nil {
		t.Fatal(err)
	}
	other, err := e.orgSvc.CreateOrg(t.Context(), u.ID, "Other Org")
	if err != nil {
		t.Fatal(err)
	}
	mixed := `{"orgs":[` + i64(other.ID) + `]}` // remove the existing grant and add another
	if rec := linkREST(e, token, "PUT", "/link/org-grants", mixed); rec.Code != 409 {
		t.Errorf("mixed replacement with closed gate HTTP %d", rec.Code)
	}
	if got := grants(t, e); len(got) != 1 || !got[oid] {
		t.Fatal("rollback refusal partially applied a grant replacement")
	}
	if rec := linkREST(e, token, "PUT", "/link/org-grants", `{"orgs":[]}`); rec.Code != 200 {
		t.Fatalf("revoke with closed gate HTTP %d", rec.Code)
	}
	if text, failed := call("krill_link_set_org_grants", want); !failed || !strings.HasPrefix(text, "conflict:") {
		t.Error("MCP granted with closed rollback gate")
	}
	if got := grants(t, e); len(got) != 0 {
		t.Fatal("closed rollback gate allowed a grant")
	}
}

func TestRelayDestinationLimitCountsCanonicalEntries(t *testing.T) {
	e := newLinkServer(t, "198.51.100.10", withLinkAPI)
	token, _ := linkOperatorToken(t, e, "limit@example.test")
	if err := e.link.SetRelay(t.Context(), "link.example.test"); err != nil {
		t.Fatal(err)
	}
	call := linkMCP(t, e, token)
	var input api.EgressInput
	for i := range link.MaxDestinations {
		input.Destinations = append(input.Destinations, fmt.Sprintf("service-%02d.example.test:443", i))
	}
	body := func() string {
		b, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	input.Destinations = append(input.Destinations, "SERVICE-00.example.test.:443")
	if res := linkREST(e, token, "PUT", "/link/destinations", body()); res.Code != 200 {
		t.Errorf("canonical list at limit: HTTP %d", res.Code)
	}
	if _, failed := call("krill_link_set_destinations", body()); failed {
		t.Error("MCP refused the canonical list at limit")
	}
	input.Destinations = append(input.Destinations, "one-more.example.test:443")
	if res := linkREST(e, token, "PUT", "/link/destinations", body()); res.Code != 400 {
		t.Errorf("distinct list over limit: HTTP %d", res.Code)
	}
	if text, failed := call("krill_link_set_destinations", body()); !failed || !strings.HasPrefix(text, "invalid:") {
		t.Error("MCP accepted a distinct list over the limit")
	}
	if got, err := e.link.Destinations(t.Context()); err != nil || !slices.EqualFunc(got, input.Destinations[:link.MaxDestinations], func(d link.Destination, s string) bool { return d.String() == s }) {
		t.Fatalf("the canonical list did not persist: count %d, error %v", len(got), err)
	}
}

func TestLinkOrgGrantsKeepsExactIntegerIDs(t *testing.T) {
	e := newLinkServer(t, "198.51.100.10", withLinkAPI, withRollback(gateOpen))
	token, oid := linkOperatorToken(t, e, "integer@example.test")
	if err := e.link.SetClient(t.Context()); err != nil {
		t.Fatal(err)
	}
	const exact int64 = 1<<53 + 1
	if _, err := e.pool.Exec(t.Context(), `INSERT INTO organizations(id,name,slug,owner_id)
		SELECT $1, 'Exact Org', 'exact-org', owner_id FROM organizations WHERE id=$2`, exact, oid); err != nil {
		t.Fatal(err)
	}
	call := linkMCP(t, e, token)
	want := `{"orgs":[` + i64(exact) + `]}`
	if text, failed := call("krill_link_set_org_grants", want); failed || text != `{"status":"ok"}` {
		t.Error("MCP did not accept an exact existing integer ID")
	}
	for _, args := range []string{`{"orgs":[1.5]}`, `{"orgs":[9223372036854775808]}`, `{"orgs":null}`, `{"orgs":[0]}`} {
		if text, failed := call("krill_link_set_org_grants", args); !failed || !strings.HasPrefix(text, "invalid:") {
			t.Error("MCP did not reject an invalid organization ID")
		}
	}
	if got := grants(t, e); len(got) != 1 || !got[exact] {
		t.Error("MCP changed or rounded the granted organization ID")
	}
	if res := linkREST(e, token, "PUT", "/link/org-grants", want); res.Code != 200 {
		t.Errorf("REST disagreed on exact grant: HTTP %d", res.Code)
	}
}

func TestLinkRelayRepeatPreservesReservationAndReportsConflicts(t *testing.T) {
	e := newLinkServer(t, "198.51.100.10", withLinkAPI)
	_, _, oid, appID := egressOrg(t, e, "route-owner@example.test")
	u, err := e.q.GetUserByEmail(t.Context(), "route-owner@example.test")
	if err != nil {
		t.Fatal(err)
	}
	token := issueAPIToken(t, e.q, u.ID, oid, api.LevelOperator)
	const host = "link.example.test"
	const args = `{"role":"relay","link_host":"` + host + `"}`
	if rec := linkREST(e, token, "PUT", "/link/role", args); rec.Code != 200 {
		t.Fatalf("set relay: HTTP %d", rec.Code)
	}
	before, err := e.link.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Fixture: an existing domain reservation from before Link was enabled.
	if _, err := e.q.CreateDomain(t.Context(), db.CreateDomainParams{ApplicationID: appID, Host: host}); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.gatewayConfig(t)["tcp"]; ok {
		t.Fatal("gateway published the conflicting route")
	}
	if rec := linkREST(e, token, "PUT", "/link/role", args); rec.Code != 409 {
		t.Errorf("reapplying the conflicting role: HTTP %d", rec.Code)
	}
	call := linkMCP(t, e, token)
	if text, failed := call("krill_link_set_role", args); !failed || text != "conflict: link_host is already reserved" {
		t.Error("MCP did not refuse the conflicting role safely")
	}
	status := linkREST(e, token, "GET", "/link", "")
	var result api.LinkStatus
	if status.Code != 200 || json.Unmarshal(status.Body.Bytes(), &result) != nil || !slices.Equal(result.Errors, []string{"link_host_conflict"}) {
		t.Fatal("status did not report the fixed conflict category")
	}
	if after, err := e.link.Settings(t.Context()); err != nil || after.UpdatedAt != before.UpdatedAt {
		t.Fatal("conflicting reapplication rewrote settings")
	}
}

func TestMCPPairingDecodeUsesFixedInvalidError(t *testing.T) {
	e := newLinkServer(t, "198.51.100.10", withLinkAPI)
	token, _ := linkOperatorToken(t, e, "decode@example.test")
	call := linkMCP(t, e, token)
	for _, args := range []string{`{}`, `{"code":null}`, `{"code":{"fixture":"not-a-credential"}}`, `{"code":"not-a-credential","unknown":true}`} {
		if text, failed := call("krill_link_pair", args); !failed || text != "invalid: expected valid Link arguments" {
			t.Error("malformed pairing input did not return the fixed invalid error")
		}
	}
}
