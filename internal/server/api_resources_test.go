package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/server"
)

func TestResourcesAdvancedWithoutAgentAPI(t *testing.T) {
	h, q, orgs := newServer(t)
	base, cookie, id := domainFixture(t, h, q, orgs, "advanced.example.test")
	for field, bad := range map[string]string{"restart_max_attempts": "2147483648", "memory_limit": "1e30g", "cpu_limit": "NaN", "replicas": "21"} {
		form := url.Values{"command": {"must-not-persist"}, "replicas": {"1"}, "restart_condition": {"any"}}
		form.Set(field, bad)
		form.Set("expected_revision", formRevision(t, h, base, cookie, "advanced"))
		if rec := postForm(t, h, base+"/advanced", cookie, form); !hasErrFlash(rec) {
			t.Errorf("form accepted invalid %s", field)
		}
	}
	a, err := q.GetApplication(t.Context(), id)
	if err != nil || a.Command != nil {
		t.Fatal("partial advanced save", err)
	}
}

func TestResourcesDraft(t *testing.T) {
	f := runtimeServer(t)
	f.svc.SetResourceDefaults("128m", "")
	old := f.revision(t)
	form := url.Values{
		"expected_revision": {formRevision(t, f.Config.Handler, f.ui, f.cookie, "settings")},
		"replicas":          {"2"}, "restart_condition": {"any"}, "memory_limit": {" 256m "}, "cpu_limit": {" 0.5 "},
		"command": {"run canary"}, "predeploy_command": {"before canary"}, "healthcheck_cmd": {"check canary"},
		"healthcheck_interval": {"10s"}, "healthcheck_timeout": {"2s"}, "healthcheck_retries": {"4"}, "healthcheck_start_period": {"1s"},
	}
	// Let a full panel submission win while the authenticated PUT waits for ownership.
	f.svc.SetDomainWriteLock(func(ctx context.Context) (func(), error) {
		if _, bearer := api.IdentityFrom(ctx); bearer {
			if rec := postForm(t, f.Config.Handler, f.ui+"/advanced", f.cookie, form); rec.Code != 303 || hasErrFlash(rec) {
				return nil, errors.New("advanced form failed")
			}
		}
		return func() {}, nil
	})
	read := issueAPIToken(t, f.q, f.uid, f.orgID, api.LevelRead)
	config := func() api.AppConfig {
		t.Helper()
		var cfg api.AppConfig
		if err := json.Unmarshal(f.request(t, read, "config", "", 200), &cfg); err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	const patch = `"memory_limit":" 512m ","cpu_limit":" 0.75 ","replicas":20,"restart_condition":"on-failure","restart_max_attempts":2147483647`
	f.request(t, f.operator, "resources", draft(old, patch), 409)
	f.svc.SetDomainWriteLock(nil)
	before := config()
	if r := before.Resources; r.MemoryLimit != "256m" || r.CPULimit != "0.5" || r.Replicas != 2 || r.RestartMaxAttempts != 0 {
		t.Fatal("stale save replaced panel values", r)
	}
	var result api.RuntimeSaved
	if err := json.Unmarshal(f.request(t, f.operator, "resources", draft(before.Revision, patch), 200), &result); err != nil {
		t.Fatal(err)
	}
	after := config()
	r := after.Resources
	if result.ID != f.id || result.Revision == before.Revision || result.Revision != after.Revision || r.MemoryLimit != "512m" || r.CPULimit != "0.75" || r.MemoryLimitSource != "explicit" || r.CPULimitSource != "explicit" || r.Replicas != 20 || r.RestartCondition != "on-failure" || r.RestartMaxAttempts != 2147483647 {
		t.Fatal("unexpected resource config", r)
	}
	f.request(t, f.operator, "resources", draft(after.Revision, patch), 200)
	f.request(t, f.operator, "resources", draft(config().Revision, `"memory_limit":""`), 200)
	reset := config()
	if r := reset.Resources; r.MemoryLimitSource != "default" || r.MemoryLimit != "128m" || r.CPULimit != "0.75" || r.Replicas != 20 {
		t.Fatal("wrong inherited memory", r)
	}
	f.request(t, f.operator, "resources", draft(reset.Revision, `"cpu_limit":""`), 200)
	if r := config().Resources; r.CPULimitSource != "none" || r.CPULimit != "" || r.MemoryLimitSource != "default" {
		t.Fatal("wrong inherited CPU", r)
	}
	a, err := f.q.GetApplication(t.Context(), f.id)
	if err != nil || a.MemoryLimit != nil || a.CpuLimit != nil ||
		a.Command == nil || *a.Command != "run canary" || a.PredeployCommand != "before canary" ||
		a.HealthcheckCmd == nil || *a.HealthcheckCmd != "check canary" ||
		a.HealthcheckInterval == nil || *a.HealthcheckInterval != "10s" ||
		a.HealthcheckTimeout == nil || *a.HealthcheckTimeout != "2s" ||
		a.HealthcheckRetries == nil || *a.HealthcheckRetries != 4 ||
		a.HealthcheckStartPeriod == nil || *a.HealthcheckStartPeriod != "1s" {
		t.Fatal("advanced settings lost", err)
	}
	if rows, err := f.q.ListDeploymentSummariesByApplication(t.Context(), f.id); err != nil || len(rows) != 0 {
		t.Fatal("save triggered deployment", err)
	}
}

func TestResourcesDockerMinimums(t *testing.T) {
	f := runtimeServer(t)
	rev := f.revision(t)
	for _, fields := range []string{`"memory_limit":"1m"`, `"memory_limit":"6291455"`, `"cpu_limit":"0.00999"`} {
		f.request(t, f.operator, "resources", draft(rev, fields), 400)
	}
	f.request(t, f.operator, "resources", draft(rev, `"memory_limit":"6m","cpu_limit":"0.01"`), 200)
}

func TestResourcesEncodedID(t *testing.T) {
	f := runtimeServer(t)
	encoded := ""
	for _, digit := range i64(f.id) {
		encoded += fmt.Sprintf("%%%02X", digit)
	}
	for _, op := range []struct{ method, verb, body string }{
		{http.MethodGet, "config", ""},
		{http.MethodPut, "resources", draft(f.revision(t), `"replicas":2`)},
	} {
		req := httptest.NewRequest(op.method, "/api/v1/apps/"+encoded+"/"+op.verb, strings.NewReader(op.body))
		req.Header.Set("Authorization", "Bearer "+f.operator)
		rec := httptest.NewRecorder()
		f.Config.Handler.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Errorf("encoded ID %s: HTTP %d", op.verb, rec.Code)
		}
	}
}

