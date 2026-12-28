package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/server"
)

type appDeployAPIEngine struct {
	pendingEngine
	updates atomic.Int32
	fail    atomic.Bool
	pause   atomic.Pointer[progressPause]
}

type progressPause struct{ entered, resume chan struct{} }

func (e *appDeployAPIEngine) ServiceProgress(ctx context.Context, name string, baseline []string) (docker.ServiceProgress, error) {
	if p := e.pause.Swap(nil); p != nil {
		close(p.entered)
		select {
		case <-p.resume:
		case <-ctx.Done():
			return docker.ServiceProgress{}, ctx.Err()
		}
	}
	return e.pendingEngine.ServiceProgress(ctx, name, baseline)
}

func (*appDeployAPIEngine) ValidateRelease(context.Context, docker.ServiceSpec, []string) error {
	return nil
}

func (e *appDeployAPIEngine) ServiceDeploy(ctx context.Context, spec docker.ServiceSpec) error {
	e.updates.Add(1)
	if e.fail.Load() {
		return fmt.Errorf("test: swarm rejected the update")
	}
	return e.pendingEngine.ServiceDeploy(ctx, spec)
}

func TestAPIApplySettingsAndRollback(t *testing.T) {
	secret.Init("app-deploy-api-test")
	defer secret.Init("")
	eng := &appDeployAPIEngine{}
	h, q, orgSvc, pool, dep := buildDeployServer(t, nil, eng)
	base, cookie, appID := domainFixture(t, h, q, orgSvc, "api-app-deploy.test")
	ctx := t.Context()
	chain, err := q.GetApplicationChain(ctx, appID)
	if err != nil {
		t.Fatal(err)
	}
	owner := mkUser(t, q, "api-app-deploy-owner@example.test")
	if _, err := q.CreateMember(ctx, db.CreateMemberParams{OrganizationID: chain.OrgID, UserID: owner, Role: "owner"}); err != nil {
		t.Fatal(err)
	}
	write := issueAPIToken(t, q, owner, chain.OrgID, api.LevelWrite)
	read := issueAPIToken(t, q, owner, chain.OrgID, api.LevelRead)
	appPath := "/api/v1/apps/" + i64(appID)
	apply := func(head int64) string { return fmt.Sprintf(`{"expected_latest_deployment_id":%d}`, head) }
	rollback := func(head, source int64) string {
		return fmt.Sprintf(`{"expected_latest_deployment_id":%d,"source_deployment_id":%d}`, head, source)
	}
	refuse := func(token, path, body string, status int, code string) {
		t.Helper()
		rec := provCall(t, h, token, path, body)
		if rec.Code != status {
			t.Fatalf("%s: HTTP %d, want %d: %s", path, rec.Code, status, rec.Body)
		}
		assertAPIErrorCode(t, rec, code)
	}
	accepted := func(path, body string) int64 {
		t.Helper()
		rec := provCall(t, h, write, path, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d: %s", path, rec.Code, rec.Body)
		}
		var out api.DeployAccepted
		decodeInto(t, rec, &out)
		if out.DeploymentID <= 0 || out.Status != "running" || strings.Contains(rec.Body.String(), "first-value") {
			t.Fatalf("unexpected admission payload: %s", rec.Body)
		}
		if strings.HasSuffix(path, "/rollback") {
			var rolled api.RollbackAccepted
			decodeInto(t, rec, &rolled)
			if rolled.SourceDeploymentID <= 0 || !strings.Contains(rolled.Scope, "volume contents or database schema/data") {
				t.Fatalf("rollback did not report its target and recovery limits: %s", rec.Body)
			}
		}
		return out.DeploymentID
	}
	setEnv := func(value string) {
		t.Helper()
		rec := provCall(t, h, write, appPath+"/env", fmt.Sprintf(`{"key":"MODE","value":%q}`, value))
		if rec.Code != http.StatusOK {
			t.Fatalf("save env: HTTP %d: %s", rec.Code, rec.Body)
		}
	}
	latest := func() int64 {
		t.Helper()
		// Admission uses attempt IDs, not the panel's wall-clock order.
		var head int64
		if err := pool.QueryRow(ctx, "SELECT max(id) FROM deployments WHERE application_id = $1", appID).Scan(&head); err != nil {
			t.Fatal(err)
		}
		return head
	}

	setEnv("first-value")
	first := dep.Enqueue(appID, "manual")
	waitDeployment(t, q, first, "done")
	resolveCount := eng.resolves.Load()
	refuse(read, appPath+"/apply-settings", apply(first), http.StatusForbidden, "forbidden")
	refuse(write, appPath+"/apply-settings", `{}`, http.StatusBadRequest, "invalid")
	refuse(write, appPath+"/apply-settings", apply(first), http.StatusConflict, "nothing_to_apply")
	setEnv("second-value")
	eng.stopped.Store(true)
	refuse(write, appPath+"/apply-settings", apply(first), http.StatusConflict, "app_stopped")
	eng.stopped.Store(false)
	eng.live.Store("nginx@sha256:" + strings.Repeat("c", 64))
	refuse(write, appPath+"/apply-settings", apply(first), http.StatusConflict, "apply_target_moved")
	eng.live.Store("")
	appSettings, err := q.GetApplication(ctx, appID)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.UpdateApplicationImage(ctx, db.UpdateApplicationImageParams{ID: appID, Image: appSettings.Image, Tag: "other-tag"}); err != nil {
		t.Fatal(err)
	}
	refuse(write, appPath+"/apply-settings", apply(first), http.StatusConflict, "apply_needs_deploy")
	if err := q.UpdateApplicationImage(ctx, db.UpdateApplicationImageParams{ID: appID, Image: appSettings.Image, Tag: appSettings.Tag}); err != nil {
		t.Fatal(err)
	}
	if latest() != first {
		t.Fatal("a refused apply created a deployment")
	}

	rec := postForm(t, h, base+"/apply-settings", cookie, url.Values{})
	if rec.Code != http.StatusSeeOther || hasErrFlash(rec) {
		t.Fatalf("UI apply: HTTP %d, %q", rec.Code, flashCookieValue(rec))
	}
	afterUI := waitDeployment(t, q, latest(), "done")
	setEnv("third-value")
	afterAPI := waitDeployment(t, q, accepted(appPath+"/apply-settings", apply(afterUI.ID)), "done")
	if afterUI.ImageTag != pendingDigest || afterAPI.ImageTag != pendingDigest || eng.resolves.Load() != resolveCount {
		t.Fatalf("UI/API apply did not reuse the digest: %q / %q, lookups=%d", afterUI.ImageTag, afterAPI.ImageTag, eng.resolves.Load()-resolveCount)
	}
	for _, d := range []db.Deployment{afterUI, afterAPI} {
		if !strings.Contains(d.Log, "no pull of a tag, no build") {
			t.Fatalf("deployment %d was not an apply: %s", d.ID, d.Log)
		}
	}
	refuse(write, appPath+"/apply-settings", apply(afterUI.ID), http.StatusConflict, "deployment_head_changed")

	setEnv("failed-value")
	eng.fail.Store(true)
	failed := waitDeployment(t, q, accepted(appPath+"/apply-settings", apply(afterAPI.ID)), "error")
	eng.fail.Store(false)
	updates := eng.updates.Load()
	if _, err := pool.Exec(ctx, "UPDATE deployments SET started_at = started_at - interval '1 day' WHERE id = $1", failed.ID); err != nil {
		t.Fatal(err)
	}
	refuse(write, appPath+"/apply-settings", apply(afterAPI.ID), http.StatusConflict, "deployment_head_changed")
	if latest() != failed.ID || eng.updates.Load() != updates {
		t.Fatal("replaying a failed operation queued a new rollout")
	}
	listReq := httptest.NewRequest(http.MethodGet, appPath+"/deployments", nil)
	listReq.Header.Set("Authorization", "Bearer "+read)
	listRec := httptest.NewRecorder()
	h.ServeHTTP(listRec, listReq)
	var history []api.DeploymentSummary
	decodeInto(t, listRec, &history)
	if listRec.Code != http.StatusOK || len(history) != 4 || history[0].ID != failed.ID || history[0].RollbackEligible || history[3].ID != first || !history[3].RollbackEligible {
		t.Fatalf("history must surface the admission head and eligible source independently: %s", listRec.Body)
	}

	other := seedAPISuccessFixture(t, q, orgSvc)
	refuse(write, appPath+"/rollback", rollback(failed.ID, 0), http.StatusBadRequest, "invalid")
	refuse(read, appPath+"/rollback", rollback(failed.ID, first), http.StatusForbidden, "forbidden")
	refuse(other.token, appPath+"/rollback", rollback(failed.ID, first), http.StatusNotFound, "not_found")
	foreign := dep.Enqueue(other.appID, "manual")
	waitDeployment(t, q, foreign, "done")
	refuse(write, appPath+"/rollback", rollback(failed.ID, foreign), http.StatusNotFound, "not_found")
	refuse(write, appPath+"/rollback", rollback(failed.ID, failed.ID), http.StatusConflict, "release_unavailable")
	rolled := waitDeployment(t, q, accepted(appPath+"/rollback", rollback(failed.ID, first)), "done")
	if rolled.ImageTag != pendingDigest || rolled.RollbackSourceID == nil || *rolled.RollbackSourceID != first || !strings.Contains(rolled.Log, "rollback to deployment "+i64(first)) {
		t.Fatalf("rollback did not use the selected release: %+v", rolled)
	}
	app, err := q.GetApplication(ctx, appID)
	if err != nil || strings.TrimSpace(app.EnvText) != "MODE=first-value" {
		t.Fatal("rollback did not restore historical editor env")
	}
	refuse(write, appPath+"/rollback", rollback(failed.ID, first), http.StatusConflict, "deployment_head_changed")
	if latest() != rolled.ID {
		t.Fatal("replaying rollback queued another rollout")
	}

	setEnv("next-value")
	pause := &progressPause{make(chan struct{}), make(chan struct{})}
	eng.pause.Store(pause)
	requestCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(requestCtx, http.MethodPost, appPath+"/apply-settings", strings.NewReader(apply(rolled.ID)))
	req.Header.Set("Authorization", "Bearer "+write)
	req.Header.Set("Content-Type", "application/json")
	concurrent := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(concurrent, req)
	}()
	select {
	case <-pause.entered:
	case <-requestCtx.Done():
		t.Fatal("apply did not reach live-state preflight")
	}
	competing, err := q.CreateDeployment(ctx, db.CreateDeploymentParams{ApplicationID: appID, Trigger: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	refuse(write, appPath+"/rollback", rollback(competing.ID, first), http.StatusConflict, "conflict")
	if err := q.FinishDeployment(ctx, db.FinishDeploymentParams{ID: competing.ID, Status: "error"}); err != nil {
		t.Fatal(err)
	}
	close(pause.resume)
	select {
	case <-done:
	case <-requestCtx.Done():
		t.Fatal("apply did not finish after preflight")
	}
	if concurrent.Code != http.StatusConflict || latest() != competing.ID {
		t.Fatalf("apply admitted on stale history: HTTP %d: %s", concurrent.Code, concurrent.Body)
	}
	assertAPIErrorCode(t, concurrent, "deployment_head_changed")

	mcpServer := server.New(config.Config{AgentAPIEnabled: true}, auth.NewService(q), orgSvc, q, dep, eng, nil, nil)
	mcpServer.SetAPI(api.NewAuthenticator(q, orgSvc), api.NewService(q, eng, dep))
	ts := httptest.NewServer(mcpServer.Router())
	defer ts.Close()
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "release-api-test", Version: "1"}, nil)
	session, err := mcpClient.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: ts.URL + "/mcp", DisableStandaloneSSE: true,
		HTTPClient: &http.Client{Transport: releaseTokenTransport(write)},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "krill_apply_settings",
		Arguments: map[string]any{"app": i64(appID), "expected_latest_deployment_id": competing.ID},
	})
	if err != nil || result.IsError || len(result.Content) != 1 {
		t.Fatalf("MCP apply: %+v, %v", result, err)
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	var out api.DeployAccepted
	if !ok || json.Unmarshal([]byte(text.Text), &out) != nil || out.DeploymentID <= competing.ID {
		t.Fatalf("MCP apply did not return a new deployment: %+v", result)
	}
	if applied := waitDeployment(t, q, out.DeploymentID, "done"); applied.ImageTag != pendingDigest {
		t.Fatalf("MCP apply changed the image: %q", applied.ImageTag)
	}
	statusReq := httptest.NewRequest(http.MethodGet, "/api/v1/deployments/"+i64(out.DeploymentID), nil)
	statusReq.Header.Set("Authorization", "Bearer "+read)
	statusRec := httptest.NewRecorder()
	h.ServeHTTP(statusRec, statusReq)
	var status api.DeploymentDetail
	decodeInto(t, statusRec, &status)
	if statusRec.Code != http.StatusOK || status.ID != out.DeploymentID || status.Status != "done" {
		t.Fatalf("deployment status: HTTP %d: %s", statusRec.Code, statusRec.Body)
	}
}

