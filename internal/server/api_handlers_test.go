package server_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/server"
)

// TestSplitAppRef pins the one genuinely ambiguous piece of the REST adapter:
// how the wildcard remainder of /api/v1/apps/* splits into an application
// reference (numeric id or "project/environment/app" path, itself possibly
// containing slashes) and an optional trailing verb.
func TestSplitAppRef(t *testing.T) {
	cases := []struct{ in, wantRef, wantVerb string }{
		// The brief's five baseline cases.
		{"17", "17", ""},
		{"17/logs", "17", "logs"},
		{"acme/production/bot", "acme/production/bot", ""},
		{"acme/production/bot/deploy", "acme/production/bot", "deploy"},
		{"acme/production/bot/env", "acme/production/bot", "env"},

		// Every other recognized verb, once, so a copy/paste typo in the verb
		// set shows up here rather than only in a handler dispatch test.
		{"acme/production/bot/rebuild", "acme/production/bot", "rebuild"},
		{"acme/production/bot/reload", "acme/production/bot", "reload"},
		{"acme/production/bot/stop", "acme/production/bot", "stop"},
		{"acme/production/placement", "acme/production/placement", ""},
		{"acme/production/placement/placement", "acme/production/placement", "placement"},
		{"acme/production/resources", "acme/production/resources", ""},
		{"acme/production/resources/resources", "acme/production/resources", "resources"},
		{"acme/production/bot/deployments", "acme/production/bot", "deployments"},

		// A bare verb-looking single segment: is "deploy" an app named
		// "deploy", or a verb with no app? Decision: a verb only ever
		// qualifies a PRECEDING reference. With nothing before it, there is
		// nothing to peel off, so the whole segment is the reference. This
		// also keeps the function total instead of returning an empty ref
		// the caller would have to special-case.
		{"deploy", "deploy", ""},
		{"logs", "logs", ""},

		// A numeric id is never mistaken for a verb even though "17" is a
		// single segment too — same rule as above, just spelled with digits.
		{"17/env", "17", "env"},

		// A trailing slash must not change the result: ".../17/logs/" is the
		// same request as ".../17/logs".
		{"17/logs/", "17", "logs"},
		{"acme/production/bot/deploy/", "acme/production/bot", "deploy"},

		// An empty remainder (e.g. a request to "/api/v1/apps/" itself,
		// which chi's wildcard would capture as "") must not panic and must
		// not fabricate a ref out of nothing.
		{"", "", ""},

		// A trailing-slash-only remainder collapses to empty the same way.
		{"/", "", ""},

		// A non-verb last segment leaves the whole thing as the reference,
		// even when it looks deploy-adjacent.
		{"acme/production/deployer", "acme/production/deployer", ""},

		{"acme/production/deploy", "acme/production/deploy", ""},
		{"acme/production/deploy/deploy", "acme/production/deploy", "deploy"},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			ref, verb := server.SplitAppRef(tc.in)
			if ref != tc.wantRef || verb != tc.wantVerb {
				t.Fatalf("SplitAppRef(%q) = (%q,%q), want (%q,%q)", tc.in, ref, verb, tc.wantRef, tc.wantVerb)
			}
		})
	}
}

// twoOrgFixture holds the ids used by TestAPIRoutesRejectForeignOrgToken: an
// application (and one deployment under it) living in org A, plus a token
// scoped to org B — the app must be unreachable through every route.
type twoOrgFixture struct {
	appID        string
	deployID     string
	foreignToken string
}

