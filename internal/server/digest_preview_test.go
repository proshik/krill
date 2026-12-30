package server_test

import (
	"context"
	"net/url"
	"strings"
	"testing"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/notify"
)

func TestDigestPreviewAndDeliveryInstanceAdminBoundary(t *testing.T) {
	delivered := make(chan string, 2)
	f := newNotificationFixture(t, true, func(_ context.Context, token, chat, text string) notify.ManualOutcome {
		if token != testBotToken || chat != testChatID {
			return notify.ManualRejected
		}
		delivered <- text
		return notify.ManualSent
	})
	row := f.seed(t, true)
	if err := f.q.UpsertNodeCapacity(t.Context(), db.UpsertNodeCapacityParams{Node: "private-node-label", Ncpu: 4, MemTotalBytes: 8 << 30}); err != nil {
		t.Fatal(err)
	}
	_, admin := f.asMember(t, "preview-admin@example.com", "admin")
	input := url.Values{"chat_id": {testChatID}, "revision": {i64(row.Revision)}}
	if w := f.form("/prepare/infrastructure-digest", admin, input); w.Code != 404 {
		t.Fatal("ordinary administrator can prepare an infrastructure digest")
	}
	op := f.form("/prepare/infrastructure-digest", f.cookie, input)
	notificationWebConfirm(t, op, row.Revision)
	if !strings.Contains(op.Body.String(), "Nodes: 1") || strings.Contains(op.Body.String(), "private-node-label") {
		t.Fatal("operator preview did not contain only the safe node section")
	}
	w := f.form("/prepare/digest", admin, input)
	confirm := notificationWebConfirm(t, w, row.Revision)
	if !strings.Contains(w.Body.String(), "Deploys:") || strings.Contains(w.Body.String(), "Nodes:") || strings.Contains(w.Body.String(), testChatID) || strings.Contains(w.Body.String(), testBotToken) || len(delivered) != 0 {
		t.Fatal("ordinary preview included hidden data or delivered a message")
	}
	if w = f.form("/confirm/digest", admin, confirm); w.Code != 200 || len(delivered) != 1 {
		t.Fatalf("ordinary digest: %d", w.Code)
	}
	msg := <-delivered
	if !strings.Contains(msg, "Deploys:") || strings.Contains(msg, "Nodes:") || strings.Contains(msg, "private-node-label") {
		t.Fatal("ordinary send delivered infrastructure data")
	}
}