func TestResourcesInvalidIsAtomic(t *testing.T) {
	f := runtimeServer(t)
	rev := f.revision(t)
	for _, bad := range []string{
		`"replicas":0`, `"replicas":21`, `"replicas":1.5`, `"replicas":"3"`, `"replicas":2,"restart_condition":"always"`,
		`"restart_max_attempts":-1`, `"restart_max_attempts":2147483648`, `"cpu_limit":"NaN"`, `"cpu_limit":"+Inf"`,
		`"cpu_limit":"0.0000000001"`, `"cpu_limit":"1e30"`, `"cpu_limit":"-1"`, `"memory_limit":"0"`,
		`"memory_limit":"1e30g"`, `"memory_limit":"canary"`, `"command":"canary"`, `"placement":"global"`,
		`"replicas":null`, `"Replicas":1`, `"replicas":3,"replicas":2`, `"cpu_limit":"\ud800"`,
	} {
		f.request(t, f.operator, "resources", draft(rev, bad), 400)
	}
	for _, body := range []string{`{"replicas":2}`, `{"expected_revision":"` + rev + `"}`, draft(rev, `"replicas":3`) + `{}`, draft(rev, `"replicas":3`) + strings.Repeat(" ", api.RuntimeBodyLimit)} {
		f.request(t, f.operator, "resources", body, 400)
	}
	if f.revision(t) != rev {
		t.Fatal("invalid write changed saved settings")
	}
}