type releaseTokenTransport string

func (token releaseTokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(token))
	return http.DefaultTransport.RoundTrip(r)
}

func TestAppWriteExactDeploymentIDs(t *testing.T) {
	secret.Init("release-id-test")
	t.Cleanup(func() { secret.Init("") })
	f := runtimeServer(t)
	ctx := t.Context()
	// Neither precondition nor the historical source can round-trip through float64.
	if _, err := f.pool.Exec(ctx, `ALTER SEQUENCE deployments_id_seq RESTART WITH 9007199254740993 INCREMENT BY 2`); err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/apps/" + i64(f.id)
	refuse := func(verb, body, want string) {
		t.Helper()
		w := provCall(t, f.Config.Handler, f.write, base+"/"+verb, body)
		if w.Code != http.StatusConflict {
			t.Fatalf("%s: HTTP %d, expected conflict", verb, w.Code)
		}
		assertAPIErrorCode(t, w, want)
	}
	refuse("apply-settings", `{"expected_latest_deployment_id":0}`, "nothing_to_apply")
	first := f.dep.Enqueue(f.id, "manual")
	waitDeployment(t, f.q, first, "done")
	refuse("apply-settings", `{"expected_latest_deployment_id":9007199254740993}`, "nothing_to_apply")
	refuse("rollback", `{"expected_latest_deployment_id":0,"source_deployment_id":9007199254740993}`, "deployment_head_changed")
	if err := f.q.UpdateApplicationEnv(ctx, db.UpdateApplicationEnvParams{ID: f.id, EnvText: "MODE=second"}); err != nil {
		t.Fatal(err)
	}
	call := linkMCP(t, &linkEnv{h: f.Config.Handler}, f.write)
	apply := `{"app":"` + i64(f.id) + `","expected_latest_deployment_id":9007199254740993}`
	text, failed := call("krill_apply_settings", apply)
	var out api.DeployAccepted
	if failed || json.Unmarshal([]byte(text), &out) != nil || out.DeploymentID != 9007199254740995 {
		t.Fatal("MCP Apply did not use the exact latest attempt")
	}
	waitDeployment(t, f.q, out.DeploymentID, "done")
	roll := `{"app":"` + i64(f.id) + `","expected_latest_deployment_id":9007199254740995,"source_deployment_id":9007199254740993}`
	text, failed = call("krill_rollback", roll)
	var rolled api.RollbackAccepted
	if failed || json.Unmarshal([]byte(text), &rolled) != nil || rolled.SourceDeploymentID != first {
		t.Fatal("MCP Rollback lost the exact source or latest attempt")
	}
	row := waitDeployment(t, f.q, rolled.DeploymentID, "done")
	if row.RollbackSourceID == nil || *row.RollbackSourceID != first {
		t.Fatal("wrong historical release queued")
	}
}

