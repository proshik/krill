package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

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

func TestRuntimeSettings(t *testing.T) {
	f := runtimeServer(t)
	ctx := t.Context()
	ui := func(verb string, fields url.Values) {
		t.Helper()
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