// seedTwoOrgs creates org A (with a project/environment/app and one
// deployment) and org B (empty), and issues a write-level API token for B's
// owner. The token is deliberately write-level, not read-level: every write
// route (deploy/rebuild/reload/stop/env) gates on write capability BEFORE
// resolving the app (see internal/api's requireWrite-before-resolveApp
// ordering, which exists so a read-only token can't distinguish "forbidden"
// from "not found" and enumerate apps that way). A read-level foreign token
// would 403 on those routes for lacking write rights, not 404 for the app
// being in a different org — which would look like tenancy is enforced
// without actually exercising the check this test exists to catch.
func seedTwoOrgs(t *testing.T, q *db.Queries, orgSvc *org.Service) twoOrgFixture {
	t.Helper()
	ctx := context.Background()

	ownerA := mkUser(t, q, "api-idor-a@k.local")
	orgA, err := orgSvc.CreateOrg(ctx, ownerA, "APIIdorOrgA")
	if err != nil {
		t.Fatalf("create org A: %v", err)
	}
	projA, err := orgSvc.CreateProject(ctx, orgA.ID, "proj-a", "")
	if err != nil {
		t.Fatalf("create project A: %v", err)
	}
	envA, err := orgSvc.CreateEnvironment(ctx, projA.ID, "prod")
	if err != nil {
		t.Fatalf("create environment A: %v", err)
	}
	app, err := q.CreateApplication(ctx, db.CreateApplicationParams{
		EnvironmentID: envA.ID, Name: "bot", Image: "nginx", Tag: "alpine",
		Domain: "api-idor-bot.example.test", Port: 80, SourceType: "image",
		GitUrl: "", GitBranch: "", DockerfilePath: "Dockerfile",
	})
	if err != nil {
		t.Fatalf("create application A: %v", err)
	}
	dep, err := q.CreateDeployment(ctx, db.CreateDeploymentParams{ApplicationID: app.ID, Trigger: "manual"})
	if err != nil {
		t.Fatalf("create deployment A: %v", err)
	}

	ownerB := mkUser(t, q, "api-idor-b@k.local")
	orgB, err := orgSvc.CreateOrg(ctx, ownerB, "APIIdorOrgB")
	if err != nil {
		t.Fatalf("create org B: %v", err)
	}
	token := issueAPIToken(t, q, ownerB, orgB.ID, api.LevelWrite)

	return twoOrgFixture{
		appID:        i64(app.ID),
		deployID:     i64(dep.ID),
		foreignToken: token,
	}
}

