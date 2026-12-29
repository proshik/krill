package server_test

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestKrillCLISystemsRejectsAmbiguousWireResults(t *testing.T) {
	dir := t.TempDir()
	buildCLI(t, dir)
	rev := strings.Repeat("a", 64)
	const large = "9007199254740993"
	next := strings.Repeat("b", 64)
	receipt := fmt.Sprintf(`{"system_id":%s,"changed":true,"revision":%q}`, large, next)
	unchanged := fmt.Sprintf(`{"system_id":%s,"changed":false,"revision":%q}`, large, rev)
	const emptyGraph = `{"projects":[],"environments":[],"groups":[],"applications":[],"servers":[],"databases":[],"buckets":[],"links":[]}`
	changeArgs := []string{"delete-system", "12", large, "--confirm", "--expected-revision", rev}
	for _, tc := range []struct {
		name                          string
		args                          []string
		status, exit                  int
		body, path, query, diagnostic string
	}{
		{name: "decimal", args: []string{"topology", "--project-id=010"}, status: 200, body: emptyGraph, path: "/api/v1/topology", query: "project_id=10"},
		{name: "large project", args: []string{"topology", "--project-id=" + large}, status: 200, body: emptyGraph, path: "/api/v1/topology", query: "project_id=" + large},
		{name: "no filter", args: []string{"topology"}, status: 200, body: emptyGraph, path: "/api/v1/topology"},
		{name: "duplicate filter", args: []string{"topology", "--project-id=10", "--project-id=20"}, exit: 2},
		{name: "zero filter", args: []string{"topology", "--project-id=0"}, exit: 2},
		{name: "hex filter", args: []string{"topology", "--project-id=0x10"}, exit: 2},
		{name: "junk filter", args: []string{"topology", "--project-id=12x"}, exit: 2},
		{name: "receipt", args: changeArgs, status: 200, body: receipt, path: "/api/v1/systems/delete"},
		{name: "explicit unchanged", args: []string{"add-system-app", "12", large, "34", "--expected-revision", rev}, status: 200, body: unchanged, path: "/api/v1/systems/add"},
		{name: "contradictory unchanged delete", args: changeArgs, status: 200, body: unchanged, path: "/api/v1/systems/delete", exit: 4, diagnostic: "outcome unknown"},
		{name: "contradictory revision", args: changeArgs, status: 200, body: strings.Replace(receipt, next, rev, 1), path: "/api/v1/systems/delete", exit: 4, diagnostic: "outcome unknown"},
		{name: "null", args: changeArgs, status: 200, body: `null`, path: "/api/v1/systems/delete", exit: 4, diagnostic: "outcome unknown"},
		{name: "wrong target", args: changeArgs, status: 200, body: strings.Replace(receipt, large, "9007199254740992", 1), path: "/api/v1/systems/delete", exit: 4, diagnostic: "outcome unknown"},
		{name: "bad revision", args: changeArgs, status: 200, body: strings.Replace(receipt, next, "abc", 1), path: "/api/v1/systems/delete", exit: 4, diagnostic: "outcome unknown"},
		{name: "missing changed", args: changeArgs, status: 200, body: strings.Replace(receipt, `"changed":true,`, "", 1), path: "/api/v1/systems/delete", exit: 4, diagnostic: "outcome unknown"},
		{name: "duplicate changed", args: changeArgs, status: 200, body: strings.Replace(receipt, `"changed":true,`, `"changed":false,"changed":true,`, 1), path: "/api/v1/systems/delete", exit: 4, diagnostic: "outcome unknown"},
		{name: "null changed", args: changeArgs, status: 200, body: strings.Replace(receipt, "true", "null", 1), path: "/api/v1/systems/delete", exit: 4, diagnostic: "outcome unknown"},
		{name: "unexpected field", args: changeArgs, status: 200, body: strings.TrimSuffix(receipt, "}") + `,"diagnostic":"fixture-canary"}`, path: "/api/v1/systems/delete", exit: 4, diagnostic: "outcome unknown"},
		{name: "trailing JSON", args: changeArgs, status: 200, body: receipt + `{"message":"fixture-canary"}`, path: "/api/v1/systems/delete", exit: 4, diagnostic: "outcome unknown"},
		{name: "oversize receipt", args: changeArgs, status: 200, body: receipt + strings.Repeat(" ", 1<<20), path: "/api/v1/systems/delete", exit: 4, diagnostic: "outcome unknown"},
		{name: "proxy error", args: changeArgs, status: 502, body: "fixture-canary", path: "/api/v1/systems/delete", exit: 4, diagnostic: "outcome unknown"},
		{name: "write redirect", args: changeArgs, status: 307, body: "fixture-canary", path: "/api/v1/systems/delete", exit: 4, diagnostic: "outcome unknown"},
		{name: "schema error", args: []string{"environment-schema", "12"}, status: 502, body: "fixture-canary", path: "/api/v1/environments/12/schema", exit: 1},
		{name: "groups redirect", args: []string{"systems", "12"}, status: 302, body: "fixture-canary", path: "/api/v1/environments/12/systems", exit: 1},
		{name: "topology envelope", args: []string{"topology"}, status: 403, body: `{"code":"fixture-canary","message":"fixture-canary","request_id":"fixture-canary"}`, path: "/api/v1/topology", exit: 6},
		{name: "error masquerading as success", args: []string{"topology"}, status: 200, body: `{"message":"fixture-canary"}`, path: "/api/v1/topology", exit: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != tc.path || r.URL.RawQuery != tc.query {
					t.Errorf("unexpected request %s", r.URL.RequestURI())
				}
				w.Header().Set("Location", "/fixture-canary")
				if tc.status == 0 {
					w.WriteHeader(500)
					return
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			cmd := exec.CommandContext(t.Context(), filepath.Join(dir, "krill-cli"), append([]string{"--json"}, tc.args...)...)
			cmd.Dir = dir
			cmd.Env = []string{"HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "KRILL_TOKEN=synthetic", "KRILL_SERVER=" + server.URL}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.exit {
				t.Errorf("want exit %d, got %v", tc.exit, err)
			}
			if tc.exit == 0 && (!strings.Contains(stdout.String(), "{") || stderr.Len() != 0) || tc.exit != 0 && (stdout.Len() != 0 || stderr.Len() == 0) {
				t.Error("wrong stdout/stderr separation")
			}
			if strings.Contains(stdout.String()+stderr.String(), "fixture-canary") {
				t.Error("CLI leaked diagnostic from wire")
			}
			if !strings.Contains(stderr.String(), tc.diagnostic) {
				t.Error("missing outcome-unknown diagnostic")
			}
			want := int32(1)
			if tc.path == "" {
				want = 0
			}
			if got := calls.Load(); got != want {
				t.Errorf("want %d HTTP requests, got %d", want, got)
			}
			if tc.name == "receipt" && !strings.Contains(stdout.String(), large) {
				t.Error("receipt rounded the system ID")
			}
		})
	}
}
