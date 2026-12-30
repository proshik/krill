package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/metrics"
	"github.com/proshik/krill/internal/notify"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"
)

const testBotToken = "420055:synthetic-marker"
const testChatID = "-70431192999"

type notificationFixture struct {
	pool          *pgxpool.Pool
	q             *db.Queries
	org           *org.Service
	orgID, userID int64
	cookie        *http.Cookie
	operator      string
	h             http.Handler
	writeLock     func(context.Context) (func(), error)
}

func newNotificationFixture(t *testing.T, enabled bool, send func(context.Context, string, string, string) notify.ManualOutcome) *notificationFixture {
	t.Helper()
	secret.Init("isolated-notifications-key")
	t.Cleanup(func() { secret.Init("") })
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgs := org.NewService(q)
	uid := mkUser(t, q, "notification-owner@example.com")
	o, err := orgs.CreateOrg(t.Context(), uid, "Notifications")
	if err != nil {
		t.Fatal(err)
	}
	if err = q.SetUserAdmin(t.Context(), db.SetUserAdminParams{ID: uid, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	f := &notificationFixture{pool: pool, q: q, org: orgs, orgID: o.ID, userID: uid, cookie: loginAs(t, q, "notification-owner@example.com")}
	f.operator = issueAPIToken(t, q, uid, o.ID, api.LevelOperator)
	f.h = f.router(t, enabled, send)
	return f
}

func (f *notificationFixture) router(t *testing.T, enabled bool, send func(context.Context, string, string, string) notify.ManualOutcome) http.Handler {
	t.Helper()
	return f.notificationRouter(t, enabled, send, deploy.PoolConfigTx(f.pool))
}

func (f *notificationFixture) notificationRouter(t *testing.T, enabled bool, send func(context.Context, string, string, string) notify.ManualOutcome, tx deploy.ConfigTx) http.Handler {
	t.Helper()
	cfg := config.Config{AgentAPIEnabled: enabled}
	srv := server.New(cfg, auth.NewService(f.q), f.org, f.q, nil, nil, nil, nil)
	stock := api.NewService(f.q, nil, nil)
	stock.SetDomainWriteLock(f.writeLock)
	srv.SetStockWriteLock(stock.LockResourceWrite)
	store := notify.NewDBStore(f.q)
	svc := notify.New(store)
	digest := notify.NewDigest(svc, store, metrics.NewDBStore(f.q), nil)
	srv.SetNotify(svc)
	srv.SetNotifications(api.NewNotifications(tx, stock.LockResourceWrite, t.Context(), send, digest.BuildManual))
	if enabled {
		srv.SetAPI(api.NewAuthenticator(f.q, f.org), stock)
	}
	return srv.Router()
}

func (f *notificationFixture) seed(t *testing.T, infra bool) db.NotificationChannel {
	t.Helper()
	row, err := f.q.UpsertNotificationChannel(t.Context(), db.UpsertNotificationChannelParams{OrgID: f.orgID, Type: "telegram", Enabled: true,
		BotToken: secret.Enc(testBotToken), ChatID: testChatID, NotifyDeploy: true, NotifyInfra: infra, DiskThresholdPct: 86, MemThresholdPct: 110, DigestTz: "UTC", DigestMinute: 660, Lang: "en"})
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func (f *notificationFixture) asMember(t *testing.T, email, role string) (int64, *http.Cookie) {
	t.Helper()
	uid := mkUser(t, f.q, email)
	if _, err := f.q.CreateMember(t.Context(), db.CreateMemberParams{OrganizationID: f.orgID, UserID: uid, Role: role}); err != nil {
		t.Fatal(err)
	}
	return uid, loginAs(t, f.q, email)
}

func (f *notificationFixture) path(suffix string) string {
	return "/orgs/" + i64(f.orgID) + "/notifications" + suffix
}

func (f *notificationFixture) row(t *testing.T) db.NotificationChannel {
	t.Helper()
	row, err := f.q.GetNotificationChannel(t.Context(), db.GetNotificationChannelParams{OrgID: f.orgID, Type: "telegram"})
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func (f *notificationFixture) form(suffix string, cookie *http.Cookie, in url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "https://example.com"+f.path(suffix), strings.NewReader(in.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "https://example.com")
	r.AddCookie(cookie)
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w
}

var notificationHiddenPlan = regexp.MustCompile(`name="operation" value="([0-9a-f]{32})"`)

func notificationWebConfirm(t *testing.T, w *httptest.ResponseRecorder, rev int64) url.Values {
	t.Helper()
	m := notificationHiddenPlan.FindStringSubmatch(w.Body.String())
	if w.Code != 200 || len(m) != 2 {
		t.Fatalf("expected private confirmation, got %d (%s)", w.Code, w.Header().Get("Location"))
	}
	return url.Values{"revision": {strconv.FormatInt(rev, 10)}, "operation": {m[1]}, "confirmed": {"1"}}
}

func notifyForm(rev int64) url.Values {
	return url.Values{"revision": {strconv.FormatInt(rev, 10)}, "enabled": {"on"}, "lang": {"en"}, "notify_deploy_success": {"on"},
		"notify_backup": {"on"}, "notify_health": {"on"}, "digest_enabled": {"on"}, "digest_time": {"09:30"}, "digest_tz": {"Europe/Amsterdam"}}
}

func TestSaveNotificationsRejectsOldFormAndRetainsPair(t *testing.T) {
	f := newNotificationFixture(t, false, nil)
	old := f.seed(t, true)
	_, admin := f.asMember(t, "notification-admin@example.com", "admin")
	changed := notifyForm(old.Revision)
	if w := f.form("", admin, changed); w.Code != 303 || hasErrFlash(w) {
		t.Fatalf("policy refused: %d", w.Code)
	}
	saved := f.row(t)
	if saved.Revision != old.Revision+1 || saved.NotifyDeploy || !saved.NotifyDeploySuccess || !saved.NotifyBackup || !saved.NotifyHealth || !saved.DigestEnabled || saved.DigestMinute != 570 || saved.DigestTz != "Europe/Amsterdam" || !saved.NotifyInfra || saved.DiskThresholdPct != old.DiskThresholdPct || saved.ChatID != old.ChatID || saved.BotToken != old.BotToken {
		t.Fatal("policy did not save exactly the ordinary settings")
	}
	for _, in := range []url.Values{changed, {"enabled": {"on"}, "chat_id": {"12"}, "bot_token": {""}}, {"revision": {"0"}}} {
		if w := f.form("", admin, in); w.Code != 303 || !hasErrFlash(w) {
			t.Fatalf("old or incomplete form not refused: %d", w.Code)
		}
	}
	if f.row(t).Revision != saved.Revision || f.row(t).ChatID != old.ChatID {
		t.Fatal("old form changed settings")
	}
}

func TestNotificationsWebRotationAndInfrastructureConsent(t *testing.T) {
	f := newNotificationFixture(t, false, nil)
	old := f.seed(t, true)
	_, admin := f.asMember(t, "notification-admin@example.com", "admin")
	const newToken = "420056:replacement-marker"
	const newChat = "-70431192998"
	bad := f.form("/prepare/pair", admin, url.Values{"chat_id": {newChat}, "revision": {"1"}})
	if bad.Code != 303 || !hasErrFlash(bad) {
		t.Fatal("incomplete pair was not refused")
	}
	w := f.form("/prepare/pair", admin, url.Values{"chat_id": {newChat}, "bot_token": {newToken}, "revision": {"1"}})
	confirm := notificationWebConfirm(t, w, old.Revision)
	for _, marker := range []string{testChatID, testBotToken, newChat, newToken} {
		if strings.Contains(w.Body.String(), marker) {
			t.Fatal("confirmation echoed private fields")
		}
	}
	if f.row(t).Revision != old.Revision {
		t.Fatal("preview wrote settings")
	}
	w = f.form("/confirm/pair", admin, confirm)
	if w.Code != 200 {
		t.Fatalf("rotation: %d", w.Code)
	}
	row := f.row(t)
	plain, err := secret.Dec(row.BotToken)
	if err != nil || plain != newToken || plain == row.BotToken || row.ChatID != newChat || row.NotifyInfra || row.DiskThresholdPct != old.DiskThresholdPct || row.MemThresholdPct != old.MemThresholdPct {
		t.Fatal("pair was not replaced with an atomic infrastructure reset")
	}
	args := url.Values{"chat_id": {newChat}, "revision": {i64(row.Revision)}}
	if w = f.form("/prepare/enable-infrastructure", admin, args); w.Code != 404 {
		t.Fatal("non-operator prepared infrastructure consent")
	}
	confirm = notificationWebConfirm(t, f.form("/prepare/enable-infrastructure", f.cookie, args), row.Revision)
	if w = f.form("/confirm/enable-infrastructure", f.cookie, confirm); w.Code != 200 || !f.row(t).NotifyInfra {
		t.Fatal("operator consent was not applied")
	}
}

func TestNotificationPanelWriteFenceWithAgentAPIOff(t *testing.T) {
	f := newNotificationFixture(t, false, nil)
	row := f.seed(t, false)
	locked := true
	calls, releases := 0, 0
	f.writeLock = func(context.Context) (func(), error) {
		calls++
		if locked {
			return nil, &api.Error{Code: api.CodeIngressLocked, Message: api.IngressGatewayLockedMessage}
		}
		return func() { releases++ }, nil
	}
	f.h = f.router(t, false, nil)
	if w := f.form("", f.cookie, notifyForm(row.Revision)); w.Code != 303 || !hasErrFlash(w) || f.row(t).Revision != row.Revision || calls != 1 || releases != 0 {
		t.Fatal("disabled Agent API bypassed the write fence or persisted a refused write")
	}
	if w := notificationREST(f.h, true, f.operator, "GET", "", nil); w.Code != 404 {
		t.Fatalf("Agent API unexpectedly mounted: %d", w.Code)
	}
	locked = false
	if w := f.form("", f.cookie, notifyForm(row.Revision)); w.Code != 303 || hasErrFlash(w) || f.row(t).Revision != row.Revision+1 || calls != 2 || releases != 1 {
		t.Fatal("stock panel did not commit and release exactly one lock")
	}
}

func TestNotificationsWebTenantAndCSRF(t *testing.T) {
	f := newNotificationFixture(t, false, nil)
	row := f.seed(t, false)
	_, member := f.asMember(t, "notification-member@example.com", "member")
	if w := f.form("", member, notifyForm(row.Revision)); w.Code != 403 {
		t.Fatalf("member = %d", w.Code)
	}
	outside := mkUser(t, f.q, "notification-outside@example.com")
	if _, err := f.org.CreateOrg(t.Context(), outside, "Other"); err != nil {
		t.Fatal(err)
	}
	if w := f.form("", loginAs(t, f.q, "notification-outside@example.com"), notifyForm(row.Revision)); w.Code != 404 {
		t.Fatalf("foreign org = %d", w.Code)
	}
	r := httptest.NewRequest(http.MethodPost, "https://example.com"+f.path(""), strings.NewReader(notifyForm(row.Revision).Encode()))
	r.AddCookie(f.cookie)
	r.Header.Set("Origin", "https://other.example.com")
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != 403 || f.row(t).Revision != row.Revision {
		t.Fatal("cross-origin form changed settings")
	}
}
