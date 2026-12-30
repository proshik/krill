package server_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAutoDeployCLIUnconfirmedReceipts(t *testing.T) {
	run := buildCLI(t, t.TempDir())
	rev, next := strings.Repeat("a", 64), strings.Repeat("b", 64)
	body := fmt.Sprintf(`{"kind":"ci_deploy_hook","enabled":true,"expected_revision":%q,"confirm":true}`, rev)
	valid := fmt.Sprintf(`{"app_id":13,"kind":"ci_deploy_hook","enabled":true,"credential_configured":true,"changed":true,"revision":%q}`, next)
	for _, tc := range []struct {
		name, reply  string
		status, exit int
	}{
		{"verified", valid, 200, 0},
		{"different app", strings.Replace(valid, "13", "14", 1), 200, 4},
		{"different enabled", strings.Replace(valid, `"enabled":true`, `"enabled":false`, 1), 200, 4},
		{"wrong revision", strings.Replace(valid, next, rev, 1), 200, 4},
		{"extra field", valid[:len(valid)-1] + `,"secret":"response-marker"}`, 200, 4},
		{"duplicate field", valid[:len(valid)-1] + `,"app\u005fid":13}`, 200, 4},
		{"redirect", "response-marker", 307, 4},
		{"timeout", "response-marker", 408, 4},
		{"client closed", "response-marker", 499, 4},
		{"unknown commit", "response-marker", 503, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != http.MethodPut || r.URL.Path != "/api/v1/apps/13/autodeploy" {
					t.Error("sent a request to the wrong operation")
				}
				if tc.status == 307 {
					w.Header().Set("Location", "/response-marker")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.reply)
			}))
			defer srv.Close()
			out := run(t, srv.URL, "synthetic", body, tc.exit, "set-autodeploy", "13")
			if calls.Load() != 1 || strings.Contains(string(out), "response-marker") {
				t.Error("expected one request without reflecting an untrusted response")
			}
		})
	}
}
