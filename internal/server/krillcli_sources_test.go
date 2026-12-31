package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/org"
)

func TestKrillCLISourceReceiptsMatchRequest(t *testing.T) {
	dir := t.TempDir()
	buildCLI(t, dir)
	rev, next := strings.Repeat("a", 64), strings.Repeat("b", 64)
	save := `{"expected_revision":"` + rev + `","source_type":"image","image":"nginx","tag":"stable","confirm":true}`
	create := `{"name":"app","git_url":"https://example.test/app.git","git_branch":"main","dockerfile_path":"Dockerfile","port":8080,"domain":" \tApp.Example.Test  ","confirm":true}`
	for _, tc := range []struct {
		name, command, id, method, path, stdin, receipt, value string
		exit                                                   int
	}{
		{"changed with unchanged revision", "set-source", "13", http.MethodPut, "/api/v1/apps/13/source", save, `{"id":13,"changed":true,"revision":"` + rev + `","next_action":"deploy"}`, rev, 4},
		{"no-op with different revision", "set-source", "13", http.MethodPut, "/api/v1/apps/13/source", save, `{"id":13,"changed":false,"revision":"` + next + `","next_action":"none"}`, next, 4},
		{"changed with new revision", "set-source", "13", http.MethodPut, "/api/v1/apps/13/source", save, `{"id":13,"changed":true,"revision":"` + next + `","next_action":"deploy"}`, next, 0},
		{"no-op with same revision", "set-source", "13", http.MethodPut, "/api/v1/apps/13/source", save, `{"id":13,"changed":false,"revision":"` + rev + `","next_action":"none"}`, rev, 0},
		{"created on different domain", "create-git-app", "10", http.MethodPost, "/api/v1/environments/10/git-apps", create, `{"id":17,"environment_id":10,"domain":"other.example.test","created":true}`, "other.example.test", 4},
		{"created on normalized domain", "create-git-app", "10", http.MethodPost, "/api/v1/environments/10/git-apps", create, `{"id":17,"environment_id":10,"domain":"app.example.test","created":true}`, "app.example.test", 0},
		{"repeat on normalized domain", "create-git-app", "10", http.MethodPost, "/api/v1/environments/10/git-apps", create, `{"id":17,"environment_id":10,"domain":"app.example.test","created":false}`, "app.example.test", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != tc.stdin || r.Method != tc.method || r.URL.RequestURI() != tc.path {
					t.Error("CLI did not send the expected request unchanged")
				}
				_, _ = io.WriteString(w, tc.receipt)
			}))
			defer s.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, filepath.Join(dir, "krill-cli"), "--json", tc.command, tc.id)
			cmd.Dir = dir
			cmd.Env = []string{"HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "KRILL_TOKEN=synthetic", "KRILL_SERVER=" + s.URL}
			cmd.Stdin = strings.NewReader(tc.stdin)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if calls.Load() != 1 {
				t.Errorf("made %d requests, want exactly one", calls.Load())
			}
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.exit {
				t.Fatalf("want exit %d, got %v", tc.exit, err)
			}
			if tc.exit == 4 {
				if stdout.Len() != 0 || !strings.Contains(stderr.String(), "outcome unknown") || strings.Contains(stderr.String(), tc.value) {
					t.Error("expected only a safe outcome-unknown diagnostic")
				}
			} else if stderr.Len() != 0 || !strings.Contains(stdout.String(), tc.value) {
				t.Error("expected the verified receipt on stdout")
			}
		})
	}
}