// TestAPIRoutesRejectForeignOrgToken walks every one of the twelve REST
// routes with a token scoped to a different org than the one holding
// fx.appID/fx.deployID, and asserts 404 on each. This is the test that would
// catch a handler that forgot to pass the identity through to internal/api,
// or that tried to resolve the app itself instead of letting the service do
// it — either mistake would leak org-A's app/deployment existence (or
// contents) to an org-B token. whoami and the plain apps list are
// deliberately excluded: they carry no app reference to leak through, so
// there is nothing cross-tenant to assert here.
func TestAPIRoutesRejectForeignOrgToken(t *testing.T) {
	h, q, orgSvc, _ := newDeployServer(t)
	fx := seedTwoOrgs(t, q, orgSvc)

	routes := []struct{ method, path string }{
		{http.MethodGet, "/api/v1/apps/" + fx.appID},
		{http.MethodGet, "/api/v1/apps/" + fx.appID + "/logs"},
		{http.MethodGet, "/api/v1/apps/" + fx.appID + "/env"},
		{http.MethodGet, "/api/v1/apps/" + fx.appID + "/deployments"},
		{http.MethodGet, "/api/v1/deployments/" + fx.deployID},
		{http.MethodPost, "/api/v1/apps/" + fx.appID + "/deploy"},
		{http.MethodPost, "/api/v1/apps/" + fx.appID + "/rebuild"},
		{http.MethodPost, "/api/v1/apps/" + fx.appID + "/reload"},
		{http.MethodPost, "/api/v1/apps/" + fx.appID + "/stop"},
		{http.MethodPost, "/api/v1/apps/" + fx.appID + "/env"},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			body := `{}`
			if rt.method == http.MethodPost && strings.HasSuffix(rt.path, "/env") {
				body = `{"key":"MODE","value":"test"}`
			}
			req := httptest.NewRequest(rt.method, rt.path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+fx.foreignToken)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("want 404 for cross-org access, got %d: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// apiSuccessFixture holds the ids used by the success-path tests below: one
// organization, one write-level owner token, and one application reachable
// both by numeric id and by its "project/environment/app" path form. It is
// the same-org counterpart to twoOrgFixture — where that fixture proves
// cross-org access is rejected, this one proves same-org access actually
// works and returns the right data, which twoOrgFixture's always-404
// assertions cannot exercise.
type apiSuccessFixture struct {
	orgID   int64
	orgName string
	appID   int64
	path    string // "project/environment/app" form of the same app
	token   string
}

func seedAPISuccessFixture(t *testing.T, q *db.Queries, orgSvc *org.Service) apiSuccessFixture {
	t.Helper()
	ctx := context.Background()

	owner := mkUser(t, q, "api-success@k.local")
	o, err := orgSvc.CreateOrg(ctx, owner, "APISuccessOrg")
	if err != nil {
		t.Fatalf("create org: %v", err)
	}
	proj, err := orgSvc.CreateProject(ctx, o.ID, "proj", "")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	env, err := orgSvc.CreateEnvironment(ctx, proj.ID, "prod")
	if err != nil {
		t.Fatalf("create environment: %v", err)
	}
	app, err := q.CreateApplication(ctx, db.CreateApplicationParams{
		EnvironmentID: env.ID, Name: "bot", Image: "nginx", Tag: "alpine",
		Domain: "api-success-bot.example.test", Port: 80, SourceType: "image",
		GitUrl: "", GitBranch: "", DockerfilePath: "Dockerfile",
	})
	if err != nil {
		t.Fatalf("create application: %v", err)
	}
	// Write-level, owner role: exercises both read and write routes with one
	// token, and CanWrite (Level==write && Role>=admin) is true unconditionally.
	token := issueAPIToken(t, q, owner, o.ID, api.LevelWrite)

	return apiSuccessFixture{
		orgID:   o.ID,
		orgName: o.Name,
		appID:   app.ID,
		path:    proj.Name + "/" + env.Name + "/" + app.Name,
		token:   token,
	}
}

// assertAPIErrorCode decodes an error-shaped response body (writeAPIError's
// {"code","message","request_id"}) and checks its "code" field.
func assertAPIErrorCode(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v (body: %s)", err, rec.Body.String())
	}
	if body.Code != want {
		t.Fatalf("code = %q, want %q (body: %s)", body.Code, want, rec.Body.String())
	}
}

// TestAPIWhoamiReturnsCallerIdentity is the adapter's simplest success path:
// a read that returns a body, and the body's fields actually reflect the
// caller resolved from the token — not just a 200 with an empty object (the
// stub apiWhoami this handler replaced would have passed a weaker version of
// this test).
func TestAPIWhoamiReturnsCallerIdentity(t *testing.T) {
	h, q, orgSvc, _ := newDeployServer(t)
	fx := seedAPISuccessFixture(t, q, orgSvc)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil)
	req.Header.Set("Authorization", "Bearer "+fx.token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	var got api.WhoamiResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v (body: %s)", err, rec.Body.String())
	}
	if got.OrgID != fx.orgID {
		t.Errorf("OrgID = %d, want %d", got.OrgID, fx.orgID)
	}
	if got.OrgName != fx.orgName {
		t.Errorf("OrgName = %q, want %q", got.OrgName, fx.orgName)
	}
	if got.Level != string(api.LevelWrite) {
		t.Errorf("Level = %q, want %q", got.Level, api.LevelWrite)
	}
	if !got.CanWrite {
		t.Error("CanWrite = false, want true for a write-level owner token")
	}
}

// TestAPIListAppsReturnsSeededApp covers the other read shape: a list route,
// and that the seeded app is actually present in it (not just a 200 with an
// empty array, which a handler that never called through to the service
// would also produce).
func TestAPIListAppsReturnsSeededApp(t *testing.T) {
	h, q, orgSvc, _ := newDeployServer(t)
	fx := seedAPISuccessFixture(t, q, orgSvc)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/apps", nil)
	req.Header.Set("Authorization", "Bearer "+fx.token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var apps []api.AppSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &apps); err != nil {
		t.Fatalf("decode: %v (body: %s)", err, rec.Body.String())
	}
	var found *api.AppSummary
	for i := range apps {
		if apps[i].ID == fx.appID {
			found = &apps[i]
		}
	}
	if found == nil {
		t.Fatalf("seeded app %d not present in %+v", fx.appID, apps)
	}
	if found.Path != fx.path {
		t.Errorf("Path = %q, want %q", found.Path, fx.path)
	}
}

// TestAPIAppStatusResolvesNumericAndPathRef is the one that proves
// SplitAppRef's wildcard split works end-to-end over real HTTP, not only in
// the unit table: the same application, fetched by numeric id and by its
// "project/environment/app" path, must both 200 and resolve to the same app.
func TestAPIAppStatusResolvesNumericAndPathRef(t *testing.T) {
	h, q, orgSvc, _ := newDeployServer(t)
	fx := seedAPISuccessFixture(t, q, orgSvc)

	refs := []string{i64(fx.appID), fx.path}
	for _, ref := range refs {
		t.Run(ref, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/apps/"+ref, nil)
			req.Header.Set("Authorization", "Bearer "+fx.token)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("want 200, got %d: %s", rec.Code, rec.Body.String())
			}
			var status api.AppStatus
			if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
				t.Fatalf("decode: %v (body: %s)", err, rec.Body.String())
			}
			if status.ID != fx.appID {
				t.Errorf("ID = %d, want %d", status.ID, fx.appID)
			}
		})
	}
}

