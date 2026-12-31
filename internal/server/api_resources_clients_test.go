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
	"github.com/proshik/krill/internal/krillcli/client"
)

func TestResourcesEscapedReference(t *testing.T) {
	f := runtimeServer(t)
	ctx := t.Context()
	chain, err := f.q.GetApplicationChain(ctx, f.id)
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.New(f.URL, f.operator, "resources-test")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Ops;EU", "Ops%3BEU", "Ops; café", ".", ".."} {
		if err := f.q.UpdateProjectName(ctx, db.UpdateProjectNameParams{ID: chain.ProjectID, Name: name}); err != nil {
			t.Fatal(err)
		}
		ref := name + "/production/web"
		cfg, err := c.AppConfig(ctx, ref)
		if err != nil || cfg.ID != f.id {
			t.Fatalf("config for %q: %v", name, err)
		}
		saved, err := c.SaveResources(ctx, ref, []byte(draft(cfg.Revision, `"replicas":2`)))
		if err != nil || saved.ID != f.id {
			t.Fatalf("save for %q: %v", name, err)
		}
	}
}

func TestResourcesClients(t *testing.T) {
	f := runtimeServer(t)
	ctx := t.Context()
	dir := t.TempDir()
	bin := filepath.Join(dir, "krill-cli")
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", bin, "../../cmd/krill-cli").CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v %s", err, out)
	}
	cli := func(token, ref, body string, want int) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, bin, "set-resources", ref)
		cmd.Dir = dir
		cmd.Env = []string{"HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "KRILL_TOKEN=" + token, "KRILL_SERVER=" + f.URL}
		var stdout, stderr bytes.Buffer
		cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(body), &stdout, &stderr
		err := cmd.Run()
		if strings.Contains(stdout.String()+stderr.String(), "canary") {
			t.Fatal("input in CLI output")
		}
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want || (want != 0 && (stdout.Len() != 0 || stderr.Len() == 0)) || (want == 0 && !json.Valid(stdout.Bytes())) {
			t.Fatalf("expected exit %d: %v %s", want, err, stderr.String())
		}
		return stdout.String()
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "resources-test", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: f.URL + "/mcp", DisableStandaloneSSE: true, HTTPClient: &http.Client{Transport: releaseTokenTransport(f.operator)}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(ref, body, refusal string) string {
		t.Helper()
		args := `{"app":"` + ref + `",` + body[1:]
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "krill_set_resources", Arguments: json.RawMessage(args)})
		if err != nil || len(res.Content) != 1 {
			t.Fatalf("MCP failed: %v", err)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		if strings.Contains(text, "canary") || res.IsError != (refusal != "") || !strings.HasPrefix(text, refusal) {
			t.Fatalf("unexpected MCP response, wanted %q", refusal)
		}
		return text
	}
	check := func(raw string) string {
		t.Helper()
		var out api.RuntimeSaved
		if json.Unmarshal([]byte(raw), &out) != nil || out.ID != f.id || out.Revision != f.revision(t) {
			t.Fatal("receipt disagrees with REST")
		}
		return out.Revision
	}
	id := i64(f.id)
	body := draft(f.revision(t), `"replicas":3,"cpu_limit":"0.5"`)
	cli(f.write, id, body, 6)
	cli(f.operator, id, `{"replicas":"canary"`, 2)
	rev := check(call(id, body, ""))
	call(id, body, "conflict:")
	cli(f.operator, id, body, 3)
	bad := draft(rev, `"memory_limit":"canary"`)
	call(id, bad, "invalid:")
	cli(f.operator, id, bad, 2)
	patch := draft(rev, `"restart_condition":"none","restart_max_attempts":0`)
	call("99999", patch, "not_found:")
	cli(f.operator, "99999", patch, 2)
	rev = check(cli(f.operator, "Proj/production/web", patch, 0))
	var cfg api.AppConfig
	if json.Unmarshal(f.request(t, f.write, "config", "", 200), &cfg) != nil || cfg.Resources.Replicas != 3 || cfg.Resources.CPULimit != "0.5" || cfg.Resources.RestartCondition != "none" {
		t.Fatal("MCP/CLI saved state differs from REST")
	}
	patch = draft(rev, `"replicas":1`)
	if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: f.uid}); err != nil {
		t.Fatal(err)
	}
	call(id, patch, "forbidden:")
	if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: f.uid, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	read := issueAPIToken(t, f.q, f.uid, f.orgID, api.LevelRead)
	m, err := f.q.GetMembership(ctx, db.GetMembershipParams{OrganizationID: f.orgID, UserID: f.uid})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: m.ID, Role: "member"}); err != nil {
		t.Fatal(err)
	}
	revokedCall := `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"krill_set_resources","arguments":{"app":"99999",` + patch[1:] + `}}`
	if code, _ := mcpCall(t, f.Config.Handler, f.operator, session.ID(), revokedCall); code != http.StatusUnauthorized {
		t.Fatalf("revoked MCP PAT: %d", code)
	}
	cli(f.operator, id, patch, 6)
	f.request(t, f.operator, "resources", patch, 401)
	var after struct {
		Revision string `json:"revision"`
	}
	if json.Unmarshal(f.request(t, read, "config", "", 200), &after) != nil || after.Revision != rev {
		t.Fatal("role revocation did not block writes or ordinary read was lost")
	}
}
