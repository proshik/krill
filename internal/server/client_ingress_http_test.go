package server_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"
)

func TestInstalledIngressPanelSessionAndEnvDraft(t *testing.T) {
	const host = "panel.example.test"
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	ctx := t.Context()
	if _, err := panel.EnsureSecret(ctx, q); err != nil {
		t.Fatal(err)
	}
	if err := q.SetPanelDomainPending(ctx, host); err != nil {
		t.Fatal(err)
	}
	orgSvc := org.NewService(q)
	fx := seedAPISuccessFixture(t, q, orgSvc)
	app, err := q.GetApplication(ctx, fx.appID)
	if err != nil {
		t.Fatal(err)
	}
	env, err := q.GetEnvironment(ctx, app.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	memberID := mkUser(t, q, "member@example.test")
	if _, err := q.CreateMember(ctx, db.CreateMemberParams{OrganizationID: fx.orgID, UserID: memberID, Role: "member"}); err != nil {
		t.Fatal(err)
	}
	foreignID := mkUser(t, q, "foreign@example.test")
	foreignOrg, err := orgSvc.CreateOrg(ctx, foreignID, "Foreign")
	if err != nil {
		t.Fatal(err)
	}
	h := server.InstalledIngressHTTP(pool, nil, &server.ClientIngressBackends{}, panel.Tokens{Forwarded: "panel-fixture"}, nil)
	request := func(method, path, body, forwarded, origin string, session *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", origin)
		r.Header.Set(panel.ForwardedHeader, forwarded)
		r.Header.Set("X-Forwarded-Proto", "https")
		if session != nil {
			r.AddCookie(session)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	login := func(email, password, forwarded string) *httptest.ResponseRecorder {
		return request("POST", "/login", url.Values{"email": {email}, "password": {password}}.Encode(), forwarded, "https://"+host, nil)
	}
	if got := login("api-success@k.local", "pw", "wrong"); got.Code != 404 {
		t.Fatalf("untrusted login: %d", got.Code)
	}
	if got := login("api-success@k.local", "wrong", "panel-fixture"); got.Code != 401 {
		t.Fatalf("wrong password: %d", got.Code)
	}
	if got := login("api-success@k.local", strings.Repeat("x", 32<<10), "panel-fixture"); got.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized login: %d", got.Code)
	}
	if got := request("POST", "/login", "email=%ZZ", "panel-fixture", "https://"+host, nil); got.Code != http.StatusBadRequest {
		t.Fatalf("malformed login: %d", got.Code)
	}
	session := func(email string) *http.Cookie {
		t.Helper()
		w := login(email, "pw", "panel-fixture")
		for _, c := range w.Result().Cookies() {
			if w.Code == 303 && c.Name == auth.CookieName && c.Secure && c.HttpOnly {
				return c
			}
		}
		t.Fatalf("no secure session after login: %d", w.Code)
		return nil
	}
	owner, member := session("api-success@k.local"), session("member@example.test")
	project := fmt.Sprintf("/orgs/%d/projects/%d/environments/%d", fx.orgID, env.ProjectID, env.ID)
	appPath := fmt.Sprintf("%s/apps/%d", project, app.ID)
	rev := readDraftRevision(t, request("GET", appPath+"?tab=env", "", "panel-fixture", "", owner))
	if page := request("GET", appPath+"?tab=settings", "", "panel-fixture", "", owner); page.Code != 200 || revisionInput.Match(page.Body.Bytes()) {
		t.Fatal("fixed Advanced must be read-only")
	}
	for _, tc := range []struct {
		method, path, origin string
		cookie               *http.Cookie
		want                 int
	}{
		{"GET", project, "", owner, 200},
		{"GET", strings.Replace(project, fmt.Sprintf("/orgs/%d/", fx.orgID), fmt.Sprintf("/orgs/%d/", foreignOrg.ID), 1), "", owner, 404},
		{"POST", appPath + "/env", "https://untrusted.example.test", owner, 403},
		{"POST", appPath + "/env", "https://" + host, member, 403},
		{"POST", fmt.Sprintf("/orgs/%d/panel-domain", fx.orgID), "https://" + host, owner, 423},
		{"POST", appPath + "/domains", "https://" + host, owner, 423},
		{"POST", appPath + "/advanced", "https://" + host, owner, 423},
		{"POST", appPath + "/env", "https://" + host, owner, 303},
	} {
		w := request(tc.method, tc.path, "env=INGRESS_DRAFT%3Dkept&expected_revision="+rev, "panel-fixture", tc.origin, tc.cookie)
		if w.Code != tc.want {
			t.Errorf("%s %s: status %d, want %d", tc.method, tc.path, w.Code, tc.want)
		}
	}
	if w := request("POST", appPath+"/env", "env=STALE%3Dlost&expected_revision="+rev, "panel-fixture", "https://"+host, owner); !hasErrFlash(w) {
		t.Fatal("fixed accepted stale form")
	}
	if w := request("GET", appPath+"?tab=env", "", "panel-fixture", "", owner); w.Code != 200 || !strings.Contains(w.Body.String(), "INGRESS_DRAFT") {
		t.Fatalf("saved draft not shown on reload: %d", w.Code)
	}
	h = server.InstalledIngressHTTP(pool, nil, &server.ClientIngressBackends{}, panel.Tokens{Forwarded: "panel-fixture"}, api.NewService(q, nil, nil))
	rev = readDraftRevision(t, request("GET", appPath+"?tab=variables", "", "panel-fixture", "", owner))
	call := linkMCP(t, &linkEnv{h: h}, fx.token)
	if _, failed := call("krill_set_env", fmt.Sprintf(`{"app":%q,"key":"NEW","value":"two"}`, fx.path)); failed {
		t.Fatal("fixed MCP edit failed")
	}
	if rec := request("POST", appPath+"/env", "env=OLD%3Done&expected_revision="+rev, "panel-fixture", "https://"+host, owner); !hasErrFlash(rec) {
		t.Fatal("fixed panel accepted a stale draft after MCP")
	}
	if a, err := q.GetApplication(ctx, fx.appID); err != nil || a.EnvText != "INGRESS_DRAFT=kept\nNEW=two" {
		t.Fatal("fixed lost an edit", err)
	}
	h = server.IngressReturnHTTP(pool, config.Config{AgentAPIEnabled: true}, api.NewService(q, nil, nil))
	for _, suffix := range []string{"/env", "/advanced"} {
		if rec := request("POST", appPath+suffix, "expected_revision="+rev, "panel-fixture", "https://"+host, owner); rec.Code != 404 {
			t.Fatalf("return-only %s: %d", suffix, rec.Code)
		}
	}
}

type installedIngressLogFixture struct{ docker.Engine }

func (installedIngressLogFixture) ServiceLogs(context.Context, string, bool, int) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("2026-12-25T00:00:00Z ready from the application\n")), nil
}