// TestAPIAppLogsQueryParams proves tail and level actually reach
// internal/api.AppLogs rather than being parsed and discarded. A malformed
// tail is caught by the handler's own defensive strconv.Atoi before ever
// calling the service; an unrecognized level, by contrast, is only rejected
// because internal/api.parseLevelFilter validates it — the handler has no
// opinion of its own on what a valid level is, so a 400 there is only
// possible if the query parameter genuinely made it through.
func TestAPIAppLogsQueryParams(t *testing.T) {
	h, q, orgSvc, _ := newDeployServer(t)
	fx := seedAPISuccessFixture(t, q, orgSvc)

	call := func(query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/apps/"+i64(fx.appID)+"/logs"+query, nil)
		req.Header.Set("Authorization", "Bearer "+fx.token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	t.Run("valid tail and level succeed", func(t *testing.T) {
		rec := call("?tail=5&level=info")
		if rec.Code != http.StatusOK {
			t.Fatalf("want 200, got %d: %s", rec.Code, rec.Body.String())
		}
		var lines []api.LogLine
		if err := json.Unmarshal(rec.Body.Bytes(), &lines); err != nil {
			t.Fatalf("decode: %v (body: %s)", err, rec.Body.String())
		}
	})

	t.Run("non-numeric tail is invalid at the handler", func(t *testing.T) {
		rec := call("?tail=notanumber")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("want 400, got %d: %s", rec.Code, rec.Body.String())
		}
		assertAPIErrorCode(t, rec, "invalid")
	})

	t.Run("unrecognized level is rejected by the service, proving it reached AppLogs", func(t *testing.T) {
		rec := call("?level=not-a-real-level")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("want 400, got %d: %s", rec.Code, rec.Body.String())
		}
		assertAPIErrorCode(t, rec, "invalid")
	})
}

// TestAPISetEnvPersistsKeyValue proves a POST body actually decodes and
// reaches the store: after the call, the application's stored env_text
// contains the key/value pair sent in the JSON body — not just a 200.
func TestAPISetEnvPersistsKeyValue(t *testing.T) {
	h, q, orgSvc, _ := newDeployServer(t)
	fx := seedAPISuccessFixture(t, q, orgSvc)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/apps/"+i64(fx.appID)+"/env", strings.NewReader(`{"key":"FOO","value":"bar"}`))
	req.Header.Set("Authorization", "Bearer "+fx.token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", rec.Code, rec.Body.String())
	}

	app, err := q.GetApplication(context.Background(), fx.appID)
	if err != nil {
		t.Fatalf("get application: %v", err)
	}
	if !strings.Contains(app.EnvText, "FOO=bar") {
		t.Fatalf("env_text = %q, want it to contain %q", app.EnvText, "FOO=bar")
	}
}

// TestAPISetEnvMalformedBodyIsInvalid proves malformed JSON is rejected as
// api.Invalid (400, code "invalid") rather than reaching the service at all
// or blowing up into a 500.
func TestAPISetEnvMalformedBodyIsInvalid(t *testing.T) {
	h, q, orgSvc, _ := newDeployServer(t)
	fx := seedAPISuccessFixture(t, q, orgSvc)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/apps/"+i64(fx.appID)+"/env", strings.NewReader(`{"key":`))
	req.Header.Set("Authorization", "Bearer "+fx.token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d: %s", rec.Code, rec.Body.String())
	}
	assertAPIErrorCode(t, rec, "invalid")
}

// TestAPIDeployReturnsDeploymentID proves the write routes' async contract:
// a deploy call returns 200 with a real, non-zero deployment id the caller
// can poll, not just an empty acknowledgement.
func TestAPIDeployReturnsDeploymentID(t *testing.T) {
	h, q, orgSvc, _ := newDeployServer(t)
	fx := seedAPISuccessFixture(t, q, orgSvc)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/apps/"+i64(fx.appID)+"/deploy", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+fx.token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var res api.DeployAccepted
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v (body: %s)", err, rec.Body.String())
	}
	if res.DeploymentID == 0 {
		t.Error("DeploymentID = 0, want non-zero")
	}
	if res.Status != "running" {
		t.Errorf("Status = %q, want %q", res.Status, "running")
	}
}

type writeLog struct {
	sync.Mutex
	buf bytes.Buffer
}

func (l *writeLog) Write(p []byte) (int, error) {
	l.Lock()
	defer l.Unlock()
	return l.buf.Write(p)
}

type appWriteEngine struct {
	appDeployAPIEngine
	restarts, scales atomic.Int32
}

func (e *appWriteEngine) ServiceRestart(context.Context, string) error {
	e.restarts.Add(1)
	return errors.New("engine diagnostic: write-canary")
}

func (e *appWriteEngine) ServiceScale(context.Context, string, uint64) error {
	e.scales.Add(1)
	return nil
}

