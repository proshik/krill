package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/notify"
)

func TestNotificationPolicyWithoutPairIsNotDeliveredByBackgroundJobs(t *testing.T) {
	f := newNotificationFixture(t, true, nil)
	v := notificationJSON[api.NotificationSettings](t, notificationREST(f.h, false, f.operator, "GET", "", nil), 200)
	v.Enabled, v.DigestEnabled = true, true
	notificationJSON[api.NotificationSettings](t, notificationREST(f.h, false, f.operator, "PUT", "", api.NotificationSave{Revision: v.Revision, NotificationPolicy: v.NotificationPolicy}), 200)
	store := notify.NewDBStore(f.q)
	channels, err := store.ChannelsForOrg(t.Context(), f.orgID)
	if err != nil || len(channels) != 0 {
		t.Fatal("background events received a channel without credentials")
	}
	due, err := store.DigestChannels(t.Context())
	if err != nil || len(due) != 0 {
		t.Fatal("digest scheduler received a channel without credentials")
	}
}

func TestNotificationSendUsesDeadlineBoundBeforeAdmission(t *testing.T) {
	f := newNotificationFixture(t, true, nil)
	row := f.seed(t, false)
	poolTx := deploy.PoolConfigTx(f.pool)
	var capture bool
	var admittedDeadline, sendDeadline time.Time
	f.h = f.notificationRouter(t, true, func(ctx context.Context, _, _, _ string) notify.ManualOutcome {
		sendDeadline, _ = ctx.Deadline()
		return notify.ManualSent
	}, func(ctx context.Context, opts pgx.TxOptions, fn func(pgx.Tx) error) error {
		if capture && admittedDeadline.IsZero() {
			admittedDeadline, _ = ctx.Deadline()
		}
		return poolTx(ctx, opts, fn)
	})
	plan := notificationPrepareAPI(t, f, f.operator, api.NotificationTest, row.Revision, testChatID, "")
	capture = true
	out := notificationJSON[api.NotificationReceipt](t, notificationREST(f.h, true, f.operator, "POST", "/confirm", api.NotificationConfirm{ID: plan.ID, Kind: plan.Kind, Revision: plan.Revision}), 200)
	if out.State != "sent" || admittedDeadline.IsZero() || sendDeadline.IsZero() || sendDeadline.After(admittedDeadline.Add(15*time.Second)) {
		t.Fatal("sender received a fresh delivery window after durable admission")
	}
}

