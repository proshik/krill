package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"
)

type runtimeFixture struct {
	*httptest.Server
	pool                *pgxpool.Pool
	q                   *db.Queries
	dep                 *deploy.Deployer
	svc                 *api.Service
	id, orgID, uid      int64
	operator, write, ui string
	cookie              *http.Cookie
}

type runtimeEngine struct{ appDeployAPIEngine }

func (*runtimeEngine) Nodes(context.Context) ([]docker.SwarmNode, error) {
	return []docker.SwarmNode{readyNode("A")}, nil
}

func runtimeServer(t *testing.T) runtimeFixture {
	t.Helper()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgs := org.NewService(q)
	eng := &runtimeEngine{}
	hub := deploy.NewLogHub()
	dep := deploy.New(eng, noopBuilder{}, deploy.NewDBStore(q, pool), hub, "test-net")
	dep.Start(context.Background())
	t.Cleanup(dep.Stop)
	srv := server.New(config.Config{AgentAPIEnabled: true}, auth.NewService(q), orgs, q, dep, eng, hub, nil)
	svc := api.NewService(q, eng, dep)
	srv.SetAPI(api.NewAuthenticator(q, orgs), svc)
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(ts.Close)
	ui, cookie, id := domainFixture(t, ts.Config.Handler, q, orgs, "settings.example.test")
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
	return runtimeFixture{
		Server: ts, pool: pool, q: q, dep: dep, svc: svc, id: id, orgID: chain.OrgID, uid: u.ID, ui: ui, cookie: cookie,
		operator: issueAPIToken(t, q, u.ID, chain.OrgID, api.LevelOperator),
		write:    issueAPIToken(t, q, u.ID, chain.OrgID, api.LevelWrite),
	}
}

func (f runtimeFixture) request(t *testing.T, token, verb, body string, want int) []byte {
	t.Helper()
	method := "PUT"
	if verb == "config" {
		method = "GET"
	}
	req, err := http.NewRequestWithContext(t.Context(), method, f.URL+"/api/v1/apps/Proj/production/web/"+verb, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := f.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil || strings.Contains(string(raw), "canary") {
		t.Fatal("unreadable response or secret returned")
	}
	if res.StatusCode != want {
		t.Fatalf("%s: got %d want %d: %s", verb, res.StatusCode, want, raw)
	}
	return raw
}

func (f runtimeFixture) revision(t *testing.T) string {
	t.Helper()
	var out struct {
		Revision string `json:"revision"`
	}
	if err := json.Unmarshal(f.request(t, f.write, "config", "", 200), &out); err != nil || out.Revision == "" {
		t.Fatal("missing runtime revision", err)
	}
	return out.Revision
}
func draft(rev, fields string) string { return fmt.Sprintf(`{"expected_revision":%q,%s}`, rev, fields) }

func TestPanelDraftDatabaseErrorsArePrivate(t *testing.T) {
	f := runtimeServer(t)
	if _, err := f.pool.Exec(t.Context(), `CREATE FUNCTION refuse_draft() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'rejected % %', NEW.env_text, NEW.command; END $$;
 CREATE TRIGGER reject_draft BEFORE UPDATE OF command,env_text ON applications FOR EACH ROW EXECUTE FUNCTION refuse_draft()`); err != nil {
		t.Fatal(err)
	}
	var logs writeLog
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	for _, tab := range []string{"advanced", "env"} {
		rev := formRevision(t, f.Config.Handler, f.ui, f.cookie, tab)
		form := url.Values{"expected_revision": {rev}, "command": {"canary-command"}, "replicas": {"1"}, "restart_condition": {"any"}, "env": {"MODE=canary-value"}}
		rec := postForm(t, f.Config.Handler, f.ui+"/"+tab, f.cookie, form)
		if !hasErrFlash(rec) || strings.Contains(flashText(rec)+rec.Header().Get("Location")+rec.Body.String(), "canary") || rev != f.revision(t) {
			t.Fatal("database refusal leaked input or changed state", tab)
		}
	}
	logs.Lock()
	defer logs.Unlock()
	if strings.Contains(logs.buf.String(), "canary") {
		t.Fatal("database error disclosed a draft value")
	}
}

func TestPanelDraftReadAfterRevocation(t *testing.T) {
	for _, tab := range []string{"variables", "settings"} {
		t.Run(tab, func(t *testing.T) {
			f := runtimeServer(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			tx, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background())
			// Hold the app lookup after the middleware has already admitted the owner.
			if _, err := tx.Exec(ctx, `LOCK TABLE applications IN ACCESS EXCLUSIVE MODE`); err != nil {
				t.Fatal(err)
			}
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- getWithCookie(t, f.Config.Handler, f.ui+"?tab="+tab, f.cookie) }()
			waitResourceLock(t, ctx, tx)
			if tab == "variables" {
				_, err = tx.Exec(ctx, `UPDATE members SET role='member' WHERE user_id=$1 AND organization_id=$2`, f.uid, f.orgID)
			} else {
				err = f.q.WithTx(tx).DeleteSession(ctx, f.cookie.Value)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `UPDATE applications SET env_text='MODE=canary', command='canary' WHERE id=$1`, f.id); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			page := <-done
			if strings.Contains(page.Body.String(), "canary") || revisionInput.Match(page.Body.Bytes()) || page.Code != http.StatusForbidden {
				t.Fatal("editor read after revocation", page.Code, "disclosed value:", strings.Contains(page.Body.String(), "canary"))
			}
		})
	}
}

