package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/hostshare"
	"github.com/proshik/krill/internal/server"
)

type pathSyncFailure struct{ noopEngine }

func (pathSyncFailure) ServiceLabels(context.Context, string) (map[string]string, bool, error) {
	return map[string]string{"traefik.enable": "true"}, true, nil
}
func (pathSyncFailure) ServiceUpdateLabels(context.Context, string, map[string]string) error {
	return errors.New("fixture-private-docker-error")
}

func TestKrillCLIDomainPaths(t *testing.T) {
	ctx := t.Context()
	_, q, orgs, pool, dep := buildDeployServer(t, nil, pathSyncFailure{})
	srv := server.New(config.Config{AgentAPIEnabled: true}, auth.NewService(q), orgs, q, dep, pathSyncFailure{}, nil, nil)
	srv.SetHostShare(hostshare.NewStore(pool))
	srv.SetAPI(api.NewAuthenticator(q, orgs), api.NewService(q, pathSyncFailure{}, dep))
	h := srv.Router()
	f := seedProvisionOn(t, h, q, orgs)
	owner, err := q.GetUserByEmail(ctx, "prov-owner@k.local")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: owner.ID, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	op := issueAPIToken(t, q, owner.ID, f.orgID, api.LevelOperator)
	const host = "shared.example.test"
	d, err := q.CreateDomain(ctx, db.CreateDomainParams{ApplicationID: f.appID, Host: host, Paths: "/old", Tls: true, Exposed: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetDomainBasicAuth(ctx, db.SetDomainBasicAuthParams{ID: d.ID, BasicAuthUsers: "fixture-private-user:synthetic"}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetDomainAllowedIPs(ctx, db.SetDomainAllowedIPsParams{ID: d.ID, AllowedIps: "192.0.2.5/32"}); err != nil {
		t.Fatal(err)
	}
	other, err := q.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: f.envID, Name: "neighbor", SourceType: "image", Domain: "neighbor.example.test", Port: 80})
	if err != nil {
		t.Fatal(err)
	}
	neighbor, err := q.CreateDomain(ctx, db.CreateDomainParams{ApplicationID: other.ID, Host: host, Paths: "/apix", Tls: true, Exposed: true})
	if err != nil {
		t.Fatal(err)
	}
	ref := i64(f.appID)
	path := "/apps/" + ref
	e := &linkEnv{h: h}
	sid := mcpInit(t, h, op)
	call := func(name, args string) (string, bool) {
		t.Helper()
		code, res := mcpCall(t, h, op, sid, fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args))
		if code != 200 || len(res.Content) != 1 {
			t.Fatalf("MCP %s: HTTP %d", name, code)
		}
		return res.Content[0].Text, res.IsError
	}
	ts := httptest.NewServer(h)
	defer ts.Close()
	run := buildCLI(t, t.TempDir())
	read := func() api.DomainAssignment {
		t.Helper()
		var out api.DomainAssignment
		decodeInto(t, linkREST(e, f.readTok, "GET", path+"/domain-paths?host="+host, ""), &out)
		return out
	}
	const oldHost = "legacy-paths.example.test"
	legacyPaths := make([]string, 1450)
	for i := range legacyPaths {
		legacyPaths[i] = fmt.Sprintf("/legacy//path-%05d", i)
	}
	legacyPaths = append(legacyPaths, "/zz/"+strings.Repeat("&", 4<<20))
	legacy, err := q.CreateDomain(ctx, db.CreateDomainParams{ApplicationID: f.appID, Host: oldHost, Paths: strings.Join(legacyPaths, "\n")})
	if err != nil {
		t.Fatal(err)
	}
	var oldAssignment api.DomainAssignment
	if data := run(t, ts.URL, f.readTok, "", 0, "domain-paths", ref, oldHost); json.Unmarshal(data, &oldAssignment) != nil || oldAssignment.DomainID != legacy.ID || oldAssignment.Revision == "" || !reflect.DeepEqual(oldAssignment.Saved.Paths, legacyPaths) {
		t.Fatal("CLI did not read the complete historical path set")
	}
	before := read()
	if before.AppID != f.appID || before.DomainID != d.ID || before.HostApps != 2 || !reflect.DeepEqual(before.Saved.Paths, []string{"/old"}) {
		t.Fatal(before)
	}
	readArgs := fmt.Sprintf(`{"app":%q,"host":%q}`, ref, host)
	text, failed := call("krill_domain_paths", readArgs)
	var fromMCP, fromCLI api.DomainAssignment
	if cli := run(t, ts.URL, f.readTok, "", 0, "domain-paths", ref, host); failed || json.Unmarshal([]byte(text), &fromMCP) != nil || json.Unmarshal(cli, &fromCLI) != nil || !reflect.DeepEqual(before, fromMCP) || !reflect.DeepEqual(before, fromCLI) {
		t.Fatal("domain read projections disagree")
	}
	body := func(rev, path string) string {
		return fmt.Sprintf(`{"host":%q,"expected_domain_id":%d,"expected_revision":%q,"mode":"prefixes","paths":[%q]}`, host, d.ID, rev, path)
	}
	mcpArgs := func(body string) string { return `{"app":` + fmt.Sprintf("%q", ref) + `,` + body[1:] }
	deny := func(method, suffix, raw string, want int) {
		t.Helper()
		w := linkREST(e, op, method, path+suffix, raw)
		if w.Code != want {
			t.Fatalf("expected %d got %d: %s", want, w.Code, w.Body)
		}
	}
	initial := body(before.Revision, "/api/")
	for _, raw := range []string{body(before.Revision, "/"), body(before.Revision, "/a//b"), body(before.Revision, "/apix/v2"), strings.Replace(initial, `"/api/"`, `null`, 1), strings.Replace(initial, `"/api/"`, `"/bad\ud800"`, 1), strings.Replace(initial, `"/api/"`, `"/api",42`, 1), initial + "{}", strings.Replace(initial, `"host":`, `"host":"other.test","host":`, 1)} {
		want := 400
		if strings.Contains(raw, "apix/v2") {
			want = 409
		}
		deny("PUT", "/domain-paths", raw, want)
	}
	if r := linkREST(e, op, "PUT", "/apps/987654/domain-paths", initial); r.Code != 404 {
		t.Fatalf("foreign target lookup: %d", r.Code)
	}
	var saved api.DomainAssignmentSaved
	cli := run(t, ts.URL, op, initial, 0, "set-domain-paths", ref)
	if json.Unmarshal(cli, &saved) != nil || !saved.Changed || saved.LabelSync != "failed" || saved.Route != "unverified" || !reflect.DeepEqual(saved.Saved.Paths, []string{"/api"}) || strings.Contains(string(cli), "fixture-private") {
		t.Fatalf("unexpected saved receipt: %s", cli)
	}
	actual, err := q.GetDomain(ctx, d.ID)
	if err != nil || actual.BasicAuthUsers != "fixture-private-user:synthetic" || actual.AllowedIps != "192.0.2.5/32" || !actual.Tls || !actual.Exposed || actual.Paths != "/api" {
		t.Fatal("write did not preserve domain fields", err)
	}
	if got, err := q.GetDomain(ctx, neighbor.ID); err != nil || got.Paths != neighbor.Paths || got.Tls != neighbor.Tls {
		t.Fatal("neighbor changed", err)
	}
	deny("PUT", "/domain-paths", initial, 409)
	repeatText, failed := call("krill_set_domain_paths", mcpArgs(body(saved.Revision, "/api")))
	var repeat api.DomainAssignmentSaved
	if failed || json.Unmarshal([]byte(repeatText), &repeat) != nil || repeat.Changed || repeat.Revision != saved.Revision || repeat.LabelSync != "failed" {
		t.Fatalf("fresh no-op: %s", repeatText)
	}
	catchAll := fmt.Sprintf(`{"host":%q,"expected_domain_id":%d,"expected_revision":%q,"mode":"all_paths","paths":[],"confirm_host":%q}`, host, d.ID, saved.Revision, host)
	deny("PUT", "/domain-paths", strings.Replace(catchAll, `,"confirm_host":"shared.example.test"`, "", 1), 400)
	var cleared api.DomainAssignmentSaved
	decodeInto(t, linkREST(e, op, "PUT", path+"/domain-paths", catchAll), &cleared)
	if !cleared.Changed || cleared.Saved.Mode != "all_paths" || len(cleared.Saved.Paths) != 0 {
		t.Fatal(cleared)
	}
	catchAllNeighbor := strings.Replace(strings.Replace(catchAll, fmt.Sprintf(`"expected_domain_id":%d`, d.ID), fmt.Sprintf(`"expected_domain_id":%d`, neighbor.ID), 1), saved.Revision, readNeighborRevision(t, e, op, other.ID, host), 1)
	if w := linkREST(e, op, "PUT", "/apps/"+i64(other.ID)+"/domain-paths", catchAllNeighbor); w.Code != 409 {
		t.Fatalf("second catch-all: %d %s", w.Code, w.Body)
	}
	if _, err := pool.Exec(ctx, `UPDATE users SET is_admin=false WHERE id=$1`, owner.ID); err != nil {
		t.Fatal(err)
	}
	if text, failed := call("krill_set_domain_paths", mcpArgs(body(cleared.Revision, "/api"))); !failed || !strings.HasPrefix(text, "forbidden:") {
		t.Fatalf("open MCP retained instance rights: %q", text)
	}
	if _, err := pool.Exec(ctx, `UPDATE users SET is_admin=true WHERE id=$1`, owner.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE members SET role='member' WHERE user_id=$1 AND organization_id=$2`, owner.ID, f.orgID); err != nil {
		t.Fatal(err)
	}
	revokedCall := fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"krill_set_domain_paths","arguments":%s}}`, mcpArgs(body(cleared.Revision, "/api")))
	if code, _ := mcpCall(t, h, op, sid, revokedCall); code != 401 {
		t.Fatalf("revoked open MCP PAT: %d", code)
	}
	if got := readNeighborRevision(t, e, f.readTok, f.appID, host); got != cleared.Revision {
		t.Fatal("revoked update changed domain paths")
	}
	if _, err := pool.Exec(ctx, `UPDATE members SET role='owner' WHERE user_id=$1 AND organization_id=$2`, owner.ID, f.orgID); err != nil {
		t.Fatal(err)
	}
	if w := linkREST(e, op, http.MethodGet, path+"/domain-paths?host="+host, ""); w.Code != 401 {
		t.Fatalf("role promotion restored old PAT: %d", w.Code)
	}
	op = issueAPIToken(t, q, owner.ID, f.orgID, api.LevelOperator)
	sid = mcpInit(t, h, op)
	detach := fmt.Sprintf(`{"host":%q,"expected_domain_id":%d,"expected_revision":%q,"confirm_host":%q}`, host, d.ID, cleared.Revision, host)
	deny("POST", "/domain-detach", strings.Replace(detach, `"confirm_host":"shared.example.test"`, `"confirm_host":"Shared.example.test"`, 1), 400)
	cli = run(t, ts.URL, op, "", 0, "detach-domain", ref, host, "--expected-domain-id", i64(d.ID), "--expected-revision", cleared.Revision, "--confirm-host", host)
	var removed api.DomainAssignmentRemoved
	if json.Unmarshal(cli, &removed) != nil || !removed.Removed || removed.DomainID != d.ID || removed.LabelSync != "failed" || removed.Route != "unverified" {
		t.Fatalf("detach receipt: %s", cli)
	}
	deny("POST", "/domain-detach", detach, 404)
	if _, err := pool.Exec(ctx, `DELETE FROM api_tokens WHERE user_id=$1 AND org_id=$2 AND level='operator'`, owner.ID, f.orgID); err != nil {
		t.Fatal(err)
	}
	code, _ := mcpCall(t, h, op, sid, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"krill_domain_paths","arguments":`+readArgs+`}}`)
	if code != http.StatusUnauthorized {
		t.Fatalf("revoked token request: %d", code)
	}
}

func readNeighborRevision(t *testing.T, e *linkEnv, token string, appID int64, host string) string {
	t.Helper()
	var out api.DomainAssignment
	decodeInto(t, linkREST(e, token, "GET", "/apps/"+i64(appID)+"/domain-paths?host="+host, ""), &out)
	return out.Revision
}

func TestDomainPathsCompetingClaims(t *testing.T) {
	h, q, orgs, _, _ := buildDeployServer(t, nil, noopEngine{})
	f := seedProvisionOn(t, h, q, orgs)
	ctx := t.Context()
	owner, err := q.GetUserByEmail(ctx, "prov-owner@k.local")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: owner.ID, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	op := issueAPIToken(t, q, owner.ID, f.orgID, api.LevelOperator)
	other, err := q.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: f.envID, Name: "neighbor", SourceType: "image", Domain: "peer.example.test", Port: 80})
	if err != nil {
		t.Fatal(err)
	}
	e := &linkEnv{h: h}
	const shared = "race.example.test"
	apps := []int64{f.appID, other.ID}
	type write struct{ app, body string }
	writes := make([]write, 0, 2)
	for i, id := range apps {
		d, err := q.CreateDomain(ctx, db.CreateDomainParams{ApplicationID: id, Host: shared, Paths: fmt.Sprintf("/old%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		writes = append(writes, write{i64(id), i64(d.ID)})
	}
	for i, w := range writes {
		rev := readNeighborRevision(t, e, op, apps[i], shared)
		writes[i].body = fmt.Sprintf(`{"host":%q,"expected_domain_id":%s,"expected_revision":%q,"mode":"prefixes","paths":["/api"]}`, shared, w.body, rev)
	}
	codes := make(chan int, 2)
	start := make(chan struct{})
	var workers sync.WaitGroup
	for _, w := range writes {
		workers.Go(func() { <-start; codes <- linkREST(e, op, "PUT", "/apps/"+w.app+"/domain-paths", w.body).Code })
	}
	close(start)
	workers.Wait()
	a, b := <-codes, <-codes
	if !(a == 200 && b == 409 || a == 409 && b == 200) {
		t.Fatalf("competing claims: HTTP %d and %d", a, b)
	}
}
