package cli

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
)

func TestIngressLifecycleCLI(t *testing.T) {
	const id = "00000000000000000000000000000001"
	for _, tc := range []struct {
		args       []string
		path, body string
	}{
		{[]string{"reserve", "app.example.test", "peer", "--expected-peer-id", "9007199254740993"}, "reserve", `{"host":"app.example.test","peer":"peer","expected_peer_id":9007199254740993}`},
		{[]string{"prepare", "--request-id", id, "--expected-head", "none"}, "prepare", `{"request_id":"` + id + `","expected_head":"none"}`},
		{[]string{"return", id, "--attempt", "2"}, "return", `{"operation_id":"` + id + `","attempt":2}`},
		{[]string{"operation", id}, "operations/" + id, ""},
	} {
		code, out, stderr, n := runCLI(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/link/ingress/"+tc.path {
				t.Errorf("wrong path %s", r.URL.Path)
			}
			if tc.body != "" {
				var got, want map[string]json.RawMessage
				if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&got) != nil || json.Unmarshal([]byte(tc.body), &want) != nil || !reflect.DeepEqual(got, want) {
					t.Errorf("wrong request %s %s", r.Method, got)
				}
			} else if r.Method != "GET" {
				t.Errorf("operation: %s", r.Method)
			}
			writeJSON(w, 202, `{"state":"submitted"}`)
		}, append([]string{"link", "ingress"}, tc.args...)...)
		if code != 0 || out == "" || n != 1 {
			t.Fatalf("%v: code=%d requests=%d %s", tc.args, code, n, stderr)
		}
	}
}

func TestLinkIngressStatusPrintsFullReportWithoutRetry(t *testing.T) {
	for name, body := range map[string]string{
		"client": `{"role":"client","client":{"domain":"app.example.test","gateway_phase":"confirmed","ownership_source":"journal","confirmation":{"source":"journal","freshness":"unknown"},"admission":{"state":"unknown","reason":"proof_stale"}}}`,
		"relay":  `{"role":"relay","relay":{"reservations_state":"known","reservations":[{"host":"app.example.test","peer":"fixture-peer"}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			code, out, stderr, requests := runCLI(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.RequestURI() != "/api/v1/link/ingress" {
					t.Errorf("unexpected ingress request: %s %s", r.Method, r.URL)
				}
				writeJSON(w, http.StatusOK, body)
			}, "link", "ingress", "status")
			var got, want any
			if code != 0 || requests != 1 || stderr != "" || json.Unmarshal([]byte(out), &got) != nil || json.Unmarshal([]byte(body), &want) != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("exit %d, requests %d, stdout %q, stderr %q; want %s", code, requests, out, stderr, body)
			}
		})
	}
}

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
