package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"golang.org/x/sys/unix"
)

func TestConditionalSavesRESTAndMCP(t *testing.T) {
	f := placementServer(t, nodesEngine{live: []docker.SwarmNode{readyNode("A")}})
	ctx := t.Context()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "draft-test", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: f.URL + "/mcp", DisableStandaloneSSE: true, HTTPClient: &http.Client{Transport: releaseTokenTransport(f.operator)}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	for _, tc := range []struct{ section, fields, replicas string }{
		{"healthcheck", `"command":"check"`, "2"},
		{"placement", `"mode":"pin","node_ids":["A"]`, "3"},
	} {
		rev := f.revision(t)
		expected := rev
		if tc.section == "placement" {
			expected = placementRequest(t, f, f.operator, i64(f.id), "", 200).Revision
			f.request(t, f.operator, tc.section, draft(rev, tc.fields), 409)
		}
		body := draft(expected, tc.fields)
		req, err := http.NewRequestWithContext(ctx, "PUT", f.URL+"/api/v1/apps/"+i64(f.id)+"/"+tc.section, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+f.operator)
		done := make(chan int, 1)
		go func() {
			res, err := f.Client().Do(req)
			if err != nil {
				done <- 0
				return
			}
			defer res.Body.Close()
			done <- res.StatusCode
		}()
		args := draft(rev, `"app":"Proj/production/web","replicas":`+tc.replicas)
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "krill_set_resources", Arguments: json.RawMessage(args)})
		status := <-done
		if err != nil || len(res.Content) != 1 {
			t.Fatal("MCP call failed", err)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		if status == 200 {
			if !res.IsError || !strings.HasPrefix(text, "conflict:") {
				t.Fatal("MCP did not report conflict")
			}
		} else {
			var saved api.RuntimeSaved
			if status != 409 || res.IsError || json.Unmarshal([]byte(text), &saved) != nil || saved.ID != f.id || saved.Revision != f.revision(t) {
				t.Fatalf("expected one winner, REST %d", status)
			}
		}
		f.request(t, f.operator, tc.section, body, 409)
	}
}

func TestDraftCLIProxy(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "krill-cli")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../cmd/krill-cli").CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v %s", err, out)
	}
	t.Run("interrupt before EOF", func(t *testing.T) {
		proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Error("sent a draft before EOF")
		}))
		defer proxy.Close()
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()
		if _, err := io.WriteString(w, `{"command":"canary"}`); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, "set-healthcheck", "17")
		cmd.Dir = dir
		cmd.Env = []string{"HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "KRILL_TOKEN=canary", "KRILL_SERVER=" + proxy.URL}
		var stdout, stderr bytes.Buffer
		cmd.Stdin, cmd.Stdout, cmd.Stderr = r, &stdout, &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if cmd.ProcessState == nil {
				cancel()
				_ = cmd.Wait()
			}
		}()
		// Wait for the child to consume the bytes, not a guessed startup delay.
		poll := []unix.PollFd{{Fd: int32(r.Fd()), Events: unix.POLLIN}}
		for {
			n, err := unix.Poll(poll, 0)
			if err != nil || ctx.Err() != nil {
				t.Fatal("CLI did not read stdin", err, ctx.Err())
			}
			if n == 0 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != 1 || stdout.Len() != 0 || stderr.Len() == 0 || strings.Contains(stderr.String(), "canary") {
			t.Fatal("CLI did not stop safely on first interrupt", err)
		}
	})
	const raw = ` {"command":"canary <test>", "command":"check"} `
	for _, tc := range []struct {
		command      string
		status, exit int
		code         string
	}{
		{"set-healthcheck", 409, 3, "conflict"},
		{"set-resources", 429, 2, "rate_limited"},
		{"set-placement", 503, 1, "unavailable"},
		{"set-volume", 307, 1, ""},
		{"set-resources", 200, 1, ""},
	} {
		t.Run(tc.command+http.StatusText(tc.status), func(t *testing.T) {
			calls := 0
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				data, err := io.ReadAll(r.Body)
				if err != nil || string(data) != raw {
					t.Error("CLI changed original JSON")
				}
				w.Header().Set("Location", "/canary")
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(tc.status)
				if tc.status == 200 {
					_, _ = io.WriteString(w, `{"id":17,"revision":"`+strings.Repeat("a", 64)+`"} canary`)
					return
				}
				_, _ = io.WriteString(w, `{"code":"`+tc.code+`","message":"canary","request_id":"host.example.test/abcdEF1234-000789"}`)
			}))
			cmd := exec.CommandContext(t.Context(), bin, tc.command, "17")
			cmd.Dir = dir
			cmd.Env = []string{"HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "KRILL_TOKEN=canary", "KRILL_SERVER=" + proxy.URL}
			var stdout, stderr bytes.Buffer
			cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(raw), &stdout, &stderr
			err := cmd.Run()
			proxy.Close()
			if calls != 1 || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.exit || stdout.Len() != 0 || stderr.Len() == 0 || strings.Contains(stderr.String(), "canary") {
				t.Fatalf("unexpected output, retry or exit: %v", err)
			}
			if tc.code != "" && (!strings.Contains(stderr.String(), tc.code) || !strings.Contains(stderr.String(), "abcdEF1234-000789") || !strings.Contains(stderr.String(), "Retry-After: 7")) {
				t.Error("missing safe error metadata")
			}
		})
	}
}