func TestInstalledIngressRefusesReleaseWrites(t *testing.T) {
	eng := &appDeployAPIEngine{}
	_, q, orgSvc, pool, dep := buildDeployServer(t, nil, eng)
	f := seedAPISuccessFixture(t, q, orgSvc)
	svc := api.NewService(q, eng, dep)
	h := server.InstalledIngressHTTP(pool, nil, &server.ClientIngressBackends{}, panel.Tokens{}, svc)
	base := "/api/v1/apps/" + f.path
	for _, tc := range []struct{ path, body string }{
		{base + "/apply-settings", `{"expected_latest_deployment_id":0}`},
		{base + "/rollback", `{"expected_latest_deployment_id":0,"source_deployment_id":1}`},
	} {
		if rec := provCall(t, h, f.token, tc.path, tc.body); rec.Code != http.StatusLocked {
			t.Errorf("installed ingress %s: HTTP %d: %s", tc.path, rec.Code, rec.Body)
		}
	}
	rows, err := q.ListDeploymentSummariesByApplication(t.Context(), f.appID)
	if err != nil || len(rows) != 0 || eng.updates.Load() != 0 {
		t.Fatalf("blocked ingress writes changed deploy state: rows=%d, updates=%d, err=%v", len(rows), eng.updates.Load(), err)
	}
}