func TestPanelReloadFailureAudit(t *testing.T) {
	for stage, engine := range map[string]docker.Engine{
		"state":   &reloadEngine{readErr: errors.New("write-canary")},
		"restart": &appWriteEngine{},
	} {
		t.Run(stage, func(t *testing.T) {
			f := lifecycleServer(t, engine, noopBuilder{}, false)
			var logs writeLog
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(old)
			w := postForm(t, f.Config.Handler, f.ui+"/reload", f.cookie, nil)
			logs.Lock()
			defer logs.Unlock()
			log := logs.buf.String()
			if !hasErrFlash(w) || !strings.Contains(log, "stage="+stage) || strings.Contains(log, "write-canary") {
				t.Fatal("missing reload failure stage or leaked engine diagnostics")
			}
		})
	}
}

func TestAppWriteBodies(t *testing.T) {
	eng := &appWriteEngine{}
	f := placementServer(t, eng)
	ctx := t.Context()
	ref := i64(f.id)
	path := "/api/v1/apps/" + ref + "/"
	const initial = "# keep\nMODE=old\nOTHER=1"
	if err := f.q.UpdateApplicationEnvClassified(ctx, db.UpdateApplicationEnvClassifiedParams{ID: f.id, EnvText: initial, EnvPublicKeys: []string{"MODE"}}); err != nil {
		t.Fatal(err)
	}
	before := f.revision(t)
	var logs writeLog
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	defer func() {
		logs.Lock()
		defer logs.Unlock()
		if logs.buf.Len() == 0 || strings.Contains(logs.buf.String(), "write-canary") {
			t.Error("missing logs or sensitive data in diagnostics/audit")
		}
	}()

	post := func(route, token, sid, body string, want int) (string, http.Header) {
		t.Helper()
		requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(requestCtx, "POST", f.URL+route, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header = mcpRequest(route, "", token, sid).Header
		res, err := f.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil || bytes.Contains(raw, []byte("write-canary")) || bytes.Contains(raw, []byte("KEY_CANARY")) {
			t.Fatalf("%s: unsafe or unreadable response", route)
		}
		if res.StatusCode != want {
			t.Errorf("%s: HTTP %d, want %d", route, res.StatusCode, want)
		}
		return string(raw), res.Header
	}
	_, header := post("/mcp", f.operator, "", mcpInitializeBody, 200)
	sid := header.Get("Mcp-Session-Id")
	if sid == "" {
		t.Fatal("missing session")
	}
	defer func() {
		r := mcpRequest("/mcp", "", f.operator, sid)
		r.Method = "DELETE"
		f.Config.Handler.ServeHTTP(httptest.NewRecorder(), r)
	}()
	call := func(tool, args, want string) {
		t.Helper()
		raw, _ := post("/mcp", f.operator, sid, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"krill_`+tool+`","arguments":`+args+`}}`, 200)
		var env struct{ Result mcpToolResult }
		if json.Unmarshal([]byte(raw), &env) != nil || len(env.Result.Content) != 1 || env.Result.IsError != (want != "") || !strings.HasPrefix(env.Result.Content[0].Text, want) {
			t.Errorf("%s: expected tool result with prefix %q", tool, want)
		}
	}
	invalid := func(verb, body string) {
		t.Helper()
		raw, _ := post(path+verb, f.write, "", body, 400)
		var out struct{ Code string }
		if json.Unmarshal([]byte(raw), &out) != nil || out.Code != "invalid" {
			t.Errorf("%s: expected invalid", verb)
		}
	}
	app := `"app":"` + ref + `"`
	for i, tc := range []struct{ verb, tool, fields string }{
		{"env", "set_env", `"key":"MODE"`},
		{"env", "set_env", `"value":"write-canary"`},
		{"env", "set_env", `"key":"MODE","remove":"true"`},
		{"env", "set_env", `"key":"MODE","remove":false`},
		{"env", "set_env", `"key":"MODE","remove":true,"value":""`},
		{"env", "set_env", `"key":"MODE","value":null`},
		{"env", "set_env", `"key":"MODE","value":"write-canary","remove":null`},
		{"env", "set_env", `"key":"MODE","Value":"write-canary"`},
		{"env", "set_env", `"key":"MODE","vaule":"write-canary"`},
		{"env", "set_env", `"key":"MODE","value":{"write-canary":true}`},
		{"env", "set_env", `"key":"MODE","value":"write-canary","val\u0075e":"x"`},
		{"env", "set_env", `"key":"MODE","value":"write-canary\ud800"`},
		{"env", "set_env", `"key":"MODE","value":"write-canary` + "\xff" + `"`},
		{"env", "set_env", `"key":"write-canary","value":"x"`},
		{"env", "set_env", `"key":"MODE","value":"write-canary\n"`},
		{"env", "set_env", `"key":"KEY_CANARY","value":"a\rb"`},
		{"env", "set_env", `"key":"MODE","value":"write-canary\u0000"`},
		{"deploy", "deploy", `"tag":null`},
		{"deploy", "deploy", `"tag":"write-canary bad"`},
		{"deploy", "deploy", `"tag":"first","tag":"write-canary"`},
		{"deploy", "deploy", `"Tag":"write-canary"`},
		{"rebuild", "rebuild", `"tag":"write-canary"`},
		{"reload", "reload", `"force":false`},
		{"stop", "stop", `"unexpected":"write-canary"`},
		{"apply-settings", "apply_settings", `"expected_latest_deployment_id":0,"extra":"write-canary"`},
		{"apply-settings", "apply_settings", `"expected_latest_deployment_id":null`},
		{"apply-settings", "apply_settings", `"expected_latest_deployment_id":1.5`},
		{"apply-settings", "apply_settings", `"expected_latest_deployment_id":1e0`},
		{"rollback", "rollback", `"expected_latest_deployment_id":0`},
		{"rollback", "rollback", `"source_deployment_id":1`},
		{"apply-settings", "apply_settings", `"expected_latest_deployment_id":-1`},
		{"rollback", "rollback", `"expected_latest_deployment_id":0,"source_deployment_id":9223372036854775808`},
		{"rollback", "rollback", `"expected_latest_deployment_id":0,"source_deployment_id":1,"source_deployment_id":2`},
		{"rollback", "rollback", `"expected_latest_deployment_id":0,"source_deployment_id":"1"`},
		{"rollback", "rollback", `"expected_latest_deployment_id":0,"source_deployment_id":0`},
	} {
		t.Logf("%s case %d", tc.verb, i)
		invalid(tc.verb, `{`+tc.fields+`}`)
		call(tc.tool, `{`+app+`,`+tc.fields+`}`, "invalid:")
	}
	for _, body := range []string{"null", "[]", " ", `{` + app + `}`, `{} {}`, `{}garbage`, `{}` + strings.Repeat(" ", 64<<10)} {
		invalid("deploy", body)
	}
	invalid("env", `{"key":"MODE","value":"write-canary"}[]`)
	invalid("apply-settings", `{"expected_latest_deployment_id":0}null`)
	for _, args := range []string{`{}`, `null`, `[]`, `{"App":"1"}`, `{` + app + `,"\u0061pp":"1"}`, `{` + app + strings.Repeat(" ", 64<<10) + `}`} {
		call("stop", args, "invalid:")
	}
	bad := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"krill_set_env","_meta":false,"arguments":{"value":"write-canary"}}}`
	// A second value inside arguments breaks the RPC frame before tool dispatch.
	post("/mcp", f.operator, sid, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"krill_set_env","arguments":{`+app+`,"key":"MODE","value":"write-canary"}{}}}`, 400)
	valid := `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"krill_set_env","arguments":{` + app + `,"key":"MODE","value":"write-canary"}}}`
	for _, body := range []string{valid + `{}`, `[` + valid + `] null`, valid + `garbage`} {
		if raw, _ := post("/mcp", f.operator, sid, body, 400); raw != "malformed payload\n" {
			t.Error("expected redacted malformed frame response")
		}
	}
	post("/mcp", f.write, sid, valid+`{}`, 403)
	const frameLimit = 4 << 20
	post("/mcp", f.operator, sid, valid+strings.Repeat(" ", frameLimit+1-len(valid)), 413)
	large := strings.Replace(mcpWhoamiBody, `"arguments":{}`, `"arguments":{`+strings.Repeat(" ", frameLimit-len(mcpWhoamiBody))+`}`, 1)
	raw, _ := post("/mcp/sub", f.operator, sid, large, 200)
	var who struct{ Result mcpToolResult }
	if json.Unmarshal([]byte(raw), &who) != nil || who.Result.IsError || len(who.Result.Content) != 1 {
		t.Error("valid tool call at the MCP body limit failed")
	}
	raw, _ = post("/mcp", f.operator, sid, bad, 200)
	if !strings.Contains(raw, `"error"`) {
		t.Error("missing RPC error")
	}
	raw, _ = post("/mcp", f.operator, sid, `[`+mcpWhoamiBody+`,`+bad+`]`+"\r\n", 200)
	var replies []mcpRPCEnvelope
	if json.Unmarshal([]byte(raw), &replies) != nil || len(replies) != 2 || !strings.Contains(raw, `"result"`) || !strings.Contains(raw, "invalid MCP parameters") {
		t.Error("missing result or redacted error in legacy JSON batch")
	}
	batch := `[{"jsonrpc":"2.0","id":4,"method":"subscriptions/listen","params":{"_meta":false}},` + bad + `,{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"krill_set_env","arguments":{` + app + `,"key":"MODE","value":["write-canary"]}}}]`
	raw, header = post("/mcp", f.operator, sid, batch, 200)
	if header.Get("Content-Type") != "text/event-stream" || !strings.Contains(raw, `"id":3`) || !strings.Contains(raw, "invalid:") {
		t.Error("missing SSE errors")
	}
	a, err := f.q.GetApplication(ctx, f.id)
	if err != nil || a.EnvText != initial || a.Tag != "alpine" || f.revision(t) != before || eng.updates.Load()+eng.restarts.Load()+eng.scales.Load() != 0 {
		t.Fatal("invalid write reached the engine or changed the app")
	}
	call("set_env", `{`+app+`,"key":"MODE","value":"write-canary café \ud834\udd1e \\ud800"}`, "")
	if a, err := f.q.GetApplication(ctx, f.id); err != nil || a.EnvText != "# keep\nMODE=write-canary café \U0001D11E \\ud800\nOTHER=1" {
		t.Fatal("valid Unicode or literal escape did not survive the edit")
	}
	post(path+"env", f.write, "", `{"key":"MODE","value":"write-canary"}`, 200)
	call("set_env", `{`+app+`,"key":"MODE","value":"","remove":false}`, "")
	a, err = f.q.GetApplication(ctx, f.id)
	if err != nil || a.EnvText != "# keep\nMODE=\nOTHER=1" || len(a.EnvPublicKeys) != 1 || a.EnvPublicKeys[0] != "MODE" {
		t.Fatal("empty literal lost position or classification")
	}
	call("set_env", `{`+app+`,"key":"MODE","remove":true}`, "")
	a, err = f.q.GetApplication(ctx, f.id)
	if err != nil || a.EnvText != "# keep\nOTHER=1" || len(a.EnvPublicKeys) != 0 {
		t.Fatal("removal changed other lines or left stale classification")
	}
	if rows, err := f.q.ListDeploymentsByApplication(ctx, f.id); err != nil || len(rows) != 0 {
		t.Fatal("unexpected deployment")
	}
	post(path+"reload", f.write, "", "", 500)
	call("reload", `{`+app+`}`, "internal error")
	if eng.restarts.Load() != 2 {
		t.Fatal("did not exercise engine failure")
	}
	for _, body := range []string{"", `{}`, `{"tag":""}`} {
		raw, _ := post(path+"deploy", f.write, "", body, 200)
		var out api.DeployAccepted
		if json.Unmarshal([]byte(raw), &out) != nil || out.DeploymentID == 0 {
			t.Fatal("missing deployment receipt")
		}
		waitDeployment(t, f.q, out.DeploymentID, "done")
	}
	post(path+"stop", f.write, "", "", 200)
	if a, err := f.q.GetApplication(ctx, f.id); err != nil || a.Tag != "alpine" || eng.scales.Load() != 1 {
		t.Fatal("untagged Deploy or empty Stop failed")
	}
}

func TestAppWriteBodyGuards(t *testing.T) {
	f := runtimeServer(t)
	read := issueAPIToken(t, f.q, f.uid, f.orgID, api.LevelRead)
	path := "/api/v1/apps/" + i64(f.id) + "/"
	for _, verb := range []string{"env", "deploy", "rebuild", "reload", "stop", "apply-settings", "rollback"} {
		body := strings.NewReader(`{`)
		r := httptest.NewRequest("POST", path+verb, body)
		r.Header.Set("Authorization", "Bearer "+read)
		w := httptest.NewRecorder()
		f.Config.Handler.ServeHTTP(w, r)
		if w.Code != 403 || body.Len() != 1 {
			t.Errorf("%s: expected refusal before reading body", verb)
		}
	}
	// A complete object but one promised byte still missing. Never apply the prefix.
	const prefix = `{"key":"MODE","value":"wrong"}`
	sid := mcpInit(t, f.Config.Handler, f.write)
	defer func() {
		r := mcpRequest("/mcp", "", f.write, sid)
		r.Method = http.MethodDelete
		f.Config.Handler.ServeHTTP(httptest.NewRecorder(), r)
	}()
	frame := fmt.Sprintf(mcpSetEnvFmt, f.id, "MODE")
	for _, tc := range []struct {
		name, token, body, session string
		truncate                   bool
		status                     int
		limit                      time.Duration
	}{
		{"read-only", read, "", "", false, 403, 3 * time.Second},
		{"truncated", f.write, prefix, "", true, 400, 3 * time.Second},
		{"stalled", f.write, prefix, "", false, 400, 9 * time.Second},
		{"mcp-truncated", f.write, frame, sid, true, 400, 3 * time.Second},
		{"mcp-stalled", f.write, frame, sid, false, 400, 9 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := net.DialTimeout("tcp", f.Listener.Addr().String(), 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err := c.SetDeadline(time.Now().Add(tc.limit)); err != nil {
				t.Fatal(err)
			}
			route := path + "env"
			if tc.session != "" {
				route = "/mcp"
			}
			header := mcpRequest(route, "", tc.token, tc.session).Header
			header.Set("Host", "localhost")
			header.Set("Content-Length", fmt.Sprint(len(tc.body)+1))
			if _, err := fmt.Fprintf(c, "POST %s HTTP/1.1\r\n", route); err != nil {
				t.Fatal(err)
			}
			if err := header.Write(c); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(c, "\r\n"+tc.body); err != nil {
				t.Fatal(err)
			}
			if tc.truncate {
				if err := c.(*net.TCPConn).CloseWrite(); err != nil {
					t.Fatal(err)
				}
			}
			reader := bufio.NewReader(c)
			res, err := http.ReadResponse(reader, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != tc.status {
				t.Fatalf("incomplete body: HTTP %d", res.StatusCode)
			}
			if _, err := io.Copy(io.Discard, res.Body); err != nil {
				t.Fatal(err)
			}
			if _, err := reader.ReadByte(); err != io.EOF {
				t.Fatalf("connection not closed after refusal: %v", err)
			}
		})
	}
	if a, err := f.q.GetApplication(t.Context(), f.id); err != nil || a.EnvText != "" {
		t.Fatal("accepted a partial write")
	}
}

func seedLookalike(t *testing.T, q *db.Queries, orgID, appID int64, slug string) int64 {
	t.Helper()
	ctx := t.Context()
	app, err := q.GetApplication(ctx, appID)
	if err != nil {
		t.Fatal(err)
	}
	env, err := q.GetEnvironment(ctx, app.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	project, err := q.GetProject(ctx, env.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	p, err := q.CreateProject(ctx, db.CreateProjectParams{OrganizationID: orgID, Name: project.Name, Slug: slug})
	if err != nil {
		t.Fatal(err)
	}
	e, err := org.NewService(q).CreateEnvironment(ctx, p.ID, env.Name)
	if err != nil {
		t.Fatal(err)
	}
	a, err := q.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: e.ID, Name: app.Name, Domain: slug + ".example.test", Image: "nginx", SourceType: "image", Tag: "stable", Port: 80})
	if err != nil {
		t.Fatal(err)
	}
	return a.ID
}

func TestAPIAppReferenceBoundary(t *testing.T) {
	f := runtimeServer(t)
	e := &linkEnv{h: f.Config.Handler}
	id := i64(f.id)
	encoded := "%3" + id[:1] + id[1:]
	for _, ref := range []string{encoded, "Proj/production/%77eb/", "Proj/production/web//"} {
		w := linkREST(e, f.write, "GET", "/apps/"+ref, "")
		var status api.AppStatus
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &status) != nil || status.ID != f.id {
			t.Errorf("status %s: HTTP %d, ID %d", ref, w.Code, status.ID)
		}
	}
	if w := linkREST(e, f.write, "POST", "/apps/"+encoded+"/env/", `{"key":"MODE","value":"safe"}`); w.Code != 200 {
		t.Fatalf("escaped ID write: %d", w.Code)
	}
	for _, ref := range []string{"Proj%2Fproduction/web", "Proj/production%2fweb", "Proj/production/web%2F", "Proj//web", "/production/web", "Proj/production/%00", "%ff/e/a", id + "%2Fenv"} {
		for _, method := range []string{"GET", "POST"} {
			path := "/apps/" + ref
			if method == "POST" {
				path += "/env"
			}
			w := linkREST(e, f.write, method, path, `{"key":"MODE","value":"wrong"}`)
			if w.Code != 400 {
				t.Errorf("%s %s: HTTP %d", method, path, w.Code)
				continue
			}
			assertAPIErrorCode(t, w, "invalid")
		}
	}
	if a, err := f.q.GetApplication(t.Context(), f.id); err != nil || a.EnvText != "MODE=safe" {
		t.Fatal("invalid reference changed the draft", err)
	}
}
