package cli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/proshik/krill/internal/krillcli/deployflow"
)

func TestDomainSettingsMissingRoutes(t *testing.T) {
	read := []string{"domain-settings", "17", "Web.example.test"}
	write := []string{"set-domain", "17", "Web.example.test", "exposed", "false", "--expected-revision", "rev"}
	for _, tc := range []struct {
		name  string
		args  []string
		want  string
		calls int
	}{
		{"legacy", read, "Update Krill", 1},
		{"restricted", read, "ingress", 2},
		{"missing write", write, "domain settings", 2},
		{"disabled", read, "KRILL_AGENT_API_ENABLED=false", 2},
		{"missing app", read, "no such app", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, msg, n := runCLI(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/whoami" && tc.name != "disabled" {
					writeJSON(w, 200, `{"instance":{"version":"v1.0.0"}}`)
					return
				}
				if r.Method == "GET" && r.URL.Path != "/api/v1/whoami" && r.URL.Query().Get("host") != "Web.example.test" {
					t.Errorf("lost exact host: %s", r.URL)
				}
				switch tc.name {
				case "legacy":
					writeJSON(w, 400, `{"code":"invalid","message":"app \"17/domain-settings\" is neither a numeric id nor a project/environment/app path"}`)
				case "missing app":
					writeJSON(w, 404, `{"code":"not_found","message":"no such app"}`)
				default:
					http.NotFound(w, r)
				}
			}, tc.args...)
			if code != deployflow.ExitUsage || out != "" || n != tc.calls || !strings.Contains(msg, tc.want) || tc.name != "disabled" && strings.Contains(msg, "KRILL_AGENT_API_ENABLED=false") {
				t.Fatalf("exit=%d, out=%q, error=%q, requests=%d", code, out, msg, n)
			}
		})
	}
}

func TestSetDomainExplicitFalseDoesNotRetry(t *testing.T) {
	code, stdout, stderr, n := runCLI(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.Method != "PUT" || r.URL.Path != "/api/v1/apps/proj/prod/web/domain-settings" || body["host"] != "web.test" || body["setting"] != "exposed" || body["value"] != false || body["expected_revision"] != "rev" {
			t.Errorf("unexpected request %s %s %v (%v)", r.Method, r.URL, body, err)
		}
		writeJSON(w, 409, `{"code":"conflict","message":"stale revision"}`)
	}, "--json", "set-domain", "proj/prod/web", "web.test", "exposed", "false", "--expected-revision", "rev")
	if code != deployflow.ExitBusy || stdout != "" || stderr == "" || n != 1 {
		t.Fatalf("exit=%d stdout=%q stderr=%q requests=%d", code, stdout, stderr, n)
	}
}