func (installedIngressLogFixture) ServiceStates(context.Context, []string) (map[string]docker.ServiceState, error) {
	return nil, nil
}

func (installedIngressLogFixture) ServiceTasks(context.Context, string) ([]docker.TaskPlacement, error) {
	return nil, nil
}

func TestInstalledIngressSingleEnvUsesLockedDraft(t *testing.T) {
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	fx := seedAPISuccessFixture(t, q, org.NewService(q))
	h := server.InstalledIngressHTTP(pool, nil, &server.ClientIngressBackends{}, panel.Tokens{}, api.NewService(q, nil, nil))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if err := q.WithTx(tx).UpdateApplicationEnvClassified(ctx, db.UpdateApplicationEnvClassifiedParams{ID: fx.appID, EnvText: "# keep\nPUBLIC=one", EnvPublicKeys: []string{"PUBLIC"}}); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		done <- linkREST(&linkEnv{h: h}, fx.token, "POST", "/apps/"+fx.path+"/env", `{"key":"NEW","value":"two"}`).Code
	}()
	waitResourceLock(t, ctx, tx)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != 200 {
		t.Fatal(code)
	}
	a, err := q.GetApplication(ctx, fx.appID)
	if err != nil || a.EnvText != "# keep\nPUBLIC=one\nNEW=two" || strings.Join(a.EnvPublicKeys, ",") != "PUBLIC" {
		t.Fatal("single edit lost concurrent draft or classification", err)
	}
}

