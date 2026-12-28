package server_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
)

// resolvingEngine holds an image deploy while it resolves the image's digest,
// the way a slow registry does, and counts service writes.
type resolvingEngine struct {
	noopEngine
	mu       sync.Mutex
	entered  chan struct{}
	deploys  int
	scales   int
	scaledTo []uint64
}

func (e *resolvingEngine) ResolveDigest(ctx context.Context, _, _ string) (string, error) {
	e.mu.Lock()
	if e.entered != nil {
		close(e.entered)
		e.entered = nil
	}
	e.mu.Unlock()
	<-ctx.Done()
	return "", ctx.Err()
}

func (e *resolvingEngine) ServiceDeploy(context.Context, docker.ServiceSpec) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.deploys++
	return nil
}

func (e *resolvingEngine) ServiceScale(_ context.Context, _ string, n uint64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.scales++
	e.scaledTo = append(e.scaledTo, n)
	return nil
}

func (e *resolvingEngine) counts() (int, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.deploys, e.scales
}

func latestDeployment(t *testing.T, q *db.Queries, appID int64) db.Deployment {
	t.Helper()
	ds, err := q.ListDeploymentsByApplication(context.Background(), appID)
	if err != nil || len(ds) == 0 {
		t.Fatalf("list deployments: %v (%d)", err, len(ds))
	}
	return ds[0]
}

type failedScaleEngine struct{ noopEngine }

func (failedScaleEngine) ServiceScale(context.Context, string, uint64) error {
	return errors.New("private scale diagnostic")
}

func TestStopScaleFailureAfterCancellation(t *testing.T) {
	f := lifecycleServer(t, failedScaleEngine{}, noopBuilder{}, true)
	id, err := f.dep.EnqueueImageErr(f.id, "manual", "nginx", "v2")
	if err != nil {
		t.Fatal(err)
	}
	var logs writeLog
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	e := &linkEnv{h: f.Config.Handler}
	ref := i64(f.id)
	text, failed := linkMCP(t, e, f.write)("krill_stop", `{"app":"`+ref+`"}`)
	if !failed || !strings.HasPrefix(text, "internal error") || strings.Contains(text, "private scale diagnostic") {
		t.Fatal("unsafe MCP failure")
	}
	_, reqID, found := strings.Cut(text, "request_id=")
	reqID = strings.TrimSuffix(reqID, ")")
	if !found || reqID == "" {
		t.Fatal("missing MCP request ID")
	}
	w := postForm(t, e.h, f.ui+"/stop", f.cookie, nil)
	if !hasErrFlash(w) || !flashHas(w, "flash.err.stop_application") {
		t.Fatal("expected scale failure")
	}
	if a, err := f.q.GetApplication(t.Context(), f.id); err != nil || a.Status == "idle" || a.Tag != "v2" {
		t.Fatal("failed scale marked idle or lost the admitted tag", err)
	}
	if d := latestDeployment(t, f.q, f.id); d.ID != id || d.Status != "error" || !strings.Contains(d.Log, "admin@example.test (API token ") {
		t.Fatal("missing cancellation or actor")
	}
	logs.Lock()
	defer logs.Unlock()
	log := logs.buf.String()
	if strings.Contains(log, "private scale diagnostic") || strings.Contains(log, f.write) || strings.Contains(log, "application stopped") {
		t.Fatal("unsafe stop failure audit")
	}
	for line := range strings.SplitSeq(log, "\n") {
		if strings.Contains(line, "request_id="+reqID) && strings.Contains(line, "stage=scale") && strings.Contains(line, "cancelled_deploys=["+i64(id)+"]") {
			return
		}
	}
	t.Error("cannot correlate the MCP failure with the scale and cancellation audit")
}

func TestStopCancellationWriteFailure(t *testing.T) {
	eng := &appWriteEngine{}
	f := lifecycleServer(t, eng, noopBuilder{}, true)
	ctx := t.Context()
	if _, err := f.pool.Exec(ctx, `ALTER TABLE deployments ADD CONSTRAINT reject_cancel CHECK(status <> 'error')`); err != nil {
		t.Fatal(err)
	}
	id, err := f.dep.EnqueueErr(f.id, "manual")
	if err != nil {
		t.Fatal(err)
	}
	w := postForm(t, f.Config.Handler, f.ui+"/stop", f.cookie, nil)
	if !hasErrFlash(w) || !flashHas(w, "flash.err.stop_partial") || eng.scales.Load() != 1 {
		t.Fatal("expected cancellation error after scale")
	}
	if a, err := f.q.GetApplication(ctx, f.id); err != nil || a.Status != "deploying" {
		t.Fatal("failed cancellation marked idle", err)
	}
	if _, err := f.pool.Exec(ctx, `ALTER TABLE deployments DROP CONSTRAINT reject_cancel`); err != nil {
		t.Fatal(err)
	}
	w = linkREST(&linkEnv{h: f.Config.Handler}, f.write, "POST", "/apps/"+i64(f.id)+"/stop", `{}`)
	if w.Code != 200 || eng.scales.Load() != 2 {
		t.Fatal("retry did not complete")
	}
	if d := latestDeployment(t, f.q, f.id); d.ID != id || d.Status != "error" || d.ErrorMessage != "stopped by owner@k.local before it was applied" {
		t.Fatal("retry lost the original cancellation")
	}
	if a, err := f.q.GetApplication(ctx, f.id); err != nil || a.Status != "idle" {
		t.Fatal("retry did not mark idle", err)
	}
}