func TestResourcesGuards(t *testing.T) {
	f := runtimeServer(t)
	ctx := t.Context()
	rev := f.revision(t)
	body := draft(rev, `"replicas":3`)
	for _, level := range []api.Level{api.LevelRead, api.LevelWrite, api.LevelProvision} {
		f.request(t, issueAPIToken(t, f.q, f.uid, f.orgID, level), "resources", `{`, 403)
	}
	orgs := org.NewService(f.q)
	other, err := orgs.CreateOrg(ctx, f.uid, "Foreign")
	if err != nil {
		t.Fatal(err)
	}
	foreign := issueAPIToken(t, f.q, f.uid, other.ID, api.LevelOperator)
	put := func(h http.Handler, token string) int {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/apps/"+i64(f.id)+"/resources", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if got := put(f.Config.Handler, foreign); got != 404 {
		t.Fatalf("foreign id: %d", got)
	}
	installed := server.InstalledIngressHTTP(f.pool, nil, &server.ClientIngressBackends{}, panel.Tokens{}, api.NewService(f.q, nil, nil))
	if got := put(installed, f.operator); got != 423 {
		t.Fatalf("fixed ingress: %d", got)
	}
	sid := mcpInit(t, installed, f.operator)
	_, res := mcpCall(t, installed, f.operator, sid, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"krill_set_resources","arguments":{}}}`)
	if !res.IsError || !strings.HasPrefix(res.Content[0].Text, "ingress_gateway_locked:") {
		t.Fatal("fixed ingress did not refuse tool")
	}
	f.svc.SetDomainWriteLock(func(context.Context) (func(), error) { return nil, errors.New("transition") })
	f.request(t, f.operator, "resources", body, 423)
	malformed := postForm(t, f.Config.Handler, f.ui+"/advanced", f.cookie, url.Values{"expected_revision": {"not-a-revision"}, "replicas": {"1"}, "restart_condition": {"any"}})
	if !hasErrFlash(malformed) || !strings.Contains(flashText(malformed), "Reload") {
		t.Error("malformed precondition reached gateway")
	}
	form := url.Values{"expected_revision": {formRevision(t, f.Config.Handler, f.ui, f.cookie, "settings")}, "replicas": {"3"}, "restart_condition": {"any"}}
	if rec := postForm(t, f.Config.Handler, f.ui+"/advanced", f.cookie, form); !hasErrFlash(rec) {
		t.Fatal("form accepted during ingress transition")
	}
	f.svc.SetDomainWriteLock(func(ctx context.Context) (func(), error) {
		return func() {}, f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: f.uid})
	})
	f.request(t, f.operator, "resources", body, 403)
	f.svc.SetDomainWriteLock(nil)
	if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: f.uid, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	if err := f.q.SetDomainViaRelayByHost(ctx, db.SetDomainViaRelayByHostParams{Host: "settings.example.test", ViaRelay: true}); err != nil {
		t.Fatal(err)
	}
	f.request(t, f.operator, "resources", body, 423)
	if rec := postForm(t, f.Config.Handler, f.ui+"/advanced", f.cookie, form); !hasErrFlash(rec) {
		t.Fatal("via_relay form accepted")
	}
	f.request(t, f.operator, "resources", draft("stale", `"replicas":3`), 423)
	f.request(t, f.operator, "resources", draft(rev, `"replicas":0`), 423)
	if f.revision(t) != rev {
		t.Fatal("blocked settings saved")
	}
}

func TestResourcesConfigPathSnapshot(t *testing.T) {
	f := runtimeServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	orgs := org.NewService(f.q)
	var previous, next int64
	for _, name := range []string{"Second", "Third"} {
		p, err := orgs.CreateProject(ctx, f.orgID, name, "")
		if err != nil {
			t.Fatal(err)
		}
		env, err := orgs.CreateEnvironment(ctx, p.ID, "production")
		if err != nil {
			t.Fatal(err)
		}
		a, err := f.q.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: env.ID, Name: "web", Domain: name + ".example.test", SourceType: "image", Image: "nginx", Tag: "alpine", Port: 80})
		if err != nil {
			t.Fatal(err)
		}
		if name == "Second" {
			if err := orgs.RenameProject(ctx, p.ID, "Proj"); err != nil {
				t.Fatal(err)
			}
			previous = a.ID
		} else {
			next = p.ID
		}
	}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `LOCK TABLE environments IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/apps/Proj/production/web/config", nil)
	req.Header.Set("Authorization", "Bearer "+f.write)
	done := make(chan int, 1)
	go func() { rec := httptest.NewRecorder(); f.Config.Handler.ServeHTTP(rec, req); done <- rec.Code }()
	waitResourceLock(t, ctx, tx)
	// Both snapshots have two matching apps. Only a torn read sees one.
	q := f.q.WithTx(tx)
	if err := q.UpdateProjectName(ctx, db.UpdateProjectNameParams{ID: next, Name: "Proj"}); err != nil {
		t.Fatal(err)
	}
	if err := q.DeleteApplication(ctx, previous); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != 400 {
		t.Fatalf("config read a torn path: HTTP %d", code)
	}
}