func TestInstalledIngressAgentDraftAndLockedMutations(t *testing.T) {
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgSvc := org.NewService(q)
	fx := seedAPISuccessFixture(t, q, orgSvc)
	foreign := seedTwoOrgs(t, q, orgSvc).foreignToken
	readID := mkUser(t, q, "agent-reader@example.test")
	member, err := q.CreateMember(t.Context(), db.CreateMemberParams{OrganizationID: fx.orgID, UserID: readID, Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	readToken := issueAPIToken(t, q, readID, fx.orgID, api.LevelRead)
	writeToken := issueAPIToken(t, q, readID, fx.orgID, api.LevelWrite)
	svc := api.NewService(q, installedIngressLogFixture{}, nil)
	calls := 0
	svc.SetIngressDeploy(func(_ context.Context, app db.Application, tag string) (int64, error) {
		calls++
		if app.ID != fx.appID || tag != "next" {
			t.Fatalf("unexpected fixed ingress Deploy: app %d, tag %q", app.ID, tag)
		}
		return 73, nil
	})
	h := server.InstalledIngressHTTP(pool, nil, &server.ClientIngressBackends{}, panel.Tokens{}, svc)
	path := "/api/v1/apps/" + fx.path
	for _, tc := range []struct {
		method, path, body, token string
		status                    int
		code                      string
	}{
		{"GET", path, "", fx.token, 200, ""},
		{"GET", path + "/config", "", fx.token, 200, ""},
		{"GET", path + "/logs", "", fx.token, 200, ""},
		{"GET", path, "", foreign, 404, "not_found"},
		{"POST", path + "/env", `{"key":"DRAFT","value":"rest"}`, readToken, 403, "forbidden"},
		{"POST", path + "/env", `{"key":"DRAFT","value":"rest"}`, fx.token, 200, ""},
		{"POST", path + "/deploy", `{"tag":"next"}`, readToken, 403, "forbidden"},
		{"POST", path + "/deploy", `{"tag":"next"}`, foreign, 404, "not_found"},
		{"POST", path + "/env", `{"key":"DRAFT"}`, fx.token, 400, "invalid"},
		{"POST", path + "/deploy", `{"tag":"next","tag":"next"}`, fx.token, 400, "invalid"},
		{"POST", path + "/deploy", `{"tag":"next"}`, fx.token, 200, ""},
		{"POST", path + "/reload", `{}`, fx.token, 423, "ingress_gateway_locked"},
		{"POST", path + "/stop", `{}`, fx.token, 423, "ingress_gateway_locked"},
		{"POST", path + "/%73top", `{}`, fx.token, 423, "ingress_gateway_locked"},
		{"POST", path + "%2fdeploy", `{"tag":"next"}`, fx.token, 423, "ingress_gateway_locked"},
		{"GET", path + "/%6cink", "", fx.token, 404, ""},
		{"POST", path + "/apply-settings", `{}`, fx.token, 423, "ingress_gateway_locked"},
		{"POST", "/api/v1/state-backup/runs", `{}`, fx.token, 423, "ingress_gateway_locked"},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		r.Header.Set("Authorization", "Bearer "+tc.token)
		r.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("%s %s: status %d, want %d; %s", tc.method, tc.path, w.Code, tc.status, w.Body.String())
		}
		if tc.code != "" {
			assertAPIErrorCode(t, w, tc.code)
		}
		if tc.path == path+"/logs" && !strings.Contains(w.Body.String(), "ready from the application") {
			t.Fatalf("REST logs did not include the application line: %s", w.Body.String())
		}
		if tc.path == path+"/deploy" && tc.status == 200 && !strings.Contains(w.Body.String(), `"deployment_id":73`) {
			t.Fatalf("REST Deploy did not return the accepted ID: %s", w.Body.String())
		}
	}
	if calls != 1 {
		t.Fatalf("fixed ingress Deploy invoked %d times, want one authorized call", calls)
	}
	for _, token := range []string{fx.token, readToken, foreign, writeToken} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, mcpRequest("/mcp", mcpInitializeBody, token, ""))
		sid := w.Header().Get("Mcp-Session-Id")
		if w.Code != 200 || sid == "" {
			t.Fatalf("MCP initialize: %d: %s", w.Code, w.Body.String())
		}
		t.Cleanup(func() {
			r := mcpRequest("/mcp", "", token, sid)
			r.Method = http.MethodDelete
			h.ServeHTTP(httptest.NewRecorder(), r)
		})
		call := func(tool, args string) string {
			t.Helper()
			w := httptest.NewRecorder()
			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, args)
			h.ServeHTTP(w, mcpRequest("/mcp", body, token, sid))
			if w.Code != 200 {
				t.Fatalf("MCP %s: %d: %s", tool, w.Code, w.Body.String())
			}
			return string(decodeMCPEnvelope(t, w).Result)
		}
		if token == fx.token {
			if got := call("krill_set_env", fmt.Sprintf(`{"app":%q,"key":"DRAFT"}`, fx.path)); !strings.Contains(got, "invalid:") {
				t.Error("fixed ingress accepted missing value")
			}
			if got := call("krill_deploy", `{"tag":false}`); !strings.Contains(got, "ingress_gateway_locked:") {
				t.Error("fixed ingress validated a locked tool")
			}
			args := fmt.Sprintf(`{"app":%q,"tag":"next"}`, fx.path)
			if got := call("krill_deploy", args); !strings.Contains(got, "ingress_gateway_locked:") || calls != 1 {
				t.Fatal("fixed ingress Deploy must be REST-only")
			}
			listed := httptest.NewRecorder()
			h.ServeHTTP(listed, mcpRequest("/mcp", `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`, token, sid))
			body := string(decodeMCPEnvelope(t, listed).Result)
			if listed.Code != 200 || !strings.Contains(body, "preserves the running environment") || strings.Contains(body, "call krill_deploy") {
				t.Errorf("MCP tool list has misleading installed env guidance: %s", body)
			}
		}
		ref := fmt.Sprintf(`{"app":%q}`, fx.path)
		for _, tool := range []string{"krill_reload", "krill_stop"} {
			if got := call(tool, ref); !strings.Contains(got, "ingress_gateway_locked:") {
				t.Errorf("MCP %s result: %s", tool, got)
			}
		}
		if token == foreign {
			if got := call("krill_app_status", ref); !strings.Contains(got, "not_found:") {
				t.Errorf("MCP foreign app status: %s", got)
			}
			continue
		}
		if token == writeToken {
			if err := q.UpdateMemberRole(t.Context(), db.UpdateMemberRoleParams{ID: member.ID, Role: "member"}); err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"krill_app_status","arguments":%s}}`, ref)
			if status, _ := mcpCall(t, h, token, sid, body); status != 401 {
				t.Fatalf("fixed ingress retained old PAT: %d", status)
			}
			token = issueAPIToken(t, q, member.UserID, member.OrganizationID, api.LevelWrite)
			sid = mcpInit(t, h, token)
		}
		for tool, want := range map[string]string{
			"krill_app_logs":   "ready from the application",
			"krill_app_config": "nginx",
			"krill_app_status": "bot",
		} {
			if got := call(tool, ref); strings.Contains(got, `"isError":true`) || !strings.Contains(got, want) {
				t.Errorf("MCP %s: %s", tool, got)
			}
		}
		args := fmt.Sprintf(`{"app":%q,"key":"DRAFT","value":"unexpected"}`, fx.path)
		if token == fx.token {
			args = fmt.Sprintf(`{"app":%q,"key":"DRAFT","value":"mcp"}`, fx.path)
		}
		got := call("krill_set_env", args)
		if token != fx.token && !strings.Contains(got, "forbidden:") || token == fx.token && strings.Contains(got, `"isError":true`) {
			t.Errorf("MCP env result: %s", got)
		}
	}
	app, err := q.GetApplication(t.Context(), fx.appID)
	if err != nil || app.EnvText != "DRAFT=mcp" {
		t.Fatalf("MCP draft not persisted: %v", err)
	}
}
