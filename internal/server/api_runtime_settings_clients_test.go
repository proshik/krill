package server_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
)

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
