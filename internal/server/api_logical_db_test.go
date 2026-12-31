package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/dbservice"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/oplock"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"
)

func TestLogicalDBAPIScope(t *testing.T) {
	ctx := t.Context()
	f, pool := newProvisionServer(t, nil)
	op, _ := dbOperator(t, f)
	ld, pg, cache := dataFixture(t, f)
	e := &linkEnv{h: f.h}
	call := linkMCP(t, e, op)
	orgs := org.NewService(f.q)
	other, err := orgs.CreateOrg(ctx, mkUser(t, f.q, "other@example.test"), "Other")
	if err != nil {
		t.Fatal(err)
	}
	foreign := seedMCPApp(t, f.q, orgs, other.ID)
	chain, err := f.q.GetApplicationChain(ctx, f.appID)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := orgs.CreateEnvironment(ctx, chain.ProjectID, "stage")
	if err != nil {
		t.Fatal(err)
	}
	stageRoute := "/environments/proj/stage/databases"
	if w := linkREST(e, op, "GET", stageRoute, ""); w.Code != 200 || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatal("expected empty environment")
	}
	check := func(method, path, body string, want int) {
		t.Helper()
		w := linkREST(e, op, method, path, body)
		if w.Code != want || strings.Contains(w.Body.String(), "write-canary") {
			t.Fatalf("%s: want %d, got %d", path, want, w.Code)
		}
	}
	check("GET", stageRoute+"/"+i64(ld.ID), "", 404)
	check("GET", stageRoute+"/"+i64(ld.ID)+"/stats", "", 404)
	check("GET", "/apps/"+i64(foreign)+"/db-links", "", 404)
	check("POST", "/apps/"+i64(foreign)+"/unlink-database", pg, 404)
	if text, failed := call("krill_list_db_links", `{"app":"`+i64(foreign)+`"}`); !failed || !strings.HasPrefix(text, "not_found:") {
		t.Fatal("foreign app disclosed")
	}
	for _, invalid := range []string{"/environments/proj%2Fprod/prod/databases", dbRoute + "/0", dbRoute + "/9223372036854775808", dbRoute + "?stats=true"} {
		check("GET", invalid, "", 400)
	}
	mutate := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	mutate(`UPDATE logical_databases SET environment_id=$1 WHERE id=$2`, stage.ID, ld.ID)
	check("GET", stageRoute, "", 404)
	check("GET", "/apps/"+i64(f.appID)+"/db-links", "", 404)
	check("POST", unlinkRoute, pg, 404)
	mutate(`UPDATE logical_databases SET environment_id=$1 WHERE id=$2`, f.envID, ld.ID)
	mutate(`UPDATE db_instances SET organization_id=$1,name=name||'write-canary' WHERE organization_id=$2`, other.ID, f.orgID)
	check("GET", dbRoute, "", 404)
	check("GET", dbRoute+"/"+i64(ld.ID), "", 404)
	check("GET", dbRoute+"/"+i64(ld.ID)+"/stats", "", 404)
	check("POST", unlinkRoute, pg, 404)
	check("POST", unlinkRoute, cache, 404)
	check("GET", "/apps/"+i64(f.appID)+"/db-links", "", 404)
	check("GET", "/apps/"+i64(f.appID)+"/config", "", 404)
	if links, err := f.q.ListDBLinksByApplication(ctx, f.appID); err != nil || len(links) != 2 {
		t.Fatal("broken chain changed links")
	}
}

