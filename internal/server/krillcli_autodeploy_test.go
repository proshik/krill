package server_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/server"
)

type autoDeployState struct {
	ID                   int64  `json:"app_id"`
	Kind                 string `json:"kind"`
	Enabled              bool   `json:"enabled"`
	CredentialConfigured bool   `json:"credential_configured"`
	Revision             string `json:"revision"`
	Changed              bool   `json:"changed"`
}

func TestAutoDeployStockWire(t *testing.T) {
	f := lifecycleServer(t, noopEngine{}, noopBuilder{}, true)
	ctx := t.Context()
	if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: f.uid, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	op := issueAPIToken(t, f.q, f.uid, f.orgID, api.LevelOperator)
	read := issueAPIToken(t, f.q, f.uid, f.orgID, api.LevelRead)
	provision := issueAPIToken(t, f.q, f.uid, f.orgID, api.LevelProvision)
	e := &linkEnv{h: f.Config.Handler}
	path := "/apps/" + i64(f.id) + "/autodeploy"
	status := func() autoDeployState {
		t.Helper()
		var got autoDeployState
		w := linkREST(e, read, http.MethodGet, path, "")
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != f.id || got.Kind != "ci_deploy_hook" || len(got.Revision) != 64 {
			t.Fatalf("expected safe status: HTTP %d", w.Code)
		}
		return got
	}
	for _, token := range []string{read, f.write, provision} {
		if w := linkREST(e, token, http.MethodPut, "/apps/9223372036854775807/autodeploy", "not JSON"); w.Code != http.StatusForbidden {
			t.Errorf("low privilege inspected target or body: HTTP %d", w.Code)
		}
	}
	before := status()
	toggle := func(rev string, enabled bool) string {
		return fmt.Sprintf(`{"kind":"ci_deploy_hook","enabled":%t,"expected_revision":%q,"confirm":true}`, enabled, rev)
	}
	if before.Enabled || before.CredentialConfigured {
		t.Fatal("unexpected credential")
	}
	if w := linkREST(e, op, http.MethodPut, path, toggle(before.Revision, true)); w.Code != http.StatusConflict {
		t.Fatalf("enabled without a credential: HTTP %d", w.Code)
	}
	value := strings.Repeat("5b", 32)
	first := fmt.Sprintf(`{"kind":"ci_deploy_hook","expected_revision":%q,"confirm":true,"secure_channel_ready":true,"secret":%q}`, before.Revision, value)
	if w := linkREST(e, op, http.MethodPut, path+"-secret", first); w.Code != http.StatusForbidden {
		t.Fatalf("organization admin was allowed to install a credential: HTTP %d", w.Code)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE members SET role='owner' WHERE user_id=$1 AND organization_id=$2`, f.uid, f.orgID); err != nil {
		t.Fatal(err)
	}
	assertRoleRevokedPAT(t, e, op, nil)
	op = issueAPIToken(t, f.q, f.uid, f.orgID, api.LevelOperator)
	if w := linkREST(e, op, http.MethodPut, path+"-secret", first); w.Code != http.StatusConflict || strings.Contains(w.Body.String(), value) {
		t.Fatalf("cleartext HTTP write was not safely refused: HTTP %d", w.Code)
	}
	tls := httptest.NewTLSServer(f.Config.Handler)
	t.Cleanup(tls.Close)
	install := func(want int, raw string) autoDeployState {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, http.MethodPut, tls.URL+"/api/v1"+path+"-secret", strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+op)
		r.Header.Set("Content-Type", "application/json")
		res, err := tls.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != want || bytes.Contains(body, []byte(value)) {
			t.Fatalf("credential write: HTTP %d, expected %d, without secret", res.StatusCode, want)
		}
		var got autoDeployState
		if want == http.StatusOK && json.Unmarshal(body, &got) != nil {
			t.Fatal("expected safe credential receipt")
		}
		return got
	}
	install(http.StatusConflict, first)
	tls.Close()
	secret.Init("isolated-auto-deploy-fixture-key")
	t.Cleanup(func() { secret.Init("") })
	tls = httptest.NewTLSServer(f.Config.Handler)
	t.Cleanup(tls.Close)
	install(http.StatusConflict, strings.Replace(first, `"secure_channel_ready":true`, `"secure_channel_ready":false`, 1))
	if status() != before {
		t.Fatal("an unprotected credential write changed the application")
	}
	installed := install(http.StatusOK, first)
	if installed.Enabled || !installed.Changed || !installed.CredentialConfigured || installed.Revision == before.Revision {
		t.Fatal("first write did not preserve disabled state or advance revision")
	}
	install(http.StatusConflict, first)
	install(http.StatusConflict, strings.Replace(first, before.Revision, installed.Revision, 1))
	a, err := f.q.GetApplication(ctx, f.id)
	if err != nil || a.WebhookSecret == value || !strings.HasPrefix(a.WebhookSecret, "enc:v1:") {
		t.Fatal("credential not stored encrypted")
	}
	if w := linkREST(e, op, http.MethodPut, path, toggle(installed.Revision, true)); w.Code != http.StatusOK {
		t.Fatalf("enable: HTTP %d", w.Code)
	}
	active := status()
	if !active.Enabled || active.Revision == installed.Revision {
		t.Fatal("enable did not advance state")
	}
	if w := linkREST(e, op, http.MethodPut, path, toggle(active.Revision, true)); w.Code != http.StatusOK || status() != active {
		t.Fatal("no-op changed the revision")
	}
	call := linkMCP(t, e, op)
	args := fmt.Sprintf(`{"app":%q}`, i64(f.id))
	var viaMCP, viaCLI autoDeployState
	if out, failed := call("krill_app_autodeploy", args); failed || json.Unmarshal([]byte(out), &viaMCP) != nil || viaMCP != active {
		t.Fatal("MCP status differs from REST")
	}
	run := buildCLI(t, t.TempDir())
	if raw := run(t, f.URL, read, "", 0, "autodeploy", i64(f.id)); json.Unmarshal(raw, &viaCLI) != nil || viaCLI != active {
		t.Fatal("CLI status differs from REST")
	}
	if raw := run(t, f.URL, op, toggle(active.Revision, true), 0, "set-autodeploy", i64(f.id)); json.Unmarshal(raw, &viaCLI) != nil || viaCLI != active {
		t.Fatal("CLI no-op disagrees with REST")
	}
	if out, failed := call("krill_set_app_autodeploy", fmt.Sprintf(`{"app":%q,%s`, i64(f.id), toggle(active.Revision, true)[1:])); failed || json.Unmarshal([]byte(out), &viaMCP) != nil || viaMCP != active {
		t.Fatal("MCP no-op disagrees with REST")
	}
	denied := func(prefix string) {
		t.Helper()
		if out, failed := call("krill_set_app_autodeploy", fmt.Sprintf(`{"app":"9223372036854775807",%s`, toggle(active.Revision, false)[1:])); !failed || !strings.HasPrefix(out, prefix) {
			t.Fatal("open MCP session retained mutation rights")
		}
	}
	if _, err := f.pool.Exec(ctx, `UPDATE members SET role='member' WHERE user_id=$1 AND organization_id=$2`, f.uid, f.orgID); err != nil {
		t.Fatal(err)
	}
	denied("unauthorized:")
	if _, err := f.pool.Exec(ctx, `UPDATE members SET role='owner' WHERE user_id=$1 AND organization_id=$2`, f.uid, f.orgID); err != nil {
		t.Fatal(err)
	}
	assertRoleRevokedPAT(t, e, op, call)
	op = issueAPIToken(t, f.q, f.uid, f.orgID, api.LevelOperator)
	call = linkMCP(t, e, op)
	if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: f.uid, IsAdmin: false}); err != nil {
		t.Fatal(err)
	}
	denied("forbidden:")
}

type autoDeployTokenWait struct {
	*db.Queries
	entered chan struct{}
	resume  chan struct{}
}

func (q autoDeployTokenWait) TouchAPIToken(ctx context.Context, id int64) error {
	close(q.entered)
	select {
	case <-q.resume:
		return q.Queries.TouchAPIToken(ctx, id)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestAutoDeployReadGrantAfterTokenWait(t *testing.T) {
	f := lifecycleServer(t, noopEngine{}, noopBuilder{}, false)
	roleUser := f.uid
	stock := api.NewService(f.q, nil, f.dep)
	orgs := org.NewService(f.q)
	for _, tc := range []struct{ name, change string }{
		{"membership revoked", `DELETE FROM members WHERE user_id=$1 AND organization_id=$2`},
		{"token expired", `UPDATE api_tokens SET expires_at=clock_timestamp() WHERE user_id=$1 AND org_id=$2 AND level='read'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			token := issueAPIToken(t, f.q, roleUser, f.orgID, api.LevelRead)
			wait := autoDeployTokenWait{Queries: f.q, entered: make(chan struct{}), resume: make(chan struct{})}
			s := server.New(config.Config{AgentAPIEnabled: true}, auth.NewService(f.q), orgs, f.q, f.dep, nil, nil, nil)
			s.SetAPI(api.NewAuthenticator(wait, orgs), stock)
			h := s.Router()
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/apps/"+i64(f.id)+"/autodeploy", nil)
			r.Header.Set("Authorization", "Bearer "+token)
			finished := make(chan int, 1)
			go func() {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				finished <- w.Code
			}()
			select {
			case <-wait.entered:
			case status := <-finished:
				t.Fatalf("did not reach the token wait: HTTP %d", status)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if _, err := f.pool.Exec(ctx, tc.change, roleUser, f.orgID); err != nil {
				t.Fatal(err)
			}
			close(wait.resume)
			status := <-finished
			if tc.name == "membership revoked" {
				if _, err := f.q.CreateMember(ctx, db.CreateMemberParams{OrganizationID: f.orgID, UserID: roleUser, Role: "admin"}); err != nil {
					t.Fatal(err)
				}
			}
			if status != http.StatusForbidden {
				t.Fatalf("status was not refused after token wait: HTTP %d", status)
			}
		})
	}
}

type autoDeployEntropyFailure struct{}

func (autoDeployEntropyFailure) Read([]byte) (int, error) {
	return 0, errors.New("fixture entropy unavailable")
}

func TestAutoDeployCredentialEncryptionFailure(t *testing.T) {
	f := runtimeServer(t)
	secret.Init("isolated-auto-deploy-encryption-test")
	t.Cleanup(func() { secret.Init("") })
	ctx := t.Context()
	old := secret.Enc(strings.Repeat("4b", 32))
	if err := f.q.SetApplicationWebhookSecret(ctx, db.SetApplicationWebhookSecretParams{ID: f.id, WebhookSecret: old}); err != nil {
		t.Fatal(err)
	}
	before, err := api.PanelAutoDeploy(ctx, f.q, f.orgID, f.id)
	if err != nil {
		t.Fatal(err)
	}
	value := strings.Repeat("5c", 32)
	body := fmt.Sprintf(`{"kind":%q,"expected_revision":%q,"confirm":true,"secure_channel_ready":true,"secret":%q}`, before.Kind, before.Revision, value)
	req := httptest.NewRequestWithContext(ctx, http.MethodPut, "/api/v1/apps/"+i64(f.id)+"/autodeploy-secret", strings.NewReader(body))
	req.TLS = &tls.ConnectionState{}
	req.Header.Set("Authorization", "Bearer "+f.operator)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	func() {
		original := rand.Reader
		rand.Reader = autoDeployEntropyFailure{}
		defer func() { rand.Reader = original }()
		f.Config.Handler.ServeHTTP(resp, req)
	}()
	if resp.Code != http.StatusServiceUnavailable || strings.Contains(resp.Body.String(), value) || strings.Contains(resp.Body.String(), "fixture entropy") {
		t.Fatalf("expected a safe encryption refusal: HTTP %d", resp.Code)
	}
	after, err := api.PanelAutoDeploy(ctx, f.q, f.orgID, f.id)
	if err != nil || after != before {
		t.Fatal("failed encryption changed auto-deploy state")
	}
	app, err := f.q.GetApplication(ctx, f.id)
	if err != nil || app.WebhookSecret != old {
		t.Fatal("failed encryption replaced the stored credential")
	}
}

func TestAutoDeployRestrictionAndGrantAfterFence(t *testing.T) {
	f := runtimeServer(t)
	stock := &linkEnv{h: f.Config.Handler}
	path := "/apps/" + i64(f.id) + "/autodeploy"
	state, err := api.PanelAutoDeploy(t.Context(), f.q, f.orgID, f.id)
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"kind":%q,"enabled":false,"expected_revision":%q,"confirm":true}`, state.Kind, state.Revision)
	for _, invalid := range []string{
		strings.Replace(body, `"enabled":false,`, "", 1),
		strings.Replace(body, `"enabled":false`, `"enabled":null`, 1),
		strings.Replace(body, `"enabled":false`, `"Enabled":false`, 1),
		body[:len(body)-1] + `,"enabl\u0065d":false}`,
		body + `{}`,
		body[:len(body)-1] + `,"secret":"fixture-marker"}`,
	} {
		w := linkREST(stock, f.operator, http.MethodPut, path, invalid)
		if w.Code != 400 || strings.Contains(w.Body.String(), "fixture-marker") {
			t.Fatalf("strict request refused incorrectly: HTTP %d", w.Code)
		}
	}
	foreign := seedTwoOrgs(t, f.q, org.NewService(f.q))
	if w := linkREST(stock, f.operator, http.MethodPut, "/apps/"+foreign.appID+"/autodeploy", body); w.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant write: HTTP %d", w.Code)
	}
	for name, handler := range map[string]http.Handler{
		"fixed":       server.InstalledIngressHTTP(f.pool, nil, &server.ClientIngressBackends{}, panel.Tokens{}, api.NewService(f.q, nil, nil)),
		"return-only": server.IngressReturnHTTP(f.pool, config.Config{AgentAPIEnabled: true}, api.NewService(f.q, nil, nil)),
	} {
		restricted := &linkEnv{h: handler}
		for _, tc := range []struct {
			method, path string
			want         int
		}{
			{http.MethodGet, path, 404}, {http.MethodPut, path, 423}, {http.MethodPut, path + "-secret", 423},
		} {
			if w := linkREST(restricted, f.operator, tc.method, tc.path, body); w.Code != tc.want {
				t.Fatalf("%s route: HTTP %d, want %d", name, w.Code, tc.want)
			}
		}
		if name == "fixed" {
			call := linkMCP(t, restricted, f.operator)
			if out, failed := call("krill_app_autodeploy", fmt.Sprintf(`{"app":%q}`, i64(f.id))); !failed || !strings.HasPrefix(out, "ingress_gateway_locked:") {
				t.Fatal("restricted MCP exposed auto-deploy read")
			}
		}
	}
	f.svc.SetDomainWriteLock(func(ctx context.Context) (func(), error) {
		_, err := f.pool.Exec(ctx, `UPDATE api_tokens SET expires_at=clock_timestamp() WHERE org_id=$1 AND level='operator'`, f.orgID)
		return func() {}, err
	})
	if w := linkREST(stock, f.operator, http.MethodPut, "/apps/9223372036854775807/autodeploy", body); w.Code != http.StatusForbidden {
		t.Fatalf("expired writer inspected target after fence: HTTP %d", w.Code)
	}
	after, err := api.PanelAutoDeploy(t.Context(), f.q, f.orgID, f.id)
	if err != nil || after != state {
		t.Fatal("refused requests changed auto-deploy state")
	}
}
