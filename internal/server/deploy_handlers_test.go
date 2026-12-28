package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/builder"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"
)

// Leave the worker parked until the test has inspected admission.
func lifecycleServer(t *testing.T, eng docker.Engine, b builder.Builder, enableAPI bool) runtimeFixture {
	t.Helper()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgs := org.NewService(q)
	hub := deploy.NewLogHub()
	dep := deploy.New(eng, b, deploy.NewDBStore(q, pool), hub, "test")
	t.Cleanup(dep.Stop)
	s := server.New(config.Config{AgentAPIEnabled: enableAPI}, auth.NewService(q), orgs, q, dep, eng, hub, nil)
	if enableAPI {
		s.SetAPI(api.NewAuthenticator(q, orgs), api.NewService(q, eng, dep))
	}
	ts := httptest.NewServer(s.Router())
	t.Cleanup(ts.Close)
	base, cookie, id := domainFixture(t, ts.Config.Handler, q, orgs, "lifecycle.example.test")
	chain, err := q.GetApplicationChain(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	uid := mkUser(t, q, "admin@example.test")
	if _, err := q.CreateMember(t.Context(), db.CreateMemberParams{OrganizationID: chain.OrgID, UserID: uid, Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	return runtimeFixture{Server: ts, pool: pool, q: q, dep: dep, id: id, orgID: chain.OrgID, uid: uid,
		ui: base, cookie: cookie, write: issueAPIToken(t, q, uid, chain.OrgID, api.LevelWrite)}
}

func TestDeployAppEnqueues(t *testing.T) {
	for _, via := range []string{"panel", "rest", "mcp"} {
		t.Run(via, func(t *testing.T) {
			f := lifecycleServer(t, noopEngine{}, noopBuilder{}, via != "panel")
			e := &linkEnv{h: f.Config.Handler}
			ref := i64(f.id)
			image, trigger := "nginx", "api"
			var accepted api.DeployAccepted
			switch via {
			case "panel":
				image, trigger = "example.test/web", "manual"
				if w := linkREST(e, f.write, "POST", "/apps/"+ref+"/deploy", `{}`); w.Code != 404 {
					t.Fatal("REST mounted with API off")
				}
				admin := loginAs(t, f.q, "admin@example.test")
				w := postForm(t, e.h, f.ui+"/deploy", admin, url.Values{"image": {" " + image + " "}, "tag": {" v2 "}})
				if w.Code != 303 || w.Header().Get("Location") != f.ui+"?tab=deployments" || !flashHas(w, "flash.ok.deploy_queued") {
					t.Fatalf("deploy: HTTP %d %q", w.Code, flashText(w))
				}
			case "rest":
				w := linkREST(e, f.write, "POST", "/apps/"+ref+"/deploy", `{"tag":"v2"}`)
				if w.Code != 200 {
					t.Fatal(w.Code)
				}
				decodeInto(t, w, &accepted)
			case "mcp":
				text, failed := linkMCP(t, e, f.write)("krill_deploy", `{"app":"`+ref+`","tag":"v2"}`)
				if failed || json.Unmarshal([]byte(text), &accepted) != nil {
					t.Fatal("missing MCP deploy receipt")
				}
			}
			d := latestDeployment(t, f.q, f.id)
			if d.Trigger != trigger || d.Status != "running" || via != "panel" && (accepted.DeploymentID != d.ID || accepted.Status != "running") {
				t.Fatalf("admission: %s %s %d, receipt %+v", d.Trigger, d.Status, d.ID, accepted)
			}
			if a, err := f.q.GetApplication(t.Context(), f.id); err != nil || a.Image != image || a.Tag != "v2" {
				t.Fatal("accepted reference not saved", err)
			}
			if err := f.q.UpdateApplicationImage(t.Context(), db.UpdateApplicationImageParams{ID: f.id, Image: image, Tag: "later"}); err != nil {
				t.Fatal(err)
			}
			f.dep.Start(t.Context())
			if got := waitDeployment(t, f.q, d.ID, "done").ImageTag; got != image+":v2" {
				t.Fatalf("deployed %q instead of the accepted reference", got)
			}
		})
	}
}

type lifecycleBuilder struct{ requests chan builder.BuildRequest }

func (b lifecycleBuilder) Build(_ context.Context, req builder.BuildRequest, _ io.Writer) (builder.BuildResult, error) {
	b.requests <- req
	return builder.BuildResult{}, nil
}

func TestGitDeployAndRebuild(t *testing.T) {
	b := lifecycleBuilder{requests: make(chan builder.BuildRequest, 4)}
	f := lifecycleServer(t, noopEngine{}, b, true)
	ctx := t.Context()
	e := &linkEnv{h: f.Config.Handler}
	if _, err := f.pool.Exec(ctx, `UPDATE applications SET source_type='dockerfile', git_branch='stable' WHERE id=$1`, f.id); err != nil {
		t.Fatal(err)
	}
	if w := postForm(t, e.h, f.ui+"/deploy", f.cookie, url.Values{"git_url": {"https://example.test/initial.git"}}); !flashHas(w, "flash.ok.deploy_queued") {
		t.Fatalf("initial Git deploy: %q", flashText(w))
	}
	form := url.Values{"git_url": {" https://example.test/app.git "}, "dockerfile_path": {" build/Dockerfile "}, "image": {"wrong"}, "tag": {"wrong"}}
	w := postForm(t, e.h, f.ui+"/deploy", f.cookie, form)
	if !hasErrFlash(w) || !flashHas(w, "flash.err.deploy_in_flight") {
		t.Fatal("expected busy deploy")
	}
	a, err := f.q.GetApplication(ctx, f.id)
	if err != nil || a.GitUrl != "https://example.test/app.git" || a.GitBranch != "stable" || a.DockerfilePath != "build/Dockerfile" || a.Tag != "alpine" {
		t.Fatal("Git editor did not save before admission", err)
	}
	ref := i64(f.id)
	call := linkMCP(t, e, f.write)
	if text, failed := call("krill_deploy", `{"app":"`+ref+`","tag":"v2"}`); !failed || !strings.HasPrefix(text, "invalid:") {
		t.Fatal("tag on a Git app was not rejected before admission")
	}
	f.dep.Start(ctx)
	for _, via := range []string{"deploy", "panel", "rest", "mcp"} {
		trigger := "api"
		switch via {
		case "deploy":
			trigger = "manual"
		case "panel":
			trigger = "manual"
			if w := postForm(t, e.h, f.ui+"/rebuild", f.cookie, nil); !flashHas(w, "flash.ok.rebuild_queued") {
				t.Fatal(flashText(w))
			}
		case "rest":
			if w := linkREST(e, f.write, "POST", "/apps/"+ref+"/rebuild", `{}`); w.Code != 200 {
				t.Fatal(w.Code)
			}
		case "mcp":
			if _, failed := call("krill_rebuild", `{"app":"`+ref+`"}`); failed {
				t.Fatal("MCP rebuild failed")
			}
		}
		d := waitDeployment(t, f.q, latestDeployment(t, f.q, f.id).ID, "done")
		select {
		case req := <-b.requests:
			if d.Trigger != trigger || req.DeployID != d.ID || req.NoCache != (via != "deploy") || req.GitURL != a.GitUrl || req.GitBranch != a.GitBranch || req.DockerfilePath != a.DockerfilePath {
				t.Fatalf("%s: wrong source, trigger or cache policy", via)
			}
		default:
			t.Fatalf("%s did not build", via)
		}
	}
}

// The panel hides Rebuild for images, but a direct POST still re-pulls.
func TestRebuildAppEnqueues(t *testing.T) {
	h, q, orgSvc, _ := newDeployServer(t)
	base, cookie, appID := domainFixture(t, h, q, orgSvc, "deploy2.example.com")

	rec := postForm(t, h, base+"/rebuild", cookie, url.Values{})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("rebuild want 303, got %d: %s", rec.Code, rec.Body.String())
	}
	deps, err := q.ListDeploymentsByApplication(context.Background(), appID)
	if err != nil {
		t.Fatalf("list deployments: %v", err)
	}
	if len(deps) != 1 || deps[0].Trigger != "manual" || !flashHas(rec, "flash.ok.rebuild_queued") {
		t.Fatal("expected one manual rebuild")
	}
	if got := waitDeployment(t, q, deps[0].ID, "done").ImageTag; got != "nginx:alpine" {
		t.Fatalf("rebuilt image %q, want the configured reference", got)
	}
}

func TestLifecycleRefusals(t *testing.T) {
	f := lifecycleServer(t, stoppedEngine{}, noopBuilder{}, true)
	ctx := t.Context()
	e := &linkEnv{h: f.Config.Handler}
	call := linkMCP(t, e, f.write)
	ref := i64(f.id)
	app, err := f.q.GetApplication(ctx, f.id)
	if err != nil {
		t.Fatal(err)
	}
	var logs writeLog
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	refuse := func(flash, code string, status int, retry string, count int) {
		t.Helper()
		for _, verb := range []string{"deploy", "reload"} {
			body, args := `{}`, `{"app":"`+ref+`"}`
			if verb == "deploy" {
				body, args = `{"tag":"wrong"}`, `{"app":"`+ref+`","tag":"wrong"}`
			}
			logs.Lock()
			logs.buf.Reset()
			logs.Unlock()
			w := postForm(t, e.h, f.ui+"/"+verb, f.cookie, url.Values{"image": {"another"}, "tag": {"wrong"}})
			logs.Lock()
			audit := logs.buf.String()
			logs.Unlock()
			if !strings.Contains(audit, "reason="+flash) {
				t.Errorf("%s: missing audit reason %s", verb, flash)
			}
			if w.Code != 303 || !hasErrFlash(w) || !flashHas(w, flash) {
				t.Fatalf("%s: wrong panel refusal %q", verb, flashText(w))
			}
			w = linkREST(e, f.write, "POST", "/apps/"+ref+"/"+verb, body)
			assertAPIErrorCode(t, w, code)
			if w.Code != status || w.Header().Get("Retry-After") != retry {
				t.Fatalf("%s: HTTP %d, retry %q", verb, w.Code, w.Header().Get("Retry-After"))
			}
			if text, failed := call("krill_"+verb, args); !failed || !strings.HasPrefix(text, code+":") {
				t.Fatalf("%s: MCP refusal %q", verb, text)
			}
		}
		if a, err := f.q.GetApplication(ctx, f.id); err != nil || a.Image != app.Image || a.Tag != app.Tag {
			t.Fatal("refusal changed the source", err)
		}
		if rows, err := f.q.ListDeploymentsByApplication(ctx, f.id); err != nil || len(rows) != count {
			t.Fatalf("found %d attempts after refusal, want %d: %v", len(rows), count, err)
		}
	}
	if _, err := f.dep.EnqueueErr(f.id, "manual"); err != nil {
		t.Fatal(err)
	}
	refuse("flash.err.deploy_in_flight", "conflict", 409, "", 1)
	if w := postForm(t, e.h, f.ui+"/stop", f.cookie, nil); !flashHas(w, "flash.ok.stop_cancelled_deploy") {
		t.Fatal("queued job not cancelled")
	}
	for i := range 128 {
		name := "other" + i64(int64(i))
		other, err := f.q.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: app.EnvironmentID, Name: name, Image: "nginx", Tag: "alpine", Domain: name + ".example.test", Port: 80, SourceType: "image"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.dep.EnqueueErr(other.ID, "manual"); errors.Is(err, deploy.ErrQueueFull) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			f.dep.SetMaxBuildsPerOrg(1)
			refuse("flash.err.deploy_org_limit", "unavailable", 503, "30", 1)
			f.dep.SetMaxBuildsPerOrg(0)
		}
	}
	refuse("flash.err.deploy_queue_full", "unavailable", 503, "30", 1)
	f.dep.Stop()
	refuse("flash.err.deploy_shutting_down", "unavailable", 503, "30", 1)
}

type reloadEngine struct {
	noopEngine
	state    docker.ServiceState
	readErr  error
	restarts atomic.Int32
}

func (e *reloadEngine) ServiceState(context.Context, string) (docker.ServiceState, error) {
	return e.state, e.readErr
}

func (e *reloadEngine) ServiceRestart(context.Context, string) error {
	e.restarts.Add(1)
	return nil
}

func TestLifecycleReload(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   docker.ServiceState
		readErr error
		action  string
	}{
		{"starting", docker.ServiceState{Found: true, Desired: 2}, nil, "restart"},
		{"global without eligible nodes", docker.ServiceState{Found: true, Global: true}, nil, "deploy"},
		{"missing", docker.ServiceState{}, nil, "deploy"},
		{"unreadable", docker.ServiceState{}, errors.New("private diagnostic"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &reloadEngine{state: tc.state, readErr: tc.readErr}
			f := lifecycleServer(t, eng, noopBuilder{}, true)
			ctx := t.Context()
			client := &http.Client{Transport: releaseTokenTransport(f.write)}
			session, err := mcp.NewClient(&mcp.Implementation{Name: "reload", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint: f.URL + "/mcp", DisableStandaloneSSE: true, HTTPClient: client,
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			ref := i64(f.id)
			args := map[string]string{"app": ref}
			attempts := 0
			for _, via := range []string{"panel", "rest", "mcp"} {
				var receipt api.ReloadResult
				switch via {
				case "panel":
					w := postForm(t, f.Config.Handler, f.ui+"/reload", f.cookie, nil)
					key, dest := "flash.ok.reload_requested", f.ui
					if tc.action == "deploy" {
						key, dest = "flash.ok.deploy_queued", f.ui+"?tab=deployments"
					}
					if tc.readErr != nil {
						key, dest = "flash.err.reload_app", "/"
					}
					if w.Code != 303 || w.Header().Get("Location") != dest || !flashHas(w, key) || hasErrFlash(w) != (tc.readErr != nil) {
						t.Fatalf("panel reload: %d %q %q", w.Code, w.Header().Get("Location"), flashText(w))
					}
				case "rest":
					res, err := client.Post(f.URL+"/api/v1/apps/"+ref+"/reload", "application/json", strings.NewReader(`{}`))
					if err != nil {
						t.Fatal(err)
					}
					body, err := io.ReadAll(res.Body)
					res.Body.Close()
					if err != nil || strings.Contains(string(body), "private diagnostic") {
						t.Fatal("unreadable or unsafe REST response", err)
					}
					if tc.readErr != nil {
						if res.StatusCode != 500 {
							t.Fatalf("state read failure: HTTP %d", res.StatusCode)
						}
					} else if res.StatusCode != 200 || json.Unmarshal(body, &receipt) != nil {
						t.Fatalf("unexpected REST receipt: HTTP %d", res.StatusCode)
					}
				case "mcp":
					out, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "krill_reload", Arguments: args})
					if err != nil || len(out.Content) != 1 || out.IsError != (tc.readErr != nil) {
						t.Fatal("unexpected MCP result", err)
					}
					text := out.Content[0].(*mcp.TextContent).Text
					if out.IsError && !strings.HasPrefix(text, "internal error") || !out.IsError && json.Unmarshal([]byte(text), &receipt) != nil {
						t.Fatal("unexpected MCP reload receipt")
					}
				}
				want := api.ReloadResult{Action: "restart", Status: "ok"}
				if tc.action == "deploy" {
					attempts++
					d := latestDeployment(t, f.q, f.id)
					trigger := "api"
					if via == "panel" {
						trigger = "manual"
					}
					if d.Trigger != trigger || d.Status != "running" {
						t.Fatalf("%s: %s %s", via, d.Trigger, d.Status)
					}
					want = api.ReloadResult{Action: "deploy", Status: "running", DeploymentID: d.ID}
					out, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "krill_stop", Arguments: args})
					if err != nil || out.IsError {
						t.Fatal("MCP stop", err)
					}
					if stopped := latestDeployment(t, f.q, f.id); stopped.ID != d.ID || stopped.Status != "error" || !strings.Contains(stopped.ErrorMessage, "admin@example.test (API token ") {
						t.Fatal("missing stop attribution")
					}
				}
				if via != "panel" && tc.readErr == nil && receipt != want {
					t.Fatalf("%s receipt: %+v, want %+v", via, receipt, want)
				}
			}
			if rows, err := f.q.ListDeploymentsByApplication(ctx, f.id); err != nil || len(rows) != attempts {
				t.Fatalf("expected %d deploys, got %d: %v", attempts, len(rows), err)
			}
			if n := eng.restarts.Load(); tc.action == "restart" && n != 3 || tc.action != "restart" && n != 0 {
				t.Fatalf("unexpected restarts: %d", n)
			}
		})
	}
}

// TestReloadOfAStoppedAppDeploysIt: a restart would bring a stopped app back
// on the spec it was stopped with (after the organization network migration,
// the shared network), so Reload queues a deploy instead.
func TestReloadOfAStoppedAppDeploysIt(t *testing.T) {
	h, q, orgSvc := newStoppedAppServer(t)
	base, cookie, appID := domainFixture(t, h, q, orgSvc, "deploy4.example.com")

	rec := postForm(t, h, base+"/reload", cookie, url.Values{})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("reload want 303, got %d: %s", rec.Code, rec.Body.String())
	}
	deps, err := q.ListDeploymentsByApplication(context.Background(), appID)
	if err != nil {
		t.Fatalf("list deployments: %v", err)
	}
	if len(deps) != 1 || deps[0].Trigger != "manual" {
		t.Fatalf("want one manual deployment, got %+v", deps)
	}
}