func TestLogicalDBAPIIngress(t *testing.T) {
	f, pool := newProvisionServer(t, nil)
	op, _ := dbOperator(t, f)
	ld, pg, _ := dataFixture(t, f)
	cfg := config.Config{AgentAPIEnabled: true}
	run := buildCLI(t, t.TempDir())
	for mode, h := range map[string]http.Handler{
		"off":    server.New(config.Config{}, auth.NewService(f.q), org.NewService(f.q), f.q, nil, nil, nil, nil).Router(),
		"fixed":  server.InstalledIngressHTTP(pool, nil, &server.ClientIngressBackends{Config: cfg}, panel.Tokens{}, api.NewService(f.q, nil, nil)),
		"return": server.IngressReturnHTTP(pool, cfg, api.NewService(f.q, nil, nil)),
	} {
		t.Run(mode, func(t *testing.T) {
			e := &linkEnv{h: h}
			ts := httptest.NewServer(h)
			defer ts.Close()
			run(t, ts.URL, op, pg, 2, "unlink-database", i64(f.appID))
			run(t, ts.URL, op, "", 2, "db-links", i64(f.appID))
			for _, path := range []string{dbRoute, dbRoute + "/" + i64(ld.ID), dbRoute + "/" + i64(ld.ID) + "/stats", "/apps/proj/prod/web/db-links"} {
				if w := linkREST(e, op, "GET", path, ""); w.Code != 404 {
					t.Fatalf("%s: %d", path, w.Code)
				}
			}
			w := linkREST(e, op, "POST", unlinkRoute, pg)
			if mode == "off" {
				if w.Code != 404 {
					t.Fatal("API enabled")
				}
				return
			}
			if w.Code != 423 || !strings.Contains(w.Body.String(), "ingress_gateway_locked") {
				t.Fatalf("unlink: HTTP %d", w.Code)
			}
			if mode == "fixed" {
				text, failed := linkMCP(t, e, op)("krill_unlink_database", `{"app":"proj/prod/web",`+pg[1:])
				if !failed || !strings.HasPrefix(text, "ingress_gateway_locked:") {
					t.Fatal("fixed ingress accepted unlink")
				}
			}
		})
	}
	if _, err := pool.Exec(t.Context(), `UPDATE domains SET via_relay=true WHERE application_id=$1`, f.appID); err != nil {
		t.Fatal(err)
	}
	if w := linkREST(&linkEnv{h: f.h}, op, "POST", unlinkRoute, pg); w.Code != 423 {
		t.Fatalf("via relay: %d", w.Code)
	}
}

