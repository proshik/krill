package cli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestUpdateCommandDoesNotRetryOrGuess(t *testing.T) {
	const id = "252fc674-d816-41bf-b8ae-4b5d2896b895"
	for _, tc := range []struct {
		status   int
		response string
		exit     int
		want     string
	}{
		{409, `{"code":"conflict","message":"installer_required"}`, 3, "installer_required"},
		{503, `{"code":"unavailable","message":"private-fixture"}`, 4, "UUID"},
		{200, `{"status":"confirmed","id":"different"}`, 4, "UUID"},
		{200, `{"id":"` + id + `","action":"install","from":"v1.0.0","to":"v1.0.1","status":"unknown"}`, 4, "unknown"},
		{202, `{"id":"` + id + `","action":"install","from":"v1.0.0","to":"v1.0.1","status":"running"}`, 0, "running"},
	} {
		code, out, msg, n := runCLI(t, func(w http.ResponseWriter, r *http.Request) {
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["id"] != id || body["expected_tag"] != "v1.0.1" || r.Method != "POST" || r.URL.Path != "/api/v1/updates/install" {
				t.Errorf("unexpected request %s %s %v", r.Method, r.URL, body)
			}
			writeJSON(w, tc.status, tc.response)
		}, "update", "install", "v1.0.1", id)
		if code != tc.exit || n != 1 || !strings.Contains(out+msg, tc.want) || strings.Contains(out+msg, "private-fixture") {
			t.Fatalf("exit=%d out=%s err=%s n=%d", code, out, msg, n)
		}
	}
}
