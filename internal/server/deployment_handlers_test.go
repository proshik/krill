package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/dbservice"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"
)

func TestSignalsDeploymentHeads(t *testing.T) {
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	svc := org.NewService(q)
	o, err := svc.CreateOrg(ctx, mkUser(t, q, "owner@example.org"), "Shop")
	if err != nil {
		t.Fatal(err)
	}
	p, err := svc.CreateProject(ctx, o.ID, "store", "")
	if err != nil {
		t.Fatal(err)
	}
	e, err := svc.CreateEnvironment(ctx, p.ID, "production")
	if err != nil {
		t.Fatal(err)
	}
	other, err := svc.CreateEnvironment(ctx, p.ID, "test")
	if err != nil {
		t.Fatal(err)
	}
	app := func(env int64, name string) int64 {
		a, err := q.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: env, Name: name, Image: "shop", Tag: "latest", Domain: name + ".example.org", Port: 80, SourceType: "image"})
		if err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	web, api, outside := app(e.ID, "web"), app(e.ID, "api"), app(other.ID, "outside")
	// Equal start and finish times deliberately make the deployment ID decisive.
	attempt := func(id int64, status, tag string) {
		_, err := pool.Exec(ctx, `INSERT INTO deployments(application_id,status,trigger,image_tag,started_at,finished_at,error_message,log)
			VALUES($1,$2,'manual',$3,'2026-01-01',CASE WHEN $2='running' THEN NULL ELSE '2026-01-01'::timestamptz END,
			CASE WHEN $2='error' THEN 'probe failed' ELSE '' END,'build details')`, id, status, tag)
		if err != nil {
			t.Fatal(err)
		}
	}
	attempt(web, "done", "shop:1")
	attempt(web, "error", "shop:2")
	attempt(api, "error", "api:1")
	attempt(outside, "error", "outside:1")
	eng := runsEngine{snap: &runsSnapshot{state: docker.ServiceState{Found: true, Desired: 1, Running: 1}, tasks: []docker.TaskPlacement{{NodeID: "n1", State: "running", Desired: "running"}}}}
	hub := deploy.NewLogHub()
	h := server.New(config.Config{Network: "krill-net"}, auth.NewService(q), svc, q, nil, eng, hub, dbservice.New(nil, dbservice.NewDBStore(q), hub, "krill-net")).Router()
	base := "/orgs/" + i64(o.ID) + "/projects/" + i64(p.ID) + "/environments/" + i64(e.ID)
	f := sheetFixture{h: h, cookie: loginAs(t, q, "owner@example.org"), base: base + "/apps/" + i64(web)}
	for _, path := range []string{base, base + "/statuses"} {
		body := f.get(t, path)
		if strings.Count(body, "deploy failed") != 2 || !strings.Contains(body, "latest deployment of api failed") || !strings.Contains(body, "online") {
			t.Errorf("%s: expected both markers, live health and a single notice for the latest in-scope failure: %s", path, plainText(body))
		}
		if strings.Contains(body, "probe failed") || strings.Contains(body, "build details") || strings.Contains(body, "outside:1") {
			t.Error("private details reached the map")
		}
	}
	poll := f.base + "/deployments-list"
	for _, path := range []string{f.base, poll} {
		body := f.get(t, path)
		if headState(body) != "online" || !strings.Contains(body, "latest deployment failed") || !strings.Contains(body, "probe failed") || !strings.Contains(body, "shop:1") {
			t.Errorf("%s: missing independent deployment result", path)
		}
	}
	if body := f.get(t, base+"/apps/"+i64(api)+"/deployments-list"); strings.Contains(body, "last successful deployment") || !strings.Contains(body, "latest deployment failed") {
		t.Error("first failure is not a release")
	}
	member := mkUser(t, q, "reader@example.org")
	membership, err := q.CreateMember(ctx, db.CreateMemberParams{OrganizationID: o.ID, UserID: member, Role: "member"})
	if err != nil {
		t.Fatal(err)
	}
	f.cookie = loginAs(t, q, "reader@example.org")
	page := f.get(t, f.base)
	for _, body := range []string{page, f.get(t, poll)} {
		if strings.Contains(body, `form="deploy-again"`) || strings.Contains(body, `form="stop-form"`) ||
			strings.Contains(body, `form="reload-form"`) || strings.Contains(body, `form="apply-form"`) ||
			strings.Contains(body, `form="rebuild-form"`) || strings.Contains(body, `/rollback"`) || !strings.Contains(body, "latest deployment failed") {
			t.Error("member needs read-only deployment details")
		}
	}
	// The open page survives a role change and a retag from another client.
	if err := q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: membership.ID, Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	if err := q.UpdateApplicationImage(ctx, db.UpdateApplicationImageParams{ID: web, Image: "store/web", Tag: "new"}); err != nil {
		t.Fatal(err)
	}
	updated := f.get(t, poll)
	if !strings.Contains(page, `id="app-configured"`) || !oobRE("app-configured").MatchString(updated) || !strings.Contains(updated, "configured: store/web:new") {
		t.Error("poll must refresh the configured image independently of deployment records")
	}
	for _, id := range []string{"stop-form", "deploy-again", "reload-form"} {
		if !strings.Contains(updated, `form="`+id+`"`) || !strings.Contains(page, `id="`+id+`"`) {
			t.Errorf("promoted member needs a working button and persistent form %s", id)
		}
	}
	attempt(api, "done", "api:2")
	attempt(web, "running", "shop:3")
	if body := f.get(t, poll); !strings.Contains(body, "rolling out") || strings.Contains(body, "latest deployment failed") || strings.Count(plainText(body), "shop:2") != 1 || !strings.Contains(body, "shop:1") {
		t.Error("retry must move the old failure into history exactly once")
	}
	refresh := f.get(t, base+"/statuses")
	for _, id := range []string{"canvas-notice", "cf-s-app-" + i64(web), "cf-s-app-" + i64(api)} {
		if !oobRE(id).MatchString(refresh) || strings.Contains(refresh, "failed") {
			t.Errorf("missing empty replacement for %s", id)
		}
	}
}

