package server_test

import (
	"context"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/notify"
)

func TestNotificationCooldownSharedAcrossWebAndBearer(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	var sends atomic.Int32
	f := newNotificationFixture(t, true, func(ctx context.Context, _, _, _ string) notify.ManualOutcome {
		sends.Add(1)
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return notify.ManualUnknown
	})
	row := f.seed(t, false)
	args := url.Values{"revision": {i64(row.Revision)}, "chat_id": {testChatID}}
	confirm := notificationWebConfirm(t, f.form("/prepare/test", f.cookie, args), row.Revision)
	plan := notificationPrepareAPI(t, f, f.operator, api.NotificationTest, row.Revision, testChatID, "")
	webDone := make(chan int, 1)
	go func() { webDone <- f.form("/confirm/test", f.cookie, confirm).Code }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("web send did not reach receiver")
	}
	w := notificationREST(f.h, true, f.operator, "POST", "/confirm", api.NotificationConfirm{ID: plan.ID, Kind: plan.Kind, Revision: plan.Revision})
	if w.Code != 409 || sends.Load() != 1 {
		t.Fatalf("parallel send bypassed global slot: %d", w.Code)
	}
	if w = f.form("/confirm/test", f.cookie, confirm); w.Code != 200 || sends.Load() != 1 {
		t.Fatal("repeating pending operation called receiver again")
	}
	if forced := f.form("/confirm/test", f.cookie, url.Values{"revision": {i64(row.Revision)}, "operation": {plan.ID}, "confirmed": {"1"}}); !hasErrFlash(forced) {
		t.Fatal("bearer plan executed as a browser session")
	}
	release <- struct{}{}
	select {
	case got := <-webDone:
		if got != 200 {
			t.Fatalf("web delivery: %d", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("web send did not complete")
	}
	if w = notificationREST(f.h, true, f.operator, "POST", "/confirm", api.NotificationConfirm{ID: plan.ID, Kind: plan.Kind, Revision: plan.Revision}); w.Code != 409 || sends.Load() != 1 {
		t.Fatal("shared post-send cooldown did not apply")
	}
}