func TestStopIdleWriteFailure(t *testing.T) {
	eng := &appWriteEngine{}
	f := placementServer(t, eng)
	ctx := t.Context()
	if err := f.q.UpdateApplicationStatus(ctx, db.UpdateApplicationStatusParams{ID: f.id, Status: "running"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `ALTER TABLE applications ADD CONSTRAINT private_diagnostic CHECK (status <> 'idle')`); err != nil {
		t.Fatal(err)
	}
	h := f.Config.Handler
	w := postForm(t, h, f.ui+"/stop", f.cookie, nil)
	if w.Code != 303 || !hasErrFlash(w) || !flashHas(w, "flash.err.stop_status") || strings.Contains(flashText(w), "private_diagnostic") {
		t.Errorf("expected partial stop error, got HTTP %d %q", w.Code, flashText(w))
	}
	e := &linkEnv{h: h}
	w = linkREST(e, f.write, "POST", "/apps/"+i64(f.id)+"/stop", `{}`)
	assertAPIErrorCode(t, w, "internal")
	if w.Code != 500 || strings.Contains(w.Body.String(), "private_diagnostic") {
		t.Errorf("unsafe REST stop response: HTTP %d", w.Code)
	}
	text, failed := linkMCP(t, e, f.write)("krill_stop", `{"app":"`+i64(f.id)+`"}`)
	if !failed || !strings.HasPrefix(text, "internal error") || strings.Contains(text, "private_diagnostic") {
		t.Error("expected redacted MCP stop error")
	}
	if app, err := f.q.GetApplication(ctx, f.id); err != nil || app.Status != "running" || eng.scales.Load() != 3 {
		t.Fatalf("status=%s after %d scale calls: %v", app.Status, eng.scales.Load(), err)
	}
}

// Stop pressed while a deploy still resolves its image cancels the deploy: the
// deployment says who stopped it, the app is idle, a new deploy is accepted at
// once, and the cancelled deploy never writes the service. Before the fix the
// Stop scaled a service the deploy had not created yet and the deploy then
// brought the app up.
func TestStopCancelsDeployNotYetApplied(t *testing.T) {
	for _, via := range []string{"ui", "api"} {
		t.Run(via, func(t *testing.T) {
			eng := &resolvingEngine{entered: make(chan struct{})}
			entered := eng.entered
			h, q, orgSvc, _, _ := buildDeployServer(t, nil, eng)
			fx := seedAPISuccessFixture(t, q, orgSvc)
			cookie := loginAs(t, q, "api-success@k.local")
			app, err := q.GetApplication(context.Background(), fx.appID)
			if err != nil {
				t.Fatal(err)
			}
			env, _ := q.GetEnvironment(context.Background(), app.EnvironmentID)
			base := "/orgs/" + i64(fx.orgID) + "/projects/" + i64(env.ProjectID) + "/environments/" + i64(env.ID) + "/apps/" + i64(fx.appID)

			if rec := postForm(t, h, base+"/deploy", cookie, url.Values{}); rec.Code != http.StatusSeeOther {
				t.Fatalf("deploy: %d", rec.Code)
			}
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("deployment did not reach image resolution")
			}

			switch via {
			case "ui":
				if rec := postForm(t, h, base+"/stop", cookie, url.Values{}); rec.Code != http.StatusSeeOther || !flashHas(rec, "flash.ok.stop_cancelled_deploy") || rec.Header().Get("Location") != base {
					t.Fatalf("stop: %d %q", rec.Code, flashText(rec))
				}
			case "api":
				req := httptest.NewRequest(http.MethodPost, "/api/v1/apps/"+i64(fx.appID)+"/stop", strings.NewReader("{}"))
				req.Header.Set("Authorization", "Bearer "+fx.token)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("api stop: %d %s", rec.Code, rec.Body.String())
				}
			}

			// Recorded by the stop itself, before it returned.
			d := latestDeployment(t, q, fx.appID)
			if d.Status != "error" || !strings.Contains(d.ErrorMessage, "stopped by api-success@k.local") ||
				!strings.HasSuffix(d.ErrorMessage, "before it was applied") {
				t.Fatalf("deployment = %s %v", d.Status, d.ErrorMessage)
			}
			if strings.Contains(d.ErrorMessage, "(API token ") != (via == "api") {
				t.Fatalf("wrong Stop actor: %s", d.ErrorMessage)
			}
			if !strings.Contains(d.Log, d.ErrorMessage) {
				t.Fatalf("deploy log does not say it was stopped: %q", d.Log)
			}
			got, _ := q.GetApplication(context.Background(), fx.appID)
			if got.Status != "idle" {
				t.Fatalf("app status = %q, want idle", got.Status)
			}
			if n, _ := q.CountRunningDeploymentsByApplication(context.Background(), fx.appID); n != 0 {
				t.Fatalf("%d deployments still in flight after the stop", n)
			}
			// The worker ran on to the end of the cancelled deploy by now if it
			// was going to apply it: give it the chance, then look.
			time.Sleep(200 * time.Millisecond)
			deploys, scales := eng.counts()
			if deploys != 0 || scales != 1 {
				t.Fatalf("service writes: %d deploys, %d scales; want 0 and 1", deploys, scales)
			}
			if d2 := latestDeployment(t, q, fx.appID); d2.Status != "error" || d2.ErrorMessage != d.ErrorMessage {
				t.Fatalf("stopped deployment rewritten: %s %v", d2.Status, d2.ErrorMessage)
			}
		})
	}
}