func TestRuntimeGrantLostBeforeLookup(t *testing.T) {
	f := runtimeServer(t)
	seedLookalike(t, f.q, f.orgID, f.id, "duplicate")
	body := &placementBody{strings.NewReader(draft("stale", `"command":"check"`)), func() {
		if err := f.q.SetUserAdmin(t.Context(), db.SetUserAdminParams{ID: f.uid}); err != nil {
			t.Fatal(err)
		}
	}}
	r := httptest.NewRequest(http.MethodPut, "/api/v1/apps/Proj/production/web/healthcheck", body)
	r.Header.Set("Authorization", "Bearer "+f.operator)
	w := httptest.NewRecorder()
	f.Config.Handler.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatalf("revealed ambiguity after demotion: HTTP %d", w.Code)
	}
}

func TestResourcesPathChangesAtGateway(t *testing.T) {
	f := runtimeServer(t)
	ctx := t.Context()
	other := seedLookalike(t, f.q, f.orgID, f.id, "replacement")
	chain, err := f.q.GetApplicationChain(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.q.UpdateProjectName(ctx, db.UpdateProjectNameParams{ID: chain.ProjectID, Name: "Other"}); err != nil {
		t.Fatal(err)
	}
	// The draft is valid for the replacement, not for the app at lookup time.
	cfg, err := f.svc.AppConfig(ctx, api.Identity{OrgID: f.orgID}, i64(other))
	if err != nil {
		t.Fatal(err)
	}
	f.svc.SetDomainWriteLock(func(ctx context.Context) (func(), error) {
		_, err := f.pool.Exec(ctx, `UPDATE projects SET name=CASE WHEN id=$1 THEN 'Proj' ELSE 'Old' END WHERE organization_id=$2`, chain.ProjectID, f.orgID)
		return func() {}, err
	})
	f.request(t, f.operator, "resources", draft(cfg.Revision, `"replicas":3`), 409)
	if f.revision(t) != cfg.Revision {
		t.Fatal("changed the replacement app")
	}
}

func TestResourcesPathBecomesAmbiguous(t *testing.T) {
	for _, tc := range []struct{ section, patch string }{{"resources", `"replicas":2`}, {"healthcheck", `"command":"check"`}} {
		t.Run(tc.section, func(t *testing.T) {
			testPathBecomesAmbiguous(t, tc.section, tc.patch, 400)
		})
	}
	t.Run("expired grant", func(t *testing.T) {
		testPathBecomesAmbiguous(t, "healthcheck", `"command":"check"`, 403)
	})
}

func testPathBecomesAmbiguous(t *testing.T, section, patch string, want int) {
	f := runtimeServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	orgs := org.NewService(f.q)
	p, err := orgs.CreateProject(ctx, f.orgID, "Second", "")
	if err != nil {
		t.Fatal(err)
	}
	env, err := orgs.CreateEnvironment(ctx, p.ID, "production")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.q.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: env.ID, Name: "web", Domain: "another.example.test", SourceType: "image", Image: "nginx", Tag: "alpine", Port: 80}); err != nil {
		t.Fatal(err)
	}
	rev := f.revision(t)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	// A child lock pauses the writer after target selection, not in runtime preflight.
	locked, err := tx.Exec(ctx, `SELECT id FROM domains WHERE application_id=$1 FOR UPDATE`, f.id)
	if err != nil || locked.RowsAffected() == 0 {
		t.Fatal("expected a locked domain", err)
	}
	if want == 403 {
		if _, err := f.pool.Exec(ctx, `UPDATE api_tokens SET expires_at=clock_timestamp()+interval '1 second' WHERE level='operator'`); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPut, "/api/v1/apps/Proj/production/web/"+section, strings.NewReader(draft(rev, patch)))
	req.Header.Set("Authorization", "Bearer "+f.operator)
	done := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		f.Config.Handler.ServeHTTP(rec, req)
		done <- rec.Code
	}()
	// Rename only once the writer is waiting on the original match.
	waitResourceLock(t, ctx, tx)
	if err := orgs.RenameProject(ctx, p.ID, "Proj"); err != nil {
		t.Fatal(err)
	}
	if want == 403 {
		// An expired request must not learn about the relay or the new match.
		if err := f.q.WithTx(tx).SetDomainViaRelayByHost(ctx, db.SetDomainViaRelayByHostParams{Host: "settings.example.test", ViaRelay: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT pg_sleep_until(expires_at) FROM api_tokens WHERE level='operator'`); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != want {
		t.Fatalf("ambiguous write: HTTP %d, want %d", code, want)
	}
	f.request(t, f.write, "config", "", 400)
	cfg, err := f.svc.AppConfig(ctx, api.Identity{OrgID: f.orgID}, i64(f.id))
	if err != nil || cfg.Revision != rev || cfg.Resources.Replicas != 1 {
		t.Fatal("ambiguous save changed the original target", err)
	}
}

func waitResourceLock(t *testing.T, ctx context.Context, tx pgx.Tx) {
	t.Helper()
	for {
		var waiting bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_locks WHERE NOT granted AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestResourcesConcurrent(t *testing.T) {
	f := runtimeServer(t)
	rev := f.revision(t)
	start := make(chan struct{})
	codes := make(chan int, 2)
	for _, fields := range []string{`"replicas":2,"restart_max_attempts":3`, `"replicas":4,"restart_max_attempts":5`} {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/apps/"+i64(f.id)+"/resources", strings.NewReader(draft(rev, fields)))
		req.Header.Set("Authorization", "Bearer "+f.operator)
		go func() {
			<-start
			rec := httptest.NewRecorder()
			f.Config.Handler.ServeHTTP(rec, req)
			codes <- rec.Code
		}()
	}
	close(start)
	statuses := []int{<-codes, <-codes}
	slices.Sort(statuses)
	a, err := f.q.GetApplication(t.Context(), f.id)
	if !slices.Equal(statuses, []int{200, 409}) || err != nil || (a.Replicas != 2 && a.Replicas != 4) || a.RestartMaxAttempts != a.Replicas+1 {
		t.Fatal("expected one complete draft", statuses, err)
	}
}
