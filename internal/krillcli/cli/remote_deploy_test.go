package cli

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestStockSubmissionText(t *testing.T) {
	for _, tc := range []struct{ command, receipt, want string }{
		{"remote-deploy", `{"deployment_id":41,"status":"running"}`, "deployment 41 --watch"},
		{"reload", `{"action":"deploy","deployment_id":42,"status":"running"}`, "deployment 42 --watch"},
		{"reload", `{"action":"restart","status":"ok"}`, "restart"},
	} {
		code, out, stderr, _ := runCLI(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" && r.URL.Path == "/api/v1/backups" {
				writeJSON(w, 200, `[]`)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != "{}" || r.Method != "POST" || r.URL.EscapedPath() != "/api/v1/apps/ops%20%C3%A9/prod/%252F/"+strings.TrimPrefix(tc.command, "remote-") {
				t.Errorf("unexpected request %s %s: %q", r.Method, r.URL.EscapedPath(), body)
			}
			writeJSON(w, 200, tc.receipt)
		}, tc.command, "ops é/prod/%2F")
		if code != 0 || !strings.Contains(strings.ToLower(out), tc.want) || !strings.Contains(out, "same context") || tc.want == "restart" && strings.Contains(out, "--watch") {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", tc.command, code, out, stderr)
		}
	}
}

func TestStockSubmissionFailures(t *testing.T) {
	for _, tc := range []struct {
		command string
		status  int
		body    string
		exit    int
		hint    string
	}{
		{"reload", 200, ``, 4, "deployments"},
		{"reload", 200, `{"action":"restart","status":"ok","deployment_id":0}`, 4, "deployments"},
		{"reload", 200, `{"action":"deploy","status":"ok","deployment_id":42}`, 4, "deployments"},
		{"reload", 200, `{"action":"deploy","status":"running"}`, 4, "deployments"},
		{"reload", 200, `{"action":"restart","status":"ok"}{}`, 4, "deployments"},
		{"reload", 200, `{"action":"deploy","action":"restart","status":"ok"}`, 4, "deployments"},
		{"remote-deploy", 200, `{"status":"running","deployment_id":-1}`, 4, "deployments"},
		{"remote-deploy", 200, `{"status":"done","deployment_id":42}`, 4, "deployments"},
		{"remote-deploy", 200, `{"status":"running","deployment_id":42,"deployment_id":43}`, 4, "deployments"},
		{"remote-deploy", 200, `{"status":"running","deployment_id":42,"action":"restart"}`, 4, "deployments"},
		{"remote-deploy", 200, `{"status":"running","deployment_id":42}`, 4, "deployments"}, // truncated HTTP body
		{"remote-deploy", 307, `private-canary`, 4, "307"},
		{"reload", 500, `{"code":"internal","message":"private-canary"}`, 4, "same context"},
		{"reload", 502, `<html>private-canary</html>`, 4, "deployments"},
		{"reload", 403, `{"code":"forbidden","message":"private-canary"}`, 6, "403"},
		{"remote-deploy", 404, `private-canary`, 2, "404"},
		{"remote-deploy", 409, `{"code":"private-canary"}`, 3, "409"},
		{"reload", 503, `<html>private-canary</html>`, 4, "deployments"},
		{"remote-deploy", 503, `{"code":"unavailable"`, 4, "Retry-After: 30"},
		{"reload", 503, `{"code":"unavailable","message":"private-canary"}`, 1, "Retry-After: 30"},
	} {
		code, out, stderr, requests := runCLI(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" && r.URL.Path == "/api/v1/backups" {
				writeJSON(w, 200, `[]`)
				return
			}
			if tc.body == `{"status":"running","deployment_id":42}` {
				w.Header().Set("Content-Length", "100")
			}
			w.Header().Set("Location", "/private-canary")
			w.Header().Set("Retry-After", "30")
			writeJSON(w, tc.status, tc.body)
		}, tc.command, "7", "--json")
		want := 1
		if tc.command == "remote-deploy" {
			want++
		}
		if code != tc.exit || requests != want || out != "" || !strings.Contains(stderr, tc.hint) || strings.Contains(stderr, "private-canary") {
			t.Errorf("%s HTTP %d %s: requests %d, exit %d, stdout %q, stderr %q", tc.command, tc.status, tc.body, requests, code, out, stderr)
		}
	}
}

func TestRemoteDeployRequiresStock(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{200, `[]private-canary`}, {200, `null`}, {200, `[{}]`}, {307, `private-canary`}, {404, `private-canary`},
	} {
		status := tc.status
		code, out, stderr, requests := runCLI(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" {
				t.Error("attempted deploy without evidence of stock mode")
			}
			w.Header().Set("Location", "/private-canary")
			writeJSON(w, status, tc.body)
		}, "remote-deploy", "7", "--tag", "next")
		if requests != 1 || code == 0 || code == 4 || out != "" || !strings.Contains(stderr, "stock") || strings.Contains(stderr, "private-canary") {
			t.Errorf("probe %d: requests %d, exit %d, stdout %q, stderr %q", status, requests, code, out, stderr)
		}
	}
}