func TestRuntimeSettingsClients(t *testing.T) {
	f := runtimeServer(t)
	ctx := t.Context()
	dir := t.TempDir()
	bin := filepath.Join(dir, "krill-cli")
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", bin, "../../cmd/krill-cli").CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v %s", err, out)
	}
	cli := func(token, command, body string, want int) string {
		t.Helper()
		args := append(strings.Fields(command), i64(f.id), "--json")
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Dir = dir
		cmd.Env = []string{"HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "KRILL_TOKEN=" + token, "KRILL_SERVER=" + f.URL}
		cmd.Stdin = strings.NewReader(body)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		if strings.Contains(stdout.String()+stderr.String(), "canary") {
			t.Fatal("input in CLI output")
		}
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want || want != 0 && stdout.Len() != 0 || want == 0 && !json.Valid(stdout.Bytes()) {
			t.Fatalf("%s: want exit %d: %v %s", command, want, err, stderr.String())
		}
		return stdout.String()
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "settings-test", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: f.URL + "/mcp", DisableStandaloneSSE: true, HTTPClient: &http.Client{Transport: releaseTokenTransport(f.operator)}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(tool, fields, refusal string) string {
		t.Helper()
		raw := `{"app":"` + i64(f.id) + `"` + fields + `}`
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "krill_" + tool, Arguments: json.RawMessage(raw)})
		if err != nil || len(res.Content) != 1 {
			t.Fatalf("MCP %s failed: %v", tool, err)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		if strings.Contains(text, "canary") || res.IsError != (refusal != "") || !strings.HasPrefix(text, refusal) {
			t.Fatalf("unexpected MCP result for %s (want %q)", tool, refusal)
		}
		return text
	}
	var cfg api.AppConfig
	if json.Unmarshal([]byte(call("app_config", "", "")), &cfg) != nil || cfg.Revision != f.revision(t) {
		t.Fatal("MCP config differs from REST")
	}
	rev := cfg.Revision
	for _, step := range []struct{ tool, cmd, first, second string }{
		{"set_volume", "set-volume", `"action":"add","name":"data","mount_path":"/data"`, `"action":"detach","name":"data"`},
		{"set_port", "set-port", `"action":"add","host_port":2000,"container_port":4000,"protocol":"udp"`, `"action":"remove","host_port":2000,"protocol":"udp"`},
		{"set_healthcheck", "set-healthcheck", `"command":"check canary","timeout":"3s"`, `"command":""`},
		{"batch_env", "env batch", `"edits":[{"key":"A","value":"canary"},{"key":"B","value":"x"}]`, `"edits":[{"key":"A","remove":true},{"key":"B","value":"canary café \ud834\udd1e \\ud800"}]`},
	} {
		token := f.operator
		if step.tool == "batch_env" {
			token = f.write
		}
		args := `,"expected_revision":"` + rev + `",` + step.first
		var result api.RuntimeSaved
		if json.Unmarshal([]byte(call(step.tool, args, "")), &result) != nil || result.ID != f.id || result.Revision == rev || result.Revision != f.revision(t) {
			t.Fatalf("%s result differs from REST", step.tool)
		}
		call(step.tool, args, "conflict:")
		cli(token, step.cmd, draft(rev, step.second), 3)
		rev = result.Revision
		if json.Unmarshal([]byte(cli(token, step.cmd, draft(rev, step.second), 0)), &result) != nil || result.Revision == rev || result.Revision != f.revision(t) {
			t.Fatalf("%s result differs from REST", step.cmd)
		}
		rev = result.Revision
	}
	cli(f.write, "set-healthcheck", draft(rev, `"command":"canary"`), 6)
	cli(f.operator, "set-healthcheck", `{"command":"canary"`, 2)
	cli(f.operator, "set-healthcheck", draft(rev, `"command":"canary","command":"check"`), 2)
	cli(f.operator, "set-healthcheck", draft(rev, `"command":"canary"`)+strings.Repeat(" ", api.RuntimeBodyLimit), 2)
	cli(f.operator, "env batch", draft(rev, `"edits":[{"key":"A","value":"canary\n"}]`), 2)
	call("set_healthcheck", `,"expected_revision":"`+rev+`","command":{"canary":0}`, "invalid:")
	if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: f.uid}); err != nil {
		t.Fatal(err)
	}
	call("set_healthcheck", `,"expected_revision":"`+rev+`","command":"canary"`, "forbidden:")
	cfg = api.AppConfig{}
	if json.Unmarshal([]byte(cli(f.write, "config", "", 0)), &cfg) != nil || cfg.Revision != rev || cfg.Healthcheck.Configured || len(cfg.Ports)+len(cfg.Volumes) != 0 {
		t.Fatal("CLI config does not reflect saved settings")
	}
	a, err := f.q.GetApplication(ctx, f.id)
	if err != nil || a.EnvText != "B=canary café \U0001D11E \\ud800" || a.HealthcheckCmd != nil || a.HealthcheckTimeout != nil {
		t.Fatal("unexpected database settings", err)
	}
}