func TestLogicalDBAPIUnlinkAndDeploy(t *testing.T) {
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgs := org.NewService(q)
	hub := deploy.NewLogHub()
	eng := &resourcesEngine{}
	dep := deploy.New(eng, noopBuilder{}, deploy.NewDBStore(q, pool), hub, "test")
	dep.Start(context.Background())
	defer dep.Stop()
	s := server.New(config.Config{AgentAPIEnabled: true}, auth.NewService(q), orgs, q, dep, eng, hub, nil)
	svc := api.NewService(q, eng, dep)
	s.SetAPI(api.NewAuthenticator(q, orgs), svc)
	f := seedProvisionOn(t, s.Router(), q, orgs)
	op, m := dbOperator(t, f)
	ld, pg, cache := dataFixture(t, f)
	chain, err := q.GetApplicationChain(ctx, f.appID)
	if err != nil {
		t.Fatal(err)
	}
	const env = "MODE=write-canary"
	if err := q.UpdateApplicationEnv(ctx, db.UpdateApplicationEnvParams{ID: f.appID, EnvText: env}); err != nil {
		t.Fatal(err)
	}
	e := &linkEnv{h: f.h}
	waitDeployment(t, q, dep.Enqueue(f.appID, "manual"), "done")
	initial := eng.last.Load()
	if initial == nil || initial.Env["DB_URL"] == "" || initial.Env["CACHE"] == "" {
		t.Fatal("missing initial links")
	}
	check := func(body string, want int) {
		t.Helper()
		if w := linkREST(e, op, "POST", unlinkRoute, body); w.Code != want {
			t.Fatalf("want %d, got %d", want, w.Code)
		}
	}
	for _, key := range []string{oplock.CloneProject(chain.ProjectID), api.EnvReservationLock(f.appID), oplock.LogicalDB(ld.ID)} {
		if !oplock.TryAcquire(key) {
			t.Fatal("unexpected reservation")
		}
		w := linkREST(e, op, "POST", unlinkRoute, pg)
		oplock.Release(key)
		if w.Code != 409 {
			t.Fatalf("reservation: %d", w.Code)
		}
	}
	svc.SetDomainWriteLock(func(context.Context) (func(), error) { return nil, errors.New("write-canary") })
	check(pg, 423)
	// A change after preflight must beat even a request with valid initial rights.
	svc.SetDomainWriteLock(func(ctx context.Context) (func(), error) {
		return func() {}, q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: m.ID, Role: "member"})
	})
	check(pg, 403)
	if err := q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: m.ID, Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	assertRoleRevokedPAT(t, e, op, nil)
	op = issueAPIToken(t, q, m.UserID, f.orgID, api.LevelOperator)
	svc.SetDomainWriteLock(nil)
	svc.SetConnectionStats(func(ctx context.Context, _ dbservice.Instance, _ dbservice.LogicalDB) (dbservice.ConnStats, error) {
		return dbservice.ConnStats{Max: 100}, q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: m.UserID, IsAdmin: false})
	})
	if w := linkREST(e, op, "GET", dbRoute+"/"+i64(ld.ID)+"/stats", ""); w.Code != 403 {
		t.Fatalf("grant lost during probe: %d", w.Code)
	}
	if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: m.UserID, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	check(strings.Replace(pg, `"DB_URL"`, `"CACHE"`, 1), 409)
	check(pg, 200)
	check(pg, 404)
	if eng.updates.Load() != 1 || eng.last.Load() != initial {
		t.Fatal("unlink applied a deploy")
	}
	if a, err := q.GetApplication(ctx, f.appID); err != nil || a.EnvText != env {
		t.Fatal("unlink changed literal settings")
	}
	if _, err := q.GetLogicalDatabase(ctx, ld.ID); err != nil {
		t.Fatal("unlink removed database")
	}
	pending := func(want ...string) {
		t.Helper()
		var cfg api.AppConfig
		w := linkREST(e, op, "GET", "/apps/"+i64(f.appID)+"/config", "")
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &cfg) != nil || !cfg.Pending.Known || !slices.Equal(cfg.Pending.Sections, want) {
			t.Fatal("unexpected pending state")
		}
	}
	pending("env")
	waitDeployment(t, q, dep.Enqueue(f.appID, "manual"), "done")
	next := eng.last.Load()
	if _, present := next.Env["DB_URL"]; present || next.Env["CACHE"] != initial.Env["CACHE"] || next.Env["MODE"] != "write-canary" || eng.updates.Load() != 2 {
		t.Fatal("next deployment changed wrong variables")
	}
	pending()
	// Simulate a panel unlink and a replacement while the API waits for the gateway.
	svc.SetDomainWriteLock(func(ctx context.Context) (func(), error) {
		if _, err := pool.Exec(ctx, `DELETE FROM app_db_links WHERE application_id=$1 AND var_name='CACHE'`, f.appID); err != nil {
			return nil, err
		}
		_, err := q.CreateDBLink(ctx, db.CreateDBLinkParams{ApplicationID: f.appID, InstanceID: &f.cacheID, VarName: "CACHE", Field: "url", Scheme: "redis"})
		return func() {}, err
	})
	check(cache, 404)
	if rows, err := q.ListDBLinksByApplication(ctx, f.appID); err != nil || len(rows) != 1 || rows[0].VarName != "CACHE" {
		t.Fatal("replacement lost")
	}
}

func TestLogicalDBAPIConcurrentDelete(t *testing.T) {
	f, _ := newProvisionServer(t, noopEngine{})
	op, _ := dbOperator(t, f)
	ld, pg, _ := dataFixture(t, f)
	chain, err := f.q.GetApplicationChain(t.Context(), f.appID)
	if err != nil {
		t.Fatal(err)
	}
	path := "/orgs/" + i64(f.orgID) + "/projects/" + i64(chain.ProjectID) + "/environments/" + i64(f.envID) + "/databases/" + i64(ld.ID) + "/delete"
	cookie := loginAs(t, f.q, "prov-owner@k.local")
	key := oplock.LogicalDB(ld.ID)
	if !oplock.TryAcquire(key) {
		t.Fatal("unexpected database reservation")
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- postForm(t, f.h, path, cookie, url.Values{}) }()
	deadline := time.Now().Add(3 * time.Second)
	for !oplock.Held(oplock.CloneProject(chain.ProjectID)) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	deleting := oplock.Held(oplock.CloneProject(chain.ProjectID))
	w := linkREST(&linkEnv{h: f.h}, op, "POST", unlinkRoute, pg)
	oplock.Release(key)
	if rec := <-done; !deleting || w.Code != 409 || !hasErrFlash(rec) {
		t.Fatal("expected unlink conflict and refused database deletion")
	}
	if links, err := f.q.ListDBLinksByApplication(t.Context(), f.appID); err != nil || len(links) != 2 {
		t.Fatal("concurrent delete lost a binding")
	}
}