func TestNotificationReceiptAfterLostTelegramReplyAndRestart(t *testing.T) {
	type delivery struct {
		Chat string `json:"chat_id"`
		Text string `json:"text"`
	}
	received := make(chan delivery, 2)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var d delivery
		if json.NewDecoder(r.Body).Decode(&d) != nil {
			w.WriteHeader(400)
			return
		}
		received <- d
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}))
	defer receiver.Close()
	sender := func(ctx context.Context, token, chat, text string) notify.ManualOutcome {
		if token != testBotToken {
			return notify.ManualRejected
		}
		data, _ := json.Marshal(delivery{chat, text})
		r, _ := http.NewRequestWithContext(ctx, "POST", receiver.URL, bytes.NewReader(data))
		r.GetBody = nil
		resp, err := receiver.Client().Do(r)
		if err != nil {
			return notify.ManualUnknown
		}
		resp.Body.Close()
		return notify.ManualSent
	}
	f := newNotificationFixture(t, true, sender)
	row := f.seed(t, true)
	if w := notificationREST(f.h, true, f.operator, "POST", "/prepare", api.NotificationPrepare{Kind: api.NotificationTest, Revision: row.Revision, ChatID: "-876"}); w.Code != 409 {
		t.Fatal("recipient mismatch was not refused")
	}
	plan := notificationPrepareAPI(t, f, f.operator, api.NotificationTest, row.Revision, testChatID, "")
	if len(received) != 0 || strings.Join(plan.Parts, "") != "Krill: test message" {
		t.Fatal("preview sent or returned the wrong content")
	}
	input := api.NotificationConfirm{ID: plan.ID, Kind: plan.Kind, Revision: plan.Revision}
	first := notificationJSON[api.NotificationReceipt](t, notificationREST(f.h, true, f.operator, "POST", "/confirm", input), 200)
	if first.State != "unknown" || len(received) != 1 {
		t.Fatalf("expected one request with indeterminate result: %s", first.State)
	}
	saved := <-received
	if saved.Chat != testChatID || saved.Text != plan.Parts[0] {
		t.Fatal("deliverable differs from approved text and destination")
	}
	f.h = f.router(t, true, sender)
	for _, check := range []struct {
		method, path string
		body         any
	}{{"GET", "/operations/" + plan.ID, nil}, {"POST", "/confirm", input}} {
		w := notificationREST(f.h, true, f.operator, check.method, check.path, check.body)
		out := notificationJSON[api.NotificationReceipt](t, w, 200)
		if out != first || len(received) != 0 || strings.Contains(w.Body.String(), testChatID) || strings.Contains(w.Body.String(), testBotToken) || strings.Contains(w.Body.String(), saved.Text) {
			t.Fatal("receipt changed after restart or replayed delivery")
		}
	}
	foreign, err := f.org.CreateOrg(t.Context(), f.userID, "Other")
	if err != nil {
		t.Fatal(err)
	}
	otherOrg := issueAPIToken(t, f.q, f.userID, foreign.ID, api.LevelOperator)
	sameOrgOtherToken := issueAPIToken(t, f.q, f.userID, f.orgID, api.LevelOperator)
	for _, token := range []string{otherOrg, sameOrgOtherToken} {
		if w := notificationREST(f.h, true, token, "GET", "/operations/"+plan.ID, nil); w.Code != 404 {
			t.Fatal("operation visible outside the owning organization and credential")
		}
	}
	if _, err = f.pool.Exec(t.Context(), `UPDATE notification_operations SET state='pending', deadline=clock_timestamp()-interval '1 second' WHERE id=$1`, plan.ID); err != nil {
		t.Fatal(err)
	}
	after := notificationJSON[api.NotificationReceipt](t, notificationREST(f.h, true, f.operator, "POST", "/confirm", input), 200)
	if after.State != "unknown" || len(received) != 0 {
		t.Fatal("expired pending receipt caused a replay")
	}
}

func TestNotificationConfirmRejectsMovedRevisionAndRevokedGrant(t *testing.T) {
	var sent atomic.Int32
	f := newNotificationFixture(t, true, func(context.Context, string, string, string) notify.ManualOutcome {
		sent.Add(1)
		return notify.ManualSent
	})
	row := f.seed(t, true)
	plan := notificationPrepareAPI(t, f, f.operator, api.NotificationDigest, row.Revision, testChatID, "")
	c := api.NotificationConfirm{ID: plan.ID, Kind: plan.Kind, Revision: plan.Revision}
	data := notificationJSON[api.NotificationSettings](t, notificationREST(f.h, false, f.operator, "GET", "", nil), 200)
	data.DigestTime = "18:00"
	notificationJSON[api.NotificationSettings](t, notificationREST(f.h, false, f.operator, "PUT", "", api.NotificationSave{Revision: data.Revision, NotificationPolicy: data.NotificationPolicy}), 200)
	if w := notificationREST(f.h, true, f.operator, "POST", "/confirm", c); w.Code != 409 || !strings.Contains(w.Body.String(), "stale_revision") {
		t.Fatal("old prepared content retained authority after revision changed")
	}
	row = f.row(t)
	plan = notificationPrepareAPI(t, f, f.operator, api.NotificationTest, row.Revision, testChatID, "")
	tx, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err = tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock(hashtextextended('notifications:' || $1::text, 0))`, i64(f.orgID)); err != nil {
		t.Fatal(err)
	}
	result := make(chan int, 1)
	go func() {
		result <- notificationREST(f.h, true, f.operator, "POST", "/confirm", api.NotificationConfirm{ID: plan.ID, Kind: plan.Kind, Revision: plan.Revision}).Code
	}()
	observe, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var waiting bool
		if err = f.pool.QueryRow(observe, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case <-observe.Done():
			t.Fatal("confirmation did not queue")
		case <-tick.C:
		}
	}
	if err = f.q.SetUserAdmin(t.Context(), db.SetUserAdminParams{ID: f.userID, IsAdmin: false}); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-result:
		if code != 403 || sent.Load() != 0 {
			t.Fatalf("queued send survived revoked grant: %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued confirmation did not finish")
	}
}