func TestSourcesWire(t *testing.T) {
	f := lifecycleServer(t, noopEngine{}, noopBuilder{}, true)
	ctx := t.Context()
	if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: f.uid, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	op := issueAPIToken(t, f.q, f.uid, f.orgID, api.LevelOperator)
	read := issueAPIToken(t, f.q, f.uid, f.orgID, api.LevelRead)
	e := &linkEnv{h: f.Config.Handler}
	call := linkMCP(t, e, op)
	app, err := f.q.GetApplication(ctx, f.id)
	if err != nil {
		t.Fatal(err)
	}
	createPath := "/environments/" + i64(app.EnvironmentID) + "/git-apps"
	body := `{"name":"git-app","git_url":"https://example.test/acme/app.git","git_branch":"main","dockerfile_path":"Dockerfile","port":8080,"domain":"git-app.example.test","confirm":true}`
	w := linkREST(e, f.write, http.MethodPost, createPath, body)
	if w.Code != http.StatusForbidden {
		t.Errorf("write token creation: got HTTP %d", w.Code)
	}
	w = linkREST(e, op, http.MethodPost, createPath, body)
	if w.Code != http.StatusOK {
		t.Fatalf("Git create: HTTP %d %s", w.Code, w.Body.String())
	}
	var created struct {
		ID      int64
		Created bool
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.ID <= 0 || !created.Created {
		t.Fatalf("create receipt %+v: %v", created, err)
	}
	run := buildCLI(t, t.TempDir())
	var cliRepeat struct {
		ID      int64
		Created bool
	}
	if err := json.Unmarshal(run(t, f.URL, op, body, 0, "create-git-app", i64(app.EnvironmentID)), &cliRepeat); err != nil || cliRepeat.Created || cliRepeat.ID != created.ID {
		t.Fatalf("CLI repeat: %+v %v", cliRepeat, err)
	}
	run(t, f.URL, f.write, body, 6, "create-git-app", i64(app.EnvironmentID))
	if out, failed := call("krill_create_git_app", fmt.Sprintf(`{"environment_id":%d,%s`, app.EnvironmentID, body[1:])); failed || !strings.Contains(out, `"created":false`) && !strings.Contains(out, `"created": false`) {
		t.Fatalf("MCP repeat: %s", out)
	}
	ref := i64(created.ID)
	path := "/apps/" + ref + "/source"
	w = linkREST(e, read, http.MethodGet, path, "")
	var source struct {
		Revision string
		GitURL   string `json:"git_url"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &source); w.Code != 200 || err != nil || source.Revision == "" || source.GitURL != "https://example.test/acme/app.git" {
		t.Fatalf("source read: HTTP %d %+v %v", w.Code, source, err)
	}
	var cliSource = source
	cliSource.Revision = ""
	if err := json.Unmarshal(run(t, f.URL, read, "", 0, "source", ref), &cliSource); err != nil || cliSource != source {
		t.Fatalf("CLI source disagrees with REST: %+v %v", cliSource, err)
	}
	patch := fmt.Sprintf(`{"expected_revision":%q,"source_type":"dockerfile","git_url":"https://example.test/acme/app.git","git_branch":"next","dockerfile_path":"Dockerfile","confirm":true}`, source.Revision)
	if w = linkREST(e, op, http.MethodPut, path, strings.Replace(patch, "example.test/", "user:write-canary@example.test/", 1)); w.Code != 400 || strings.Contains(w.Body.String(), "write-canary") {
		t.Fatalf("credential-bearing URL refusal: HTTP %d", w.Code)
	}
	if w = linkREST(e, op, http.MethodPut, path, strings.Replace(patch, "Dockerfile", "build/../Dockerfile", 1)); w.Code != 400 {
		t.Fatalf("escaping path accepted: HTTP %d", w.Code)
	}
	if w = linkREST(e, op, http.MethodPut, path, patch); w.Code != 200 {
		t.Fatalf("save: HTTP %d %s", w.Code, w.Body.String())
	}
	run(t, f.URL, op, patch, 3, "set-source", ref)
	if w = linkREST(e, op, http.MethodPut, path, patch); w.Code != 409 {
		t.Fatalf("stale save: HTTP %d", w.Code)
	}
	if w = linkREST(e, op, http.MethodPut, "/apps/9223372036854775807/source", patch); w.Code != 404 {
		t.Fatalf("missing app: HTTP %d", w.Code)
	}
	if rows, err := f.q.ListDeploymentsByApplication(ctx, created.ID); err != nil || len(rows) != 0 {
		t.Fatalf("draft queued a deployment: %d, %v", len(rows), err)
	}
	if err := f.pool.QueryRow(ctx, `UPDATE members SET role='member' WHERE user_id=$1 AND organization_id=$2 RETURNING id`, f.uid, f.orgID).Scan(new(int64)); err != nil {
		t.Fatal(err)
	}
	if out, failed := call("krill_set_app_source", `{"app":"9223372036854775807",`+patch[1:]); !failed || !strings.HasPrefix(out, "unauthorized:") {
		t.Fatalf("open session after demotion: %s", out)
	}
}

func TestSourcesGrantAfterGatewayFence(t *testing.T) {
	for _, method := range []string{"POST", "PUT"} {
		t.Run(method, func(t *testing.T) {
			f := runtimeServer(t)
			e := &linkEnv{h: f.Config.Handler}
			f.svc.SetDomainWriteLock(func(ctx context.Context) (func(), error) {
				_, err := f.pool.Exec(ctx, `UPDATE api_tokens SET expires_at = clock_timestamp() WHERE org_id=$1 AND level='operator'`, f.orgID)
				return func() {}, err
			})
			path := "/environments/9223372036854775807/git-apps"
			body := `{"name":"absent","git_url":"https://git.example.test/repo","git_branch":"main","dockerfile_path":"Dockerfile","port":8080,"domain":"absent.example.test","confirm":true}`
			if method == "PUT" {
				path = "/apps/9223372036854775807/source"
				body = fmt.Sprintf(`{"image":"nginx","tag":"next","source_type":"image","expected_revision":%q,"confirm":true}`, strings.Repeat("a", 64))
			}
			if w := linkREST(e, f.operator, method, path, body); w.Code != 403 {
				t.Fatalf("expired grant inspected target: HTTP %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestSourcesReservationAndPolicy(t *testing.T) {
	f := lifecycleServer(t, noopEngine{}, noopBuilder{}, true)
	ctx := t.Context()
	if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: f.uid, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	op := issueAPIToken(t, f.q, f.uid, f.orgID, api.LevelOperator)
	provision := issueAPIToken(t, f.q, f.uid, f.orgID, api.LevelProvision)
	e := &linkEnv{h: f.Config.Handler}
	app, err := f.q.GetApplication(ctx, f.id)
	if err != nil {
		t.Fatal(err)
	}
	create := "/environments/" + i64(app.EnvironmentID) + "/git-apps"
	body := fmt.Sprintf(`{"name":"new-git","git_url":"https://git.example.test/repo","git_branch":"main","dockerfile_path":"Dockerfile","port":8080,"domain":%q,"confirm":true}`, app.Domain)
	if w := linkREST(e, provision, "POST", create, body); w.Code != 403 {
		t.Fatalf("provision token: HTTP %d", w.Code)
	}
	if w := linkREST(e, op, "POST", create, body); w.Code != 409 {
		t.Fatalf("existing primary host was not reserved: HTTP %d", w.Code)
	}
	if rows, err := f.q.ListApplicationsByEnvironment(ctx, app.EnvironmentID); err != nil || len(rows) != 1 {
		t.Fatalf("refused create left app: %d %v", len(rows), err)
	}
	body = strings.Replace(body, app.Domain, "new-git.example.test", 1)
	type receipt struct {
		ID      int64
		Created bool
	}
	results := make(chan receipt, 2)
	for range 2 {
		go func() {
			var r receipt
			w := linkREST(e, op, "POST", create, body)
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &r) != nil {
				t.Errorf("concurrent create: HTTP %d %s", w.Code, w.Body.String())
			}
			results <- r
		}()
	}
	a, b := <-results, <-results
	if a.ID == 0 || a.ID != b.ID || a.Created == b.Created {
		t.Fatalf("concurrent create receipts: %+v %+v", a, b)
	}
	other, err := org.NewService(f.q).CreateOrg(ctx, f.uid, "Foreign")
	if err != nil {
		t.Fatal(err)
	}
	foreign := issueAPIToken(t, f.q, f.uid, other.ID, api.LevelOperator)
	if w := linkREST(e, foreign, "POST", create, body); w.Code != 404 {
		t.Fatalf("foreign environment: HTTP %d", w.Code)
	}
	path := "/apps/" + i64(f.id) + "/source"
	revision := func() string {
		t.Helper()
		w := linkREST(e, op, "GET", path, "")
		var v struct{ Revision string }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &v) != nil || len(v.Revision) != 64 {
			t.Fatalf("source read: HTTP %d", w.Code)
		}
		return v.Revision
	}
	save := func(token, image, tag string, status int) {
		t.Helper()
		payload := fmt.Sprintf(`{"source_type":"image","image":%q,"tag":%q,"expected_revision":%q,"confirm":true}`, image, tag, revision())
		if w := linkREST(e, token, "PUT", path, payload); w.Code != status {
			t.Fatalf("image save: HTTP %d, want %d: %s", w.Code, status, w.Body.String())
		}
	}
	save(foreign, "registry.example.test/team/news", "v2", 404)
	save(provision, "registry.example.test/team/news", "v2", 403)
	if _, err := f.dep.EnqueueErr(f.id, "manual"); err != nil {
		t.Fatal(err)
	}
	save(op, "registry.example.test/team/news", "v2", 409)
	if w := postForm(t, e.h, f.ui+"/stop", f.cookie, nil); !flashHas(w, "flash.ok.stop_cancelled_deploy") {
		t.Fatal("queued deployment was not cancelled")
	}
	save(op, "registry.example.test/team/news", "v2", 200)
	reg, err := f.q.CreateRegistry(ctx, db.CreateRegistryParams{OrganizationID: f.orgID, Name: "fixture", RegistryUrl: "https://registry.example.test", Username: "fixture", Password: "write-canary"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.q.SetApplicationRegistry(ctx, db.SetApplicationRegistryParams{ID: f.id, RegistryID: &reg.ID}); err != nil {
		t.Fatal(err)
	}
	save(op, "other.example.test/team/news", "v3", 409)
	save(op, "registry.example.test/team/other", "v3", 409)
	locked, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer locked.Rollback(ctx)
	if _, err := locked.Exec(ctx, `SELECT id FROM registries WHERE id=$1 FOR UPDATE`, reg.ID); err != nil {
		t.Fatal(err)
	}
	save(op, "registry.example.test/team/news", "v3", 409)
	if err := locked.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	save(op, "registry.example.test/team/news", "v3", 200)
	if err := f.q.SetApplicationAutoDeploy(ctx, db.SetApplicationAutoDeployParams{ID: f.id, AutoDeploy: true}); err != nil {
		t.Fatal(err)
	}
	save(op, "registry.example.test/team/news", "v4", 409)
	if err := f.q.SetDomainViaRelayByHost(ctx, db.SetDomainViaRelayByHostParams{Host: app.Domain, ViaRelay: true}); err != nil {
		t.Fatal(err)
	}
	save(op, "registry.example.test/team/news", "v4", 423)
	end, err := f.q.GetApplication(ctx, f.id)
	if err != nil || end.Tag != "v3" || end.Image != "registry.example.test/team/news" || end.RegistryID == nil || *end.RegistryID != reg.ID {
		t.Fatal("refused write changed a persisted coordinate or binding", err)
	}
}
