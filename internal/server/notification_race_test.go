package server_test

import (
	"net/http/httptest"
	"sync"
	"testing"
)

func TestConcurrentNotificationPolicyHasOneWinner(t *testing.T) {
	f := newNotificationFixture(t, false, nil)
	row := f.seed(t, true)
	_, admin := f.asMember(t, "notifications-racer@example.com", "admin")
	result := make(chan *httptest.ResponseRecorder, 2)
	start := make(chan struct{})
	var group sync.WaitGroup
	group.Add(2)
	for _, zone := range []string{"Europe/Amsterdam", "America/New_York"} {
		go func() {
			defer group.Done()
			in := notifyForm(row.Revision)
			in.Set("digest_tz", zone)
			<-start
			result <- f.form("", admin, in)
		}()
	}
	close(start)
	group.Wait()
	close(result)
	wins := 0
	for w := range result {
		if w.Code != 303 {
			t.Fatalf("unexpected response: %d", w.Code)
		}
		if !hasErrFlash(w) {
			wins++
		}
	}
	after := f.row(t)
	if wins != 1 || after.Revision != row.Revision+1 || !after.NotifyInfra || after.BotToken != row.BotToken || after.ChatID != row.ChatID {
		t.Fatal("concurrent edits bypassed revision or lost protected fields")
	}
}