func TestPanelDraftSnapshot(t *testing.T) {
	f := runtimeServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	old := f.revision(t)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	// Block the version read until a new env value commits, after the app lookup.
	if _, err := tx.Exec(ctx, `LOCK TABLE app_volumes IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- getWithCookie(t, f.Config.Handler, f.ui+"?tab=variables", f.cookie) }()
	waitResourceLock(t, ctx, tx)
	if err := f.q.WithTx(tx).UpdateApplicationEnv(ctx, db.UpdateApplicationEnvParams{ID: f.id, EnvText: "MODE=new"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	page := <-done
	if readDraftRevision(t, page) != old || strings.Contains(page.Body.String(), "MODE=new") || f.revision(t) == old {
		t.Fatal("editor and revision did not use the same snapshot")
	}
}

func TestPanelDraftConflict(t *testing.T) {
	f := runtimeServer(t)
	h := f.Config.Handler
	for _, tc := range []struct{ verb, section, patch string }{
		{"advanced", "resources", `"replicas":4`},
		{"advanced", "healthcheck", `"command":"canary-health"`},
		{"env", "env-batch", `"edits":[{"key":"NEW","value":"canary-value"}]`},
		{"env", "env", `{"key":"MODE","value":"canary-mode"}`},
	} {
		t.Run(tc.section, func(t *testing.T) {
			old := formRevision(t, h, f.ui, f.cookie, tc.verb)
			if old != f.revision(t) {
				t.Fatal("different panel and config revision")
			}
			if tc.section == "env" {
				if rec := linkREST(&linkEnv{h: h}, f.write, "POST", "/apps/"+i64(f.id)+"/env", tc.patch); rec.Code != 200 {
					t.Fatal(rec.Code)
				}
			} else {
				f.request(t, f.operator, tc.section, draft(old, tc.patch), 200)
			}
			latest := f.revision(t)
			form := url.Values{"expected_revision": {old}, "replicas": {"1"}, "restart_condition": {"any"}, "env": {"OLD=canary-old"}, "env_public_keys": {"OLD"}}
			rec := postForm(t, h, f.ui+"/"+tc.verb, f.cookie, form)
			if latest == old || f.revision(t) != latest {
				t.Error("old panel submission overwrote newer API draft")
			}
			if rec.Code != 303 || !hasErrFlash(rec) || !strings.Contains(flashText(rec), "Reload") || strings.Contains(flashText(rec), "canary") {
				t.Error("missing safe reload feedback")
			}
		})
	}
}

func TestPanelDraftConcurrentMCP(t *testing.T) {
	f := runtimeServer(t)
	ctx := t.Context()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "editor-test", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: f.URL + "/mcp", DisableStandaloneSSE: true, HTTPClient: &http.Client{Transport: releaseTokenTransport(f.operator)}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	for _, tc := range []struct {
		section, tool, fields string
		form                  url.Values
	}{
		{"advanced", "krill_set_resources", `"replicas":4`, url.Values{"replicas": {"3"}, "restart_condition": {"any"}, "command": {"panel-canary"}}},
		{"env", "krill_batch_env", `"edits":[{"key":"API","value":"canary"}]`, url.Values{"env": {"PANEL=canary"}, "env_public_keys": {"PANEL"}}},
	} {
		t.Run(tc.section, func(t *testing.T) {
			old := formRevision(t, f.Config.Handler, f.ui, f.cookie, tc.section)
			tc.form.Set("expected_revision", old)
			args := json.RawMessage(draft(old, `"app":"`+i64(f.id)+`",`+tc.fields))
			call := func() bool {
				t.Helper()
				res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tc.tool, Arguments: args})
				if err != nil || len(res.Content) != 1 {
					t.Fatal("MCP call failed", err)
				}
				text := res.Content[0].(*mcp.TextContent).Text
				if strings.Contains(text, "canary") || res.IsError && !strings.HasPrefix(text, "conflict:") {
					t.Fatal("unsafe or unexpected MCP result")
				}
				return !res.IsError
			}
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- postForm(t, f.Config.Handler, f.ui+"/"+tc.section, f.cookie, tc.form) }()
			apiWon := call()
			rec := <-done
			if rec.Code != 303 || apiWon != hasErrFlash(rec) {
				t.Fatal("expected exactly one winning draft")
			}
			a, err := f.q.GetApplication(ctx, f.id)
			if err != nil {
				t.Fatal(err)
			}
			if tc.section == "env" {
				if apiWon && (a.EnvText != "API=canary" || len(a.EnvPublicKeys) != 0) || !apiWon && (a.EnvText != "PANEL=canary" || !slices.Equal(a.EnvPublicKeys, []string{"PANEL"})) {
					t.Fatal("mixed classification or lost env draft")
				}
			} else if apiWon && (a.Replicas != 4 || a.Command != nil) || !apiWon && (a.Replicas != 3 || a.Command == nil || *a.Command != "panel-canary") {
				t.Fatal("mixed advanced draft")
			}
			// Verify both orders regardless of who won the race.
			fresh := formRevision(t, f.Config.Handler, f.ui, f.cookie, tc.section)
			tc.form.Set("expected_revision", fresh)
			args = json.RawMessage(draft(fresh, `"app":"`+i64(f.id)+`",`+tc.fields))
			submit := func() bool {
				t.Helper()
				r := postForm(t, f.Config.Handler, f.ui+"/"+tc.section, f.cookie, tc.form)
				if r.Code != 303 {
					t.Fatal(r.Code)
				}
				return !hasErrFlash(r)
			}
			if apiWon {
				if !submit() || call() {
					t.Fatal("MCP did not conflict after panel save")
				}
			} else if !call() || submit() {
				t.Fatal("panel did not conflict after MCP save")
			}

		})
	}
	if rows, err := f.q.ListDeploymentSummariesByApplication(ctx, f.id); err != nil || len(rows) != 0 {
		t.Fatal("draft triggered a deployment", err)
	}
}

func TestPanelDraftRechecksAfterWait(t *testing.T) {
	for _, reason := range []string{"classification", "role", "session", "child"} {
		t.Run(reason, func(t *testing.T) {
			f := runtimeServer(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := f.q.UpdateApplicationEnv(ctx, db.UpdateApplicationEnvParams{ID: f.id, EnvText: "MODE=one"}); err != nil {
				t.Fatal(err)
			}
			rev := formRevision(t, f.Config.Handler, f.ui, f.cookie, "variables")
			tx, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background())
			if _, err := f.q.WithTx(tx).LockApplicationRow(ctx, f.id); err != nil {
				t.Fatal(err)
			}
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				done <- postForm(t, f.Config.Handler, f.ui+"/env", f.cookie, url.Values{"expected_revision": {rev}, "env": {"MODE=stale"}})
			}()
			waitResourceLock(t, ctx, tx)
			switch reason {
			case "classification":
				_, err = tx.Exec(ctx, `UPDATE applications SET env_public_keys=ARRAY['MODE'] WHERE id=$1`, f.id)
			case "role":
				_, err = tx.Exec(ctx, `UPDATE members SET role='member' WHERE user_id=$1 AND organization_id=$2`, f.uid, f.orgID)
			case "session":
				err = f.q.WithTx(tx).DeleteSession(ctx, f.cookie.Value)
			case "child":
				_, err = f.q.WithTx(tx).CreateVolume(ctx, db.CreateVolumeParams{ApplicationID: f.id, Name: "cache", MountPath: "/cache"})
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			rec := <-done
			revoked := reason == "role" || reason == "session"
			if revoked && rec.Code != 403 || !revoked && !hasErrFlash(rec) {
				t.Fatal("failed to recheck after waiting", rec.Code)
			}
			a, err := f.q.GetApplication(ctx, f.id)
			if err != nil || a.EnvText != "MODE=one" || reason == "classification" && !slices.Equal(a.EnvPublicKeys, []string{"MODE"}) {
				t.Fatal("stale form replaced the locked draft", err)
			}
		})
	}
}

func TestPanelDraftSingleEnvDemotion(t *testing.T) {
	f := runtimeServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := f.q.WithTx(tx).LockApplicationRow(ctx, f.id); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		done <- linkREST(&linkEnv{h: f.Config.Handler}, f.write, "POST", "/apps/"+i64(f.id)+"/env", `{"key":"MODE","value":"canary"}`).Code
	}()
	waitResourceLock(t, ctx, tx)
	if _, err := tx.Exec(ctx, `UPDATE members SET role='member' WHERE user_id=$1 AND organization_id=$2`, f.uid, f.orgID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	code := <-done
	a, err := f.q.GetApplication(ctx, f.id)
	if code != 403 || err != nil || a.EnvText != "" {
		t.Fatal("single edit after demotion", code, err)
	}
}

func TestRuntimeSettings(t *testing.T) {
	f := runtimeServer(t)
	ctx := t.Context()
	ui := func(verb string, fields url.Values) {
		t.Helper()
		if verb == "advanced" || verb == "env" {
			fields.Set("expected_revision", formRevision(t, f.Config.Handler, f.ui, f.cookie, verb))
		}
		rec := postForm(t, f.Config.Handler, f.ui+"/"+verb, f.cookie, fields)
		if rec.Code != 303 || hasErrFlash(rec) {
			t.Fatalf("UI %s: %d %s", verb, rec.Code, flashCookieValue(rec))
		}
	}
	beforeEnv := f.revision(t)
	ui("env", url.Values{"env": {"# comment\nMODE=old\nDROP=old"}, "env_public_keys": {"MODE\nDROP"}})
	f.request(t, f.write, "env-batch", draft(beforeEnv, `"edits":[{"key":"MODE","remove":true}]`), 409)
	first := f.dep.Enqueue(f.id, "manual")
	waitDeployment(t, f.q, first, "done")
	rev := f.revision(t)
	ui("advanced", url.Values{"command": {"run"}, "predeploy_command": {"before"}, "memory_limit": {"256m"}, "cpu_limit": {"0.5"}, "replicas": {"2"}, "restart_condition": {"on-failure"}, "restart_max_attempts": {"4"}, "healthcheck_cmd": {"canary-check"}, "healthcheck_timeout": {"5s"}})
	const hc = `"interval":"20s","retries":3`
	f.request(t, f.operator, "healthcheck", draft(rev, hc), 409)
	rev = f.revision(t)
	for _, token := range []string{f.write, issueAPIToken(t, f.q, f.uid, f.orgID, api.LevelProvision)} {
		f.request(t, token, "healthcheck", draft(rev, hc), 403)
	}
	f.request(t, f.operator, "healthcheck", draft(rev, hc), 200)
	app, err := f.q.GetApplication(ctx, f.id)
	if err != nil || app.Command == nil || *app.Command != "run" || app.PredeployCommand != "before" ||
		app.MemoryLimit == nil || *app.MemoryLimit != "256m" || app.CpuLimit == nil || *app.CpuLimit != "0.5" ||
		app.Replicas != 2 || app.RestartCondition != "on-failure" || app.RestartMaxAttempts != 4 ||
		app.HealthcheckCmd == nil || *app.HealthcheckCmd != "canary-check" || app.HealthcheckTimeout == nil || *app.HealthcheckTimeout != "5s" ||
		app.HealthcheckInterval == nil || *app.HealthcheckInterval != "20s" || app.HealthcheckRetries == nil || *app.HealthcheckRetries != 3 {
		t.Fatal("advanced fields lost", err)
	}
	rev = f.revision(t)
	for _, bad := range []string{
		`{"key":"bad key","value":"x"}`, `{"key":"MODE","remove":true}`,
		`{"key":"X","value":"a\nb"}`, `{"key":"X","value":null}`, `{"key":"X","value":" canary "}`,
		`{"key":"X","value":"canary\ud800"}`, `{"key":"X","value":"\udc00"}`,
		`{"key":"X","value":"canary","value":"v"}`, `{"key":"X","remove":true,"value":"canary"}`,
	} {
		f.request(t, f.write, "env-batch", draft(rev, `"edits":[{"key":"MODE","value":"canary"},`+bad+`]`), 400)
	}
	if f.revision(t) != rev {
		t.Fatal("partial env update")
	}
	f.request(t, f.write, "env-batch", draft(rev, `"edits":[{"key":"MODE","value":"new"},{"key":"DROP","remove":true},{"key":"NEW","value":"canary"}]`), 200)
	app, err = f.q.GetApplication(ctx, f.id)
	if err != nil || app.EnvText != "# comment\nMODE=new\nNEW=canary" || !slices.Equal(app.EnvPublicKeys, []string{"MODE"}) {
		t.Fatal("batch damaged text or classification", err)
	}
	rev = f.revision(t)
	ui("volumes", url.Values{"name": {"cache"}, "mount_path": {"/cache"}})
	const port = `"action":"add","host_port":18080,"container_port":80,"protocol":"tcp"`
	f.request(t, f.operator, "ports", draft(rev, port), 409)
	f.request(t, f.operator, "ports", draft(f.revision(t), port), 200)
	f.request(t, f.operator, "volumes", draft(f.revision(t), `"action":"owner","name":"cache","owner":"123"`), 200)
	var cfg api.AppConfig
	raw := f.request(t, f.write, "config", "", 200)
	if json.Unmarshal(raw, &cfg) != nil || !cfg.Pending.Known || !slices.Equal(cfg.Pending.Sections, []string{"env", "runtime", "predeploy", "volumes", "ports"}) || !strings.Contains(string(raw), `"owner":"123:123"`) {
		t.Fatalf("saved config or pending mismatch: %s", raw)
	}
	if rows, err := f.q.ListDeploymentSummariesByApplication(ctx, f.id); err != nil || len(rows) != 1 || rows[0].ID != first {
		t.Fatal("unexpected deployment", err)
	}
	page := getWithCookie(t, f.Config.Handler, f.ui+"?tab=settings", f.cookie)
	if page.Code != 200 || !pendingMarker.Match(page.Body.Bytes()) || !strings.Contains(page.Body.String(), `value="20s"`) || !strings.Contains(page.Body.String(), `value="123:123"`) || !strings.Contains(page.Body.String(), "18080") {
		t.Fatal("saved settings not reflected on the app sheet")
	}
	// Remove the fixture's predeploy command: the isolated engine cannot run it.
	if _, err := f.pool.Exec(ctx, `UPDATE applications SET predeploy_command='' WHERE id=$1`, f.id); err != nil {
		t.Fatal(err)
	}
	ui("apply-settings", url.Values{})
	rows, err := f.q.ListDeploymentSummariesByApplication(ctx, f.id)
	if err != nil || len(rows) != 2 {
		t.Fatal("manual apply was not admitted", err)
	}
	waitDeployment(t, f.q, rows[0].ID, "done")
	if err := json.Unmarshal(f.request(t, f.write, "config", "", 200), &cfg); err != nil || !cfg.Pending.Known || len(cfg.Pending.Sections) != 0 {
		t.Fatal("settings still pending after UI apply", err)
	}
	if page := getWithCookie(t, f.Config.Handler, f.ui, f.cookie); page.Code != 200 || pendingMarker.Match(page.Body.Bytes()) {
		t.Fatal("panel and app config pending disagree")
	}
}
