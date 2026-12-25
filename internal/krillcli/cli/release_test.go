package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/proshik/krill/internal/krillcli/deployflow"
)

func TestReleaseCommandsSendExplicitPrecondition(t *testing.T) {
	for _, tc := range []struct {
		verb string
		args []string
		body string
		want string
	}{
		{"apply-settings", nil, `{"expected_latest_deployment_id":7}`, `{"deployment_id":9,"status":"running"}`},
		{"rollback", []string{"3"}, `{"expected_latest_deployment_id":7,"source_deployment_id":3}`, `{"deployment_id":9,"status":"running","source_deployment_id":3,"scope":"Historical runtime; no volume contents"}`},
	} {
		t.Run(tc.verb, func(t *testing.T) {
			argv := append([]string{"--json", tc.verb, "proj/env/app", "--expected-latest-deployment-id", "7"}, tc.args...)
			code, stdout, stderr, n := runCLI(t, func(w http.ResponseWriter, r *http.Request) {
				var body json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); r.Method != http.MethodPost || r.URL.Path != "/api/v1/apps/proj/env/app/"+tc.verb || err != nil || string(body) != tc.body {
					t.Errorf("unexpected request: %s %s %s (%v)", r.Method, r.URL.Path, body, err)
				}
				writeJSON(w, http.StatusOK, tc.want)
			}, argv...)
			var compact bytes.Buffer
			if err := json.Compact(&compact, []byte(stdout)); code != 0 || err != nil || compact.String() != tc.want || stderr != "" || n != 1 {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q, requests=%d", code, stdout, stderr, n)
			}
		})
	}
}

func TestRollbackCommandStalePreconditionDoesNotRetry(t *testing.T) {
	code, stdout, stderr, n := runCLI(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusConflict, `{"code":"deployment_head_changed","message":"a newer deployment attempt exists"}`)
	}, "--json", "rollback", "proj/env/app", "3", "--expected-latest-deployment-id", "7")
	if code != deployflow.ExitBusy || stdout != "" || !strings.Contains(stderr, "deployment_head_changed") || n != 1 {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q, requests=%d", code, stdout, stderr, n)
	}
}
