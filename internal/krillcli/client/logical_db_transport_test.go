package client_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/proshik/krill/internal/krillcli/client"
)

func TestLogicalDBAPIUnconfirmedPost(t *testing.T) {
	const body = `{"link_id":9007199254740993,"var":"CACHE","field":"url","kind":"server","target_id":2,"scheme":"redis","confirm":true}`
	for _, tc := range []struct {
		code  int
		reply string
	}{
		{307, "write-canary"}, {503, `{"code":"write-canary","message":"write-canary"}`},
		{200, `{"app_id":1,"link_id":9007199254740992}`},
		{200, `{"app_id":1,"link_id":2,"link_id":9007199254740993}`},
	} {
		var calls atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if calls.Add(1) > 1 || r.Method != "POST" || r.URL.Path != "/api/v1/apps/1/unlink-database" || err != nil || string(raw) != body {
				t.Error("replayed or altered POST")
			}
			w.Header().Set("Location", "/write-canary")
			w.WriteHeader(tc.code)
			_, _ = io.WriteString(w, tc.reply)
		}))
		c, err := client.New(ts.URL, "test-token", "test")
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.UnlinkDatabase(t.Context(), "1", []byte(body))
		ts.Close()
		if calls.Load() != 1 || err == nil || strings.Contains(err.Error(), "write-canary") {
			t.Fatal("unsafe response or missing single attempt")
		}
	}
}
