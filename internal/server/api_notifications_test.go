package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/server"
)

func notificationREST(h http.Handler, tls bool, token, method, suffix string, in any) *httptest.ResponseRecorder {
	var body string
	if raw, ok := in.(string); ok {
		body = raw
	} else if in != nil {
		b, _ := json.Marshal(in)
		body = string(b)
	}
	scheme := "http"
	if tls {
		scheme = "https"
	}
	r := httptest.NewRequest(method, scheme+"://example.com/api/v1/notifications"+suffix, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Forwarded-Proto", "https")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func notificationJSON[T any](t *testing.T, w *httptest.ResponseRecorder, status int) T {
	t.Helper()
	var out T
	if w.Code != status {
		t.Fatalf("HTTP %d, want %d (%s)", w.Code, status, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func notificationPrepareAPI(t *testing.T, f *notificationFixture, token, kind string, rev int64, chat, bot string) api.NotificationPlan {
	t.Helper()
	return notificationJSON[api.NotificationPlan](t, notificationREST(f.h, true, token, "POST", "/prepare", api.NotificationPrepare{Kind: kind, Revision: rev, ChatID: chat, BotToken: bot}), 200)
}

func notificationMCPTools(t *testing.T, h http.Handler, token string) map[string]bool {
	t.Helper()
	sid := mcpInit(t, h, token)
	t.Cleanup(func() {
		r := mcpRequest("/mcp", "", token, sid)
		r.Method = http.MethodDelete
		h.ServeHTTP(httptest.NewRecorder(), r)
	})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, mcpRequest("/mcp", `{"jsonrpc":"2.0","id":10,"method":"tools/list"}`, token, sid))
	env := decodeMCPEnvelope(t, w)
	var list struct{ Tools []struct{ Name string } }
	if json.Unmarshal(env.Result, &list) != nil {
		t.Fatal("invalid tool list")
	}
	names := map[string]bool{}
	for _, tool := range list.Tools {
		names[tool.Name] = true
	}
	return names
}

func TestNotificationAPIAccessAndMCPLiveRoles(t *testing.T) {
	f := newNotificationFixture(t, true, nil)
	seed := f.seed(t, true)
	var settings api.NotificationSettings
	for _, level := range []api.Level{api.LevelRead, api.LevelWrite, api.LevelProvision, api.LevelOperator} {
		token := issueAPIToken(t, f.q, f.userID, f.orgID, level)
		w := notificationREST(f.h, false, token, "GET", "", nil)
		settings = notificationJSON[api.NotificationSettings](t, w, 200)
		if !settings.Configured || strings.Contains(w.Body.String(), testChatID) || strings.Contains(w.Body.String(), testBotToken) || strings.Contains(w.Body.String(), "threshold") {
			t.Fatal("ordinary result leaked a private field")
		}
		if level != api.LevelOperator {
			for _, check := range []struct{ method, suffix string }{{"PUT", ""}, {"GET", "/infrastructure"}, {"POST", "/prepare"}, {"GET", "/operations/does-not-exist"}} {
				if w = notificationREST(f.h, true, token, check.method, check.suffix, "not JSON"); w.Code != 403 {
					t.Fatalf("%s could cross access boundary: %s = %d", level, check.suffix, w.Code)
				}
			}
		}
	}
	in := api.NotificationSave{Revision: settings.Revision, NotificationPolicy: settings.NotificationPolicy}
	in.DigestTZ = "Mars/Olympus"
	if w := notificationREST(f.h, false, f.operator, "PUT", "", in); w.Code != 400 || f.row(t).Revision != seed.Revision {
		t.Fatal("invalid zone was not refused")
	}
	for _, raw := range []string{`{"revision":0,"revision":1}`, `{"Revision":1}`, `{"revision":null}`, `{} {}`} {
		if w := notificationREST(f.h, true, f.operator, "PUT", "", raw); w.Code != 400 {
			t.Fatalf("malformed JSON: %d", w.Code)
		}
	}
	if w := notificationREST(f.h, false, f.operator, "POST", "/prepare", api.NotificationPrepare{Kind: api.NotificationPair, Revision: seed.Revision, ChatID: testChatID, BotToken: testBotToken}); w.Code != 409 {
		t.Fatal("spoofed forwarding header passed HTTPS gate")
	}
	mcp := linkMCP(t, &linkEnv{h: f.h}, f.operator)
	text, failed := mcp("krill_notifications", "{}")
	var fromMCP api.NotificationSettings
	if failed || json.Unmarshal([]byte(text), &fromMCP) != nil || fromMCP != settings {
		t.Fatalf("ordinary results differ: %s", text)
	}
	tools := notificationMCPTools(t, f.h, f.operator)
	for _, name := range []string{"krill_notification_infrastructure", "krill_send_notification", "krill_notification_receipt"} {
		if tools[name] {
			t.Fatal("MCP exposes a protected operation")
		}
	}
	in.DigestTZ = "UTC"
	in.NotifyDeploySuccess = true
	body, _ := json.Marshal(in)
	if text, failed = mcp("krill_set_notifications", string(body)); failed || f.row(t).Revision != seed.Revision+1 {
		t.Fatalf("MCP ordinary write failed: %s", text)
	}
	if err := f.q.SetUserAdmin(t.Context(), db.SetUserAdminParams{ID: f.userID, IsAdmin: false}); err != nil {
		t.Fatal(err)
	}
	if text, failed = mcp("krill_set_notifications", string(body)); !failed || !strings.Contains(text, "forbidden") {
		t.Fatalf("open session retained instance privilege: %s", text)
	}
	if _, failed = mcp("krill_notifications", "{}"); failed {
		t.Fatal("safe ordinary read requires unnecessary instance flag")
	}
	if _, err := f.pool.Exec(t.Context(), `UPDATE members SET role='member' WHERE user_id=$1 AND organization_id=$2`, f.userID, f.orgID); err != nil {
		t.Fatal(err)
	}
	if text, failed = mcp("krill_notifications", "{}"); !failed || !strings.HasPrefix(text, "unauthorized:") {
		t.Fatalf("open session retained org admin privilege: %s", text)
	}
	if _, err := f.pool.Exec(t.Context(), `DELETE FROM api_tokens WHERE org_id=$1 AND level='operator'`, f.orgID); err != nil {
		t.Fatal(err)
	}
	if w := notificationREST(f.h, true, f.operator, "GET", "", nil); w.Code != 401 {
		t.Fatalf("revoked PAT could still read policy: %d", w.Code)
	}
}

func TestNotificationStockOnly(t *testing.T) {
	f := newNotificationFixture(t, false, nil)
	apiOff := notificationREST(f.h, true, f.operator, "GET", "", nil)
	if apiOff.Code != 404 {
		t.Fatalf("disabled API = %d", apiOff.Code)
	}
	stock := api.NewService(f.q, nil, nil)
	installed := server.InstalledIngressHTTP(f.pool, nil, &server.ClientIngressBackends{}, panel.Tokens{}, stock)
	if w := notificationREST(installed, true, f.operator, "PUT", "", `{}`); w.Code != 423 || !strings.Contains(w.Body.String(), "ingress_gateway_locked") {
		t.Fatalf("fixed ingress write = %d", w.Code)
	}
	if w := notificationREST(installed, true, f.operator, "GET", "", nil); w.Code != 404 {
		t.Fatalf("fixed ingress read = %d", w.Code)
	}
	mcp := linkMCP(t, &linkEnv{h: installed}, f.operator)
	if _, failed := mcp("krill_notifications", "{}"); !failed {
		t.Fatal("fixed MCP allows notification access")
	}
	returned := server.IngressReturnHTTP(f.pool, config.Config{AgentAPIEnabled: true}, api.NewService(f.q, nil, nil))
	if w := notificationREST(returned, true, f.operator, "GET", "", nil); w.Code != 404 {
		t.Fatalf("return-only read = %d", w.Code)
	}
	if notificationMCPTools(t, returned, f.operator)["krill_notifications"] {
		t.Fatal("return-only MCP allows notification access")
	}
}
