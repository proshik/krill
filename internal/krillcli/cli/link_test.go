package cli

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestLinkTrafficPrintsExactSnapshot(t *testing.T) {
	const body = `{"peer":"peer-a","peer_id":2,"counter_set_id":"sample-life","sampled_at":"2026-12-24T12:00:00Z","series":[],"peer_refused":0,"global_overflow":{"bytes_to_destination":9007199254740993,"bytes_from_destination":0,"connections":1,"refused":0}}`
	code, out, stderr, requests := runCLI(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/link/traffic" || q.Get("peer") != "peer-a" ||
			q.Get("service_id") != "0" || q.Get("destination") != "api.example.com:443" {
			t.Errorf("unexpected traffic request: %s %s", r.Method, r.URL)
		}
		writeJSON(w, 200, body)
	}, "link", "traffic", "peer-a", "--service-id", "0", "--destination", "api.example.com:443")
	if code != 0 || requests != 1 || stderr != "" {
		t.Fatalf("exit %d, requests %d, stderr %q", code, requests, stderr)
	}
	var snapshot struct {
		Series json.RawMessage `json:"series"`
		Global struct {
			Up int64 `json:"bytes_to_destination"`
		} `json:"global_overflow"`
	}
	if err := json.Unmarshal([]byte(out), &snapshot); err != nil || string(snapshot.Series) != "[]" || snapshot.Global.Up != 9007199254740993 {
		t.Fatalf("snapshot lost absent detail or exact bytes: %s (%v)", out, err)
	}
}

func TestLinkTrafficServiceIDIsDecimal(t *testing.T) {
	code, _, stderr, requests := runCLI(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("service_id"); got != "10" {
			t.Errorf("decimal input 010 selected service %s, want 10", got)
		}
		writeJSON(w, http.StatusOK, `{"series":[]}`)
	}, "link", "traffic", "peer-a", "--service-id", "010")
	if code != 0 || requests != 1 {
		t.Fatalf("exit %d, requests %d, stderr %q", code, requests, stderr)
	}
}
