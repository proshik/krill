package server_test

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/web/i18n"
)

// orgIDFromBase parses the org ID from a base URL of the form
// /orgs/{id}/projects/...
func orgIDFromBase(t *testing.T, base string) int64 {
	t.Helper()
	// base looks like /orgs/42/projects/1/environments/1/apps/1
	parts := strings.Split(strings.TrimPrefix(base, "/"), "/")
	// parts[0]="orgs", parts[1]=id
	if len(parts) < 2 || parts[0] != "orgs" {
		t.Fatalf("orgIDFromBase: unexpected base %q", base)
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		t.Fatalf("orgIDFromBase: parse %q: %v", parts[1], err)
	}
	return id
}

func TestAutoDeployPanelFenceWithAPIOff(t *testing.T) {
	f := lifecycleServer(t, noopEngine{}, noopBuilder{}, false)
	const legacy = "fixture-existing-credential"
	seedAutoDeploy(t, f.q, f.id, legacy)
	var gateway sync.Mutex
	stock := api.NewService(f.q, nil, f.dep)
	stock.SetDomainWriteLock(func(context.Context) (func(), error) {
		if !gateway.TryLock() {
			return nil, errors.New("fixture gateway reserved")
		}
		return gateway.Unlock, nil
	})
	s := server.New(config.Config{}, auth.NewService(f.q), org.NewService(f.q), f.q, f.dep, nil, nil, nil)
	s.SetStockWriteLock(stock.LockResourceWrite)
	h := httptest.NewServer(s.Router())
	defer h.Close()
	ctx := t.Context()
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	read := func() api.AutoDeployStatus {
		t.Helper()
		state, err := api.PanelAutoDeploy(ctx, f.q, f.orgID, f.id)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	post := func(action, rev string) int {
		t.Helper()
		values := url.Values{"kind": {"ci_deploy_hook"}, "expected_revision": {rev}, "confirm": {"true"}}
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL+f.ui+"/autodeploy/"+action, strings.NewReader(values.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(f.cookie)
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	before := read()
	gateway.Lock()
	status := post("disable", before.Revision)
	gateway.Unlock()
	if status != http.StatusSeeOther || read() != before {
		t.Fatal("cookie form bypassed the active writer fence while Agent API was off")
	}
	if post("disable", before.Revision) != http.StatusSeeOther || read().Enabled {
		t.Fatal("cookie form could not disable after gateway release")
	}
	disabled := read()
	if post("enable", before.Revision) != http.StatusSeeOther || read() != disabled {
		t.Fatal("stale form changed state")
	}
	if post("enable", disabled.Revision) != http.StatusSeeOther || !read().Enabled {
		t.Fatal("fence was not released after a conflicting request")
	}
	if !gateway.TryLock() {
		t.Fatal("fence was not released after a successful request")
	}
	gateway.Unlock()
	app, err := f.q.GetApplication(ctx, f.id)
	if err != nil || app.WebhookSecret != legacy {
		t.Fatal("toggling changed the credential")
	}
	resp, err := client.Get(h.URL + "/api/v1/apps/" + i64(f.id) + "/autodeploy")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatal("stock writer fence enabled the Agent API")
	}
}

func TestAutoDeployPanelUnconfirmedCommit(t *testing.T) {
	f := lifecycleServer(t, noopEngine{}, noopBuilder{}, false)
	secret.Init("isolated-auto-deploy-commit-test")
	t.Cleanup(func() { secret.Init("") })
	ctx := t.Context()
	before, err := api.PanelAutoDeploy(ctx, f.q, f.orgID, f.id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `CREATE FUNCTION auto_deploy_test_refuse_commit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'fixture commit failure'; END $$;
CREATE CONSTRAINT TRIGGER auto_deploy_test_commit AFTER UPDATE ON applications
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION auto_deploy_test_refuse_commit();`); err != nil {
		t.Fatal(err)
	}
	credential := strings.Repeat("8b", 32)
	values := url.Values{"kind": {before.Kind}, "expected_revision": {before.Revision}, "confirm": {"true"},
		"secure_channel_ready": {"true"}, "secret": {credential}}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, f.ui+"/autodeploy/regenerate", strings.NewReader(values.Encode()))
	req.TLS = &tls.ConnectionState{}
	req.AddCookie(f.cookie)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	f.Config.Handler.ServeHTTP(w, req)
	message := flashText(w)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != f.ui+"?tab=settings#s-auto" ||
		message != i18n.T(ctx, "flash.err.autodeploy_unknown") {
		t.Fatal("unconfirmed commit did not give a safe instruction to recheck settings")
	}
	after, err := api.PanelAutoDeploy(ctx, f.q, f.orgID, f.id)
	if err != nil || after != before {
		t.Fatal("fixture transaction did not roll back")
	}
}

func TestAutoDeployAdminGate(t *testing.T) {
	f := lifecycleServer(t, noopEngine{}, noopBuilder{}, false)
	h, q, base, ownerCookie, appID := f.Config.Handler, f.q, f.ui, f.cookie, f.id
	state, err := api.PanelAutoDeploy(t.Context(), q, f.orgID, appID)
	if err != nil {
		t.Fatal(err)
	}
	form := func(rev string) url.Values {
		return url.Values{"kind": {state.Kind}, "expected_revision": {rev}, "confirm": {"true"}}
	}
	if rec := postForm(t, h, base+"/autodeploy/enable", ownerCookie, form(state.Revision)); rec.Code != 303 || !flashHas(rec, "flash.err.autodeploy") {
		t.Fatal("enable without a credential should be refused")
	}
	const retained = "fixture-legacy-credential"
	seedAutoDeploy(t, q, appID, retained)
	state, err = api.PanelAutoDeploy(t.Context(), q, f.orgID, appID)
	if err != nil {
		t.Fatal(err)
	}
	adminCookie := loginAs(t, q, "admin@example.test")
	if rec := postForm(t, h, base+"/autodeploy/regenerate", adminCookie, form(state.Revision)); rec.Code != http.StatusForbidden {
		t.Fatalf("admin credential write: got HTTP %d", rec.Code)
	}
	if rec := postForm(t, h, base+"/autodeploy/disable", adminCookie, form(state.Revision)); rec.Code != 303 || !flashHas(rec, "flash.ok.autodeploy_disabled") {
		t.Fatal("admin could not disable the hook with the Agent API off")
	}
	a, err := q.GetApplication(t.Context(), appID)
	if err != nil || a.AutoDeploy || a.WebhookSecret != retained {
		t.Fatal("disable should clear the toggle but keep the credential")
	}
	if rec := postForm(t, h, base+"/autodeploy/enable", ownerCookie, form(state.Revision)); rec.Code != 303 || !flashHas(rec, "flash.err.autodeploy") {
		t.Fatal("stale form was not refused")
	}
	chain, err := q.GetApplicationChain(t.Context(), appID)
	if err != nil {
		t.Fatal(err)
	}
	wrongParent := strings.Replace(base, "/environments/"+i64(chain.EnvID)+"/", "/environments/9223372036854775807/", 1)
	if rec := postForm(t, h, wrongParent+"/autodeploy/enable", ownerCookie, form(state.Revision)); rec.Code != http.StatusNotFound {
		t.Fatalf("wrong parent chain: got HTTP %d", rec.Code)
	}
	if w := linkREST(&linkEnv{h: h}, f.write, http.MethodGet, "/apps/"+i64(f.id)+"/autodeploy", ""); w.Code != http.StatusNotFound {
		t.Fatalf("REST mounted with API disabled: HTTP %d", w.Code)
	}

	memberID := mkUser(t, q, "ad-member@example.com")
	if _, err := q.CreateMember(context.Background(), db.CreateMemberParams{
		OrganizationID: orgIDFromBase(t, base), UserID: memberID, Role: "member",
	}); err != nil {
		t.Fatalf("add member: %v", err)
	}
	memberCookie := loginAs(t, q, "ad-member@example.com")
	for _, suffix := range []string{"/autodeploy/enable", "/autodeploy/disable", "/autodeploy/regenerate"} {
		rec := postForm(t, h, base+suffix, memberCookie, url.Values{})
		if rec.Code != http.StatusForbidden {
			t.Errorf("member POST %s want 403, got %d", suffix, rec.Code)
		}
	}
}