func TestDeploymentsListShowsRows(t *testing.T) {
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	ctx := context.Background()

	// owner + org + project + environment + application + deployment
	hash, _ := auth.HashPassword("pw")
	u, _ := q.CreateUser(ctx, db.CreateUserParams{Email: "o@k", PasswordHash: hash})
	orgSvc := org.NewService(q)
	o, _ := orgSvc.CreateOrg(ctx, u.ID, "Org")
	p, _ := orgSvc.CreateProject(ctx, o.ID, "Proj", "")
	e, _ := orgSvc.CreateEnvironment(ctx, p.ID, "production")
	a, _ := q.CreateApplication(ctx, db.CreateApplicationParams{
		EnvironmentID: e.ID, Name: "web", Image: "nginx", Tag: "alpine", Domain: "web.x", Port: 80,
		SourceType: "image", GitUrl: "", GitBranch: "", DockerfilePath: "Dockerfile",
	})
	dep, _ := q.CreateDeployment(ctx, db.CreateDeploymentParams{ApplicationID: a.ID, Trigger: "manual"})
	_ = q.FinishDeployment(ctx, db.FinishDeploymentParams{ID: dep.ID, Status: "done", ImageTag: "nginx:alpine", Log: "hello build log"})

	authSvc := auth.NewService(q)
	tok, _ := authSvc.Authenticate(ctx, "o@k", "pw")
	cfg := config.Config{BaseDomain: "127-0-0-1.sslip.io", Network: "krill-net", AllowPrivateEgress: true}
	h := server.New(cfg, authSvc, orgSvc, q, nil, nil, deploy.NewLogHub(), dbservice.New(nil, dbservice.NewDBStore(q), deploy.NewLogHub(), "krill-net")).Router()

	base := "/orgs/" + i64(o.ID) + "/projects/" + i64(p.ID) + "/environments/" + i64(e.ID) + "/apps/" + i64(a.ID)

	// deployment list
	req := httptest.NewRequest(http.MethodGet, base+"?tab=deployments", nil)
	req.AddCookie(&http.Cookie{Name: auth.CookieName, Value: tok})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("deployments tab want 200, got %d", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "nginx:alpine") {
		t.Errorf("deployments table missing image tag; body:\n%s", body)
	}
}
