package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/secret"
)

func TestAutoDeployLoopbackDeliveryAndAdmission(t *testing.T) {
	secret.Init("isolated-delivery-test-key")
	t.Cleanup(func() { secret.Init("") })
	f := lifecycleServer(t, noopEngine{}, noopBuilder{}, true)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	if _, err := f.pool.Exec(ctx, `UPDATE members SET role='owner' WHERE user_id=$1 AND organization_id=$2`, f.uid, f.orgID); err != nil {
		t.Fatal(err)
	}
	if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: f.uid, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	op := issueAPIToken(t, f.q, f.uid, f.orgID, api.LevelOperator)
	image, err := f.q.GetApplication(ctx, f.id)
	if err != nil {
		t.Fatal(err)
	}
	git, err := f.q.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: image.EnvironmentID,
		Name: "git-app", Domain: "git-app.example.com", SourceType: "dockerfile", GitUrl: "https://example.com/repo", GitBranch: "main", DockerfilePath: "Dockerfile", Port: 80})
	if err != nil {
		t.Fatal(err)
	}
	oldKey, newKey := strings.Repeat("1b", 32), strings.Repeat("e3", 32)
	for _, id := range []int64{image.ID, git.ID} {
		seedAutoDeploy(t, f.q, id, secret.Enc(oldKey))
	}
	started, finish := make(chan struct{}), make(chan struct{})
	release := func() {
		select {
		case <-finish:
		default:
			close(finish)
		}
	}
	defer release()
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Snapshot-Barrier") == "1" {
			r.Body = &autoDeployHeldBody{ReadCloser: r.Body, wait: func() {
				close(started)
				select {
				case <-finish:
				case <-r.Context().Done():
				}
			}}
		}
		f.Config.Handler.ServeHTTP(w, r)
	}))
	defer func() { release(); s.Close() }()
	type result struct {
		code  int
		retry string
		body  []byte
		err   error
	}
	request := func(method, path, body string, headers map[string]string) result {
		r, err := http.NewRequestWithContext(ctx, method, s.URL+path, strings.NewReader(body))
		if err != nil {
			return result{err: err}
		}
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		resp, err := s.Client().Do(r)
		if err != nil {
			return result{err: err}
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		return result{code: resp.StatusCode, retry: resp.Header.Get("Retry-After"), body: data, err: err}
	}
	assert := func(got result, want int) {
		t.Helper()
		if got.err != nil || got.code != want || strings.Contains(string(got.body), oldKey) || strings.Contains(string(got.body), newKey) {
			t.Fatalf("loopback response: got HTTP %d, want %d and no credential; transport error: %v", got.code, want, got.err)
		}
	}
	apiHeaders := map[string]string{"Authorization": "Bearer " + op, "Content-Type": "application/json"}
	appPath := func(id int64) string { return "/api/v1/apps/" + i64(id) + "/autodeploy" }
	read := func(id int64) autoDeployState {
		t.Helper()
		resp := request(http.MethodGet, appPath(id), "", apiHeaders)
		assert(resp, 200)
		var state autoDeployState
		if json.Unmarshal(resp.body, &state) != nil || state.ID != id {
			t.Fatal("invalid status receipt")
		}
		return state
	}
	toggle := func(state autoDeployState, desired bool) result {
		body := fmt.Sprintf(`{"kind":%q,"enabled":%t,"expected_revision":%q,"confirm":true}`, state.Kind, desired, state.Revision)
		return request(http.MethodPut, appPath(state.ID), body, apiHeaders)
	}
	rotate := func(state autoDeployState) result {
		body := fmt.Sprintf(`{"kind":%q,"expected_revision":%q,"confirm":true,"secure_channel_ready":true,"secret":%q}`, state.Kind, state.Revision, newKey)
		return request(http.MethodPut, appPath(state.ID)+"-secret", body, apiHeaders)
	}
	github := func(branch, key string, hold bool) result {
		body := fmt.Sprintf(`{"ref":%q}`, "refs/heads/"+branch)
		h := map[string]string{"X-GitHub-Event": "push", "X-Hub-Signature-256": ghSign(key, []byte(body))}
		if hold {
			h["X-Test-Snapshot-Barrier"] = "1"
		}
		return request(http.MethodPost, "/webhooks/github/"+i64(git.ID), body, h)
	}
	ci := func(auth, query string) result {
		return request(http.MethodPost, "/webhooks/deploy/"+i64(image.ID)+query, "", map[string]string{"Authorization": auth})
	}
	count := func(id int64, want int) {
		t.Helper()
		rows, err := f.q.ListDeploymentsByApplication(ctx, id)
		if err != nil || len(rows) != want {
			t.Fatalf("expected %d deployment rows, got %d: %v", want, len(rows), err)
		}
	}

	assert(github("other", oldKey, false), 200)
	assert(github("main", newKey, false), 404)
	assert(ci(oldKey, ""), 404)
	assert(ci("Bearer "+oldKey, "?tag=bad%20tag"), 400)
	count(image.ID, 0)
	count(git.ID, 0)

	staleGit := make(chan result, 1)
	go func() { staleGit <- github("main", oldKey, true) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("GitHub hook did not reach the authenticated app snapshot")
	}
	assert(toggle(read(git.ID), false), 200)
	assert(github("main", oldKey, false), 404)
	assert(rotate(read(git.ID)), 200)
	assert(toggle(read(git.ID), true), 200)
	release()
	pending := <-staleGit
	assert(pending, 503)
	if pending.retry != "30" {
		t.Fatal("stale delivery did not include Retry-After")
	}
	count(git.ID, 0)
	assert(github("main", oldKey, false), 404)
	assert(github("main", newKey, false), 202)
	count(git.ID, 1)

	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `LOCK TABLE deployments IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	pendingCI := make(chan result, 1)
	go func() { pendingCI <- ci("Bearer "+oldKey, "?tag=first") }()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_locks WHERE relation='deployments'::regclass AND database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND mode='RowExclusiveLock' AND NOT granted)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("CI hook did not reach deployment insert")
		}
	}
	assert(toggle(read(image.ID), false), 503)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	assert(<-pendingCI, 202)
	count(image.ID, 1)
	assert(toggle(read(image.ID), false), 200)
	assert(ci("Bearer "+oldKey, "?tag=blocked"), 404)
	assert(rotate(read(image.ID)), 200)
	assert(toggle(read(image.ID), true), 200)
	assert(ci("Bearer "+oldKey, ""), 404)
	assert(ci("Bearer "+newKey, "?tag=blocked"), 503)
	count(image.ID, 1)
	current, err := f.q.GetApplication(ctx, image.ID)
	if err != nil || current.Tag != "first" {
		t.Fatal("a refused tag changed the application while its worker was parked")
	}
	accepted := latestDeployment(t, f.q, image.ID)
	if err := f.q.FinishDeployment(ctx, db.FinishDeploymentParams{ID: accepted.ID, Status: "done"}); err != nil {
		t.Fatal(err)
	}
	assert(ci("Bearer "+newKey, "?tag=next"), 202)
	count(image.ID, 2)
}

type autoDeployHeldBody struct {
	io.ReadCloser
	wait func()
}

func (b *autoDeployHeldBody) Read(p []byte) (int, error) {
	if b.wait != nil {
		b.wait()
		b.wait = nil
	}
	return b.ReadCloser.Read(p)
}
