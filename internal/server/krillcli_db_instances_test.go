package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/server"
)

func TestDBInstancesAPI(t *testing.T) {
	f, pool := newProvisionServer(t, nil)
	ctx := t.Context()
	e := &linkEnv{h: f.h}
	const base = "/db-instances"
	own := base + "/" + i64(f.instID)
	other, err := org.NewService(f.q).CreateOrg(ctx, mkUser(t, f.q, "foreign@example.test"), "other")
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := f.q.CreateDBInstance(ctx, db.CreateDBInstanceParams{
		OrganizationID: other.ID, Name: "outside", Engine: "postgres", AppName: "fixture-outside",
		Image: "postgres:17", SuperuserPassword: "never-share-this", NodeHostname: "private-node",
	})
	if err != nil {
		t.Fatal(err)
	}
	check := func(method, path, body string, code int) string {
		t.Helper()
		w := linkREST(e, f.provTok, method, path, body)
		if w.Code != code || strings.Contains(w.Body.String(), "never-share-this") || strings.Contains(w.Body.String(), "private-node") {
			t.Fatalf("%s %s: status %d, expected %d", method, path, w.Code, code)
		}
		return w.Body.String()
	}
	var rows []struct{ ID int64 }
	if err := json.Unmarshal([]byte(check(http.MethodGet, base, "", 200)), &rows); err != nil || len(rows) != 2 || rows[0].ID != f.instID || rows[1].ID != f.cacheID {
		t.Fatal("inventory must contain only the organization's instance")
	}
	ld, _, _ := dataFixture(t, f)
	foreignApp := seedMCPApp(t, f.q, org.NewService(f.q), other.ID)
	if _, err := pool.Exec(ctx, `INSERT INTO app_db_links(application_id,var_name,scheme,field,logical_database_id) VALUES ($1,'FOREIGN_DB','postgresql','url',$2)`, foreignApp, ld.ID); err != nil {
		t.Fatal(err)
	}
	rest := check(http.MethodGet, own, "", 200)
	var details api.DBInstanceDetail
	if err := json.Unmarshal([]byte(rest), &details); err != nil {
		t.Fatal(err)
	}
	for _, c := range details.Consumers {
		if c.Kind == "app" && c.ID == foreignApp {
			t.Fatal("foreign consumer disclosed")
		}
	}
	if len(details.Consumers) != 2 {
		t.Fatal("expected the valid resource and app chains")
	}
	check(http.MethodGet, base+"/"+i64(foreign.ID), "", 404)
	check(http.MethodGet, own+"/placement", "", 403)
	check(http.MethodPost, base+"/"+i64(foreign.ID)+"/deploy", "not-json", 403)
	call := linkMCP(t, e, f.provTok)
	text, failed := call("krill_get_db_instance", `{"id":`+i64(f.instID)+`}`)
	if failed {
		t.Fatal("MCP and REST must both expose the organization instance")
	}
	live := httptest.NewServer(f.h)
	t.Cleanup(live.Close)
	cli := buildCLI(t, t.TempDir())
	var want any
	if err := json.Unmarshal([]byte(rest), &want); err != nil {
		t.Fatal(err)
	}
	for _, payload := range [][]byte{[]byte(text), cli(t, live.URL, f.readTok, "", 0, "db-instance", i64(f.instID))} {
		var got any
		if err := json.Unmarshal(payload, &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatal("database instance response differs across transports")
		}
	}
	op, member := dbOperator(t, f)
	cfg := config.Config{AgentAPIEnabled: true}
	fixed := server.InstalledIngressHTTP(pool, nil, &server.ClientIngressBackends{Config: cfg}, panel.Tokens{}, api.NewService(f.q, nil, nil))
	if w := linkREST(&linkEnv{h: fixed}, op, "POST", own+"/deploy", `{}`); w.Code != 423 || !strings.Contains(w.Body.String(), "ingress_gateway_locked") {
		t.Fatal("fixed ingress did not refuse database mutation")
	}
	call = linkMCP(t, e, op)
	if _, failed := call("krill_db_instance_diagnostics", `{"id":`+i64(f.instID)+`}`); failed {
		t.Fatal("operator diagnostics denied")
	}
	if err := f.q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: member.ID, Role: "member"}); err != nil {
		t.Fatal(err)
	}
	if text, failed := call("krill_stop_db_instance", `{"id":`+i64(foreign.ID)+`,"confirm":true,"expected_revision":"bogus","request_id":"bogus"}`); !failed || !strings.HasPrefix(text, "unauthorized:") {
		t.Fatal("open MCP session retained revoked write permissions")
	}
}
