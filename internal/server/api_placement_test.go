package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/oplock"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"
)

func placementServer(t *testing.T, eng docker.Engine) runtimeFixture {
	t.Helper()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgs := org.NewService(q)
	hub := deploy.NewLogHub()
	dep := deploy.New(eng, noopBuilder{}, deploy.NewDBStore(q, pool), hub, "placement-test")
	dep.Start(t.Context())
	t.Cleanup(dep.Stop)
	srv := server.New(config.Config{AgentAPIEnabled: true}, auth.NewService(q), orgs, q, dep, eng, hub, nil)
	svc := api.NewService(q, eng, dep)
	srv.SetAPI(api.NewAuthenticator(q, orgs), svc)
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(ts.Close)
	ui, cookie, id := domainFixture(t, ts.Config.Handler, q, orgs, "placement.example.test")
	chain, err := q.GetApplicationChain(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	u, err := q.GetUserByEmail(t.Context(), "owner@k.local")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetUserAdmin(t.Context(), db.SetUserAdminParams{ID: u.ID, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	return runtimeFixture{Server: ts, pool: pool, q: q, dep: dep, svc: svc, id: id, orgID: chain.OrgID, uid: u.ID, ui: ui, cookie: cookie,
		operator: issueAPIToken(t, q, u.ID, chain.OrgID, api.LevelOperator), write: issueAPIToken(t, q, u.ID, chain.OrgID, api.LevelWrite)}
}

type placementWire struct {
	ID       int64    `json:"id"`
	Mode     string   `json:"mode"`
	Revision string   `json:"revision"`
	Nodes    []string `json:"node_ids"`
	Eligible []string `json:"eligible_node_ids"`
	Sync     *struct {
		Status                        string
		Set, Cleared, Failed, Skipped []string
	} `json:"label_sync"`
}

func placementRequest(t *testing.T, f runtimeFixture, token, ref, body string, want int) placementWire {
	t.Helper()
	method := "GET"
	if body != "" {
		method = "PUT"
	}
	r, err := http.NewRequestWithContext(t.Context(), method, f.URL+"/api/v1/apps/"+ref+"/placement", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+token)
	res, err := f.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil || strings.Contains(string(data), "canary") || strings.Contains(string(data), "replicas") {
		t.Fatal("unsafe placement response", err)
	}
	if res.StatusCode != want {
		t.Fatalf("%s expected %d, got %d: %s", method, want, res.StatusCode, data)
	}
	var out placementWire
	if want == 200 && (json.Unmarshal(data, &out) != nil || out.ID != f.id || out.Revision == "" || out.Nodes == nil || out.Eligible == nil || (out.Sync != nil) != (body != "")) {
		t.Fatalf("incomplete response: %s", data)
	}
	return out
}

func readyNode(id string) docker.SwarmNode {
	return docker.SwarmNode{ID: id, State: "ready", Availability: "active", Hostname: "canary", Addr: "canary"}
}

func TestPlacementSelection(t *testing.T) {
	eng := &nodesEngine{live: []docker.SwarmNode{readyNode("B"), readyNode("A"), readyNode("C"), readyNode("D")}}
	eng.live[2].Availability = "drain"
	eng.live[3].State = "down"
	f := placementServer(t, eng)
	ref := i64(f.id)
	read := func() placementWire { return placementRequest(t, f, f.operator, ref, "", 200) }
	before := read()
	if before.Mode != "any" || len(before.Nodes) != 0 || !slices.Equal(before.Eligible, []string{"A", "B"}) {
		t.Fatal(before)
	}
	for _, bad := range []string{
		`"mode":"pin","node_ids":[]`, `"mode":"global","node_ids":[]`, `"mode":"any"`,
		`"mode":"any","node_ids":["A"]`, `"mode":"all","node_ids":[]`, `"mode":"pin","node_ids":[null]`,
		`"mode":"pin","node_ids":["A","A"]`, `"mode":"pin","node_ids":["A"],"label":"canary"`,
		`"mode":"any","mode":"pin","node_ids":["A"]`, `"Mode":"any","node_ids":[]`, `"mode":"pin","node_ids":["\ud800"]`,
	} {
		f.request(t, f.operator, "placement", draft(before.Revision, bad), 400)
	}
	for _, node := range []string{"removed", "C", "D"} {
		f.request(t, f.operator, "placement", draft(before.Revision, fmt.Sprintf(`"mode":"pin","node_ids":["A",%q]`, node)), 409)
	}
	eng.live = eng.live[1:]
	pin := `"mode":"pin","node_ids":["A"]`
	f.request(t, f.operator, "placement", draft(before.Revision, pin), 409)
	current := read()
	if current.Mode != "any" || current.Revision == before.Revision {
		t.Fatal(current)
	}
	// A panel re-save during maintenance must not permanently remove a drained
	// member from global placement. Only the departed ID is filtered out.
	form := url.Values{"placement_mode": {"global"}, "placement_nodes": {"A", "C", "removed"}}
	if rec := postForm(t, f.Config.Handler, f.ui+"/placement", f.cookie, form); hasErrFlash(rec) {
		t.Fatal(flashText(rec))
	}
	f.request(t, f.operator, "placement", draft(current.Revision, pin), 409)
	if got := read(); got.Mode != "global" || !slices.Equal(got.Nodes, []string{"A", "C"}) {
		t.Fatal(got)
	}
	owner := "1000"
	if _, err := f.q.CreateVolume(t.Context(), db.CreateVolumeParams{ApplicationID: f.id, Name: "data", MountPath: "/data", Owner: &owner}); err != nil {
		t.Fatal(err)
	}
	f.request(t, f.operator, "placement", draft(read().Revision, `"mode":"any","node_ids":[]`), 409)
}

type placementRecorder struct {
	nodesEngine
	changes int
}

func (e *placementRecorder) NodeSetLabel(context.Context, string, string, string) error {
	e.changes++
	return nil
}

func (e *placementRecorder) NodeDeleteLabel(context.Context, string, string) error {
	e.changes++
	return nil
}

func TestPlacementCommitFailure(t *testing.T) {
	eng := &placementRecorder{nodesEngine: nodesEngine{live: []docker.SwarmNode{readyNode("A"), readyNode("B")}}}
	f := placementServer(t, eng)
	before := placementRequest(t, f, f.operator, i64(f.id), "", 200)
	// Fail COMMIT itself, after the UPDATE and revision read have succeeded.
	if _, err := f.pool.Exec(t.Context(), `CREATE FUNCTION refuse_placement() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN RAISE EXCEPTION 'canary'; END $$;
	CREATE CONSTRAINT TRIGGER refuse_placement AFTER UPDATE ON applications
	DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION refuse_placement()`); err != nil {
		t.Fatal(err)
	}
	placementRequest(t, f, f.operator, i64(f.id), draft(before.Revision, `"mode":"pin","node_ids":["A"]`), 500)
	after := placementRequest(t, f, f.operator, i64(f.id), "", 200)
	if after.Revision != before.Revision || after.Mode != "any" || eng.changes != 0 {
		t.Fatal("failed commit changed placement or labels")
	}
}

func TestPlacementAccess(t *testing.T) {
	f := placementServer(t, nodesEngine{live: []docker.SwarmNode{readyNode("A")}})
	ctx := t.Context()
	id := i64(f.id)
	before := placementRequest(t, f, f.operator, id, "", 200)
	body := draft(before.Revision, `"mode":"pin","node_ids":["A"]`)
	for _, level := range []api.Level{api.LevelRead, api.LevelWrite, api.LevelProvision} {
		token := issueAPIToken(t, f.q, f.uid, f.orgID, level)
		f.request(t, token, "config", "", 200)
		placementRequest(t, f, token, "99999", "", 403)
		placementRequest(t, f, token, "99999", "{", 403)
	}
	other, err := org.NewService(f.q).CreateOrg(ctx, f.uid, "Other")
	if err != nil {
		t.Fatal(err)
	}
	foreign := issueAPIToken(t, f.q, f.uid, other.ID, api.LevelOperator)
	installed := server.InstalledIngressHTTP(f.pool, nil, &server.ClientIngressBackends{}, panel.Tokens{}, api.NewService(f.q, nil, nil))
	sid := mcpInit(t, installed, f.operator)
	for method, tool := range map[string]string{"GET": "krill_app_placement", "PUT": "krill_set_placement"} {
		payload := ""
		if method == "PUT" {
			payload = body
		}
		placementRequest(t, f, foreign, id, payload, 404)
		r := httptest.NewRequest(method, "/api/v1/apps/"+id+"/placement", strings.NewReader(payload))
		r.Header.Set("Authorization", "Bearer "+f.operator)
		rec := httptest.NewRecorder()
		installed.ServeHTTP(rec, r)
		if method == "GET" && rec.Code != 404 || method == "PUT" && rec.Code != 423 {
			t.Fatalf("fixed %s: %d", method, rec.Code)
		}
		_, result := mcpCall(t, installed, f.operator, sid, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"`+tool+`","arguments":{}}}`)
		if !result.IsError || !strings.HasPrefix(result.Content[0].Text, "ingress_gateway_locked:") {
			t.Fatal(tool)
		}
	}
	f.svc.SetDomainWriteLock(func(context.Context) (func(), error) { return nil, errors.New("canary") })
	func() {
		key := oplock.AppPlacement(f.id)
		if !oplock.TryAcquire(key) {
			t.Fatal("placement busy before test")
		}
		defer oplock.Release(key)
		placementRequest(t, f, f.operator, id, body, 409)
	}()
	placementRequest(t, f, f.operator, id, body, 423)
	placementRequest(t, f, f.operator, id, "", 423)
	f.svc.SetDomainWriteLock(nil)
	if err := f.q.SetDomainViaRelayByHost(ctx, db.SetDomainViaRelayByHostParams{Host: "placement.example.test", ViaRelay: true}); err != nil {
		t.Fatal(err)
	}
	for _, payload := range []string{"", body} {
		placementRequest(t, f, f.operator, id, payload, 423)
	}
	if rec := postForm(t, f.Config.Handler, f.ui+"/placement", f.cookie, url.Values{"placement_mode": {"any"}}); !hasErrFlash(rec) {
		t.Fatal("form accepted relay placement")
	}
}

type placementBody struct {
	io.Reader
	beforeRead func()
}

func (b *placementBody) Read(p []byte) (int, error) {
	if b.beforeRead != nil {
		b.beforeRead()
		b.beforeRead = nil
	}
	return b.Reader.Read(p)
}

func TestPlacementGrantExpiresBeforeLookup(t *testing.T) {
	f := placementServer(t, nodesEngine{live: []docker.SwarmNode{readyNode("A")}})
	body := &placementBody{strings.NewReader(draft("stale", `"mode":"any","node_ids":[]`)), func() {
		if err := f.q.SetUserAdmin(t.Context(), db.SetUserAdminParams{ID: f.uid}); err != nil {
			t.Fatal(err)
		}
	}}
	r := httptest.NewRequest(http.MethodPut, "/api/v1/apps/99999/placement", body)
	r.Header.Set("Authorization", "Bearer "+f.operator)
	rec := httptest.NewRecorder()
	f.Config.Handler.ServeHTTP(rec, r)
	if rec.Code != 403 {
		t.Fatalf("looked up app after demotion: %d", rec.Code)
	}
}

func TestPlacementFormCannotRestoreDeletedLabels(t *testing.T) {
	eng := &placementRaceEngine{labels: map[string]map[string]string{"A": {"krill.place.9999": "1"}}}
	f := placementServer(t, eng)
	key := "krill.place." + i64(f.id)
	eng.labels["A"][key] = "1"
	body := &placementBody{strings.NewReader("placement_mode=pin&placement_nodes=A"), func() {
		if rec := postForm(t, f.Config.Handler, f.ui+"/delete", f.cookie, url.Values{}); rec.Code != 303 || hasErrFlash(rec) {
			t.Fatal("delete failed")
		}
	}}
	r := httptest.NewRequest(http.MethodPost, f.ui+"/placement", body)
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(f.cookie)
	rec := httptest.NewRecorder()
	f.Config.Handler.ServeHTTP(rec, r)
	if rec.Code != 404 || eng.labels["A"][key] != "" || eng.labels["A"]["krill.place.9999"] != "1" {
		t.Fatalf("stale form after delete: HTTP %d, labels %v", rec.Code, eng.labels)
	}
}

func TestPlacementOwnerFormsWaitForPlacement(t *testing.T) {
	f := placementServer(t, nodesEngine{live: []docker.SwarmNode{readyNode("A"), readyNode("B")}})
	ctx := t.Context()
	v, err := f.q.CreateVolume(ctx, db.CreateVolumeParams{ApplicationID: f.id, Name: "old", MountPath: "/old"})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/volumes", "/volumes/" + i64(v.ID) + "/owner"} {
		if err := f.q.SetApplicationPlacement(ctx, db.SetApplicationPlacementParams{ID: f.id, PlacementMode: "pin", PlacementNodes: "A"}); err != nil {
			t.Fatal(err)
		}
		form := url.Values{"owner": {"1000"}, "name": {"new"}, "mount_path": {"/new"}}
		body := &placementBody{strings.NewReader(form.Encode()), func() {
			rev := placementRequest(t, f, f.operator, i64(f.id), "", 200).Revision
			placementRequest(t, f, f.operator, i64(f.id), draft(rev, `"mode":"any","node_ids":[]`), 200)
		}}
		r := httptest.NewRequest(http.MethodPost, f.ui+path, body)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(f.cookie)
		rec := httptest.NewRecorder()
		f.Config.Handler.ServeHTTP(rec, r)
		if !hasErrFlash(rec) {
			t.Fatal("stale placement admitted an owner", path)
		}
	}
	vols, err := f.q.ListVolumesByApplication(ctx, f.id)
	if err != nil || len(vols) != 1 || vols[0].Owner != nil {
		t.Fatal("owner saved on any", err)
	}
}
