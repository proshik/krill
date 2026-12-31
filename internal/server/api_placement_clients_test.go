package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
)

type placementFault struct {
	docker.Engine
	failSet, failClear string
}

func (e *placementFault) NodeSetLabel(ctx context.Context, node, key, value string) error {
	if node == e.failSet {
		return errors.New("canary")
	}
	return e.Engine.NodeSetLabel(ctx, node, key, value)
}
func (e *placementFault) NodeDeleteLabel(ctx context.Context, node, key string) error {
	if node == e.failClear {
		return errors.New("canary")
	}
	return e.Engine.NodeDeleteLabel(ctx, node, key)
}

func TestPlacementClients(t *testing.T) {
	const a, b = "aaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbb"
	eng := &placementFault{Engine: nodesEngine{live: []docker.SwarmNode{readyNode(a), readyNode(b)}}, failSet: b}
	f := placementServer(t, eng)
	ctx := t.Context()
	dir := t.TempDir()
	bin := filepath.Join(dir, "krill-cli")
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", bin, "../../cmd/krill-cli").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	cli := func(ref, body string, want int) placementWire {
		t.Helper()
		name := "placement"
		if body != "" {
			name = "set-placement"
		}
		cmd := exec.CommandContext(ctx, bin, name, ref)
		cmd.Dir = dir
		cmd.Env = []string{"HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "KRILL_TOKEN=" + f.operator, "KRILL_SERVER=" + f.URL}
		var stdout, stderr bytes.Buffer
		cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(body), &stdout, &stderr
		err := cmd.Run()
		var out placementWire
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want || strings.Contains(stdout.String()+stderr.String(), "canary") || (want != 0 && (stdout.Len() != 0 || stderr.Len() == 0)) || (want == 0 && json.Unmarshal(stdout.Bytes(), &out) != nil) {
			t.Fatalf("%s: expected exit %d, %v", name, want, err)
		}
		return out
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "placement-test", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: f.URL + "/mcp", DisableStandaloneSSE: true, HTTPClient: &http.Client{Transport: releaseTokenTransport(f.operator)}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(ref, body, refusal string) placementWire {
		t.Helper()
		name, args := "krill_app_placement", `{"app":"`+ref+`"}`
		if body != "" {
			name, args = "krill_set_placement", args[:len(args)-1]+","+body[1:]
		}
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: json.RawMessage(args)})
		if err != nil || len(res.Content) != 1 {
			t.Fatalf("%s: %v", name, err)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		var out placementWire
		if strings.Contains(text, "canary") || res.IsError != (refusal != "") || !strings.HasPrefix(text, refusal) || !res.IsError && json.Unmarshal([]byte(text), &out) != nil {
			t.Fatalf("%s: expected %q", name, refusal)
		}
		return out
	}
	id := i64(f.id)
	chain, err := f.q.GetApplicationChain(ctx, f.id)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".", ".."} {
		if err := f.q.UpdateProjectName(ctx, db.UpdateProjectNameParams{ID: chain.ProjectID, Name: name}); err != nil {
			t.Fatal(err)
		}
		path := name + "/production/web"
		if cli(path, "", 0).ID != f.id || call(path, "", "").ID != f.id {
			t.Fatal("literal project name did not resolve")
		}
	}
	const project = "Ops%3B; café"
	if err := f.q.UpdateProjectName(ctx, db.UpdateProjectNameParams{ID: chain.ProjectID, Name: project}); err != nil {
		t.Fatal(err)
	}
	ref := project + "/production/web"
	before := placementRequest(t, f, f.operator, id, "", 200)
	if cli(ref, "", 0).Revision != before.Revision || call(ref, "", "").Revision != before.Revision {
		t.Fatal("GET parity")
	}
	const selection = `"mode":"global","node_ids":["` + a + `","` + b + `"]`
	body := draft(before.Revision, selection)
	partial := call(id, body, "")
	if partial.Mode != "global" || partial.Sync == nil || partial.Sync.Status != "partial" || !slices.Equal(partial.Sync.Set, []string{a}) || !slices.Equal(partial.Sync.Failed, []string{b}) {
		t.Fatal("missing partial receipt", partial)
	}
	call(id, body, "conflict:")
	cli(ref, body, 3)
	bad := draft(partial.Revision, selection+`,"mode":"canary"`)
	call(id, bad, "invalid:")
	cli(id, bad, 2)
	eng.failSet = ""
	saved := cli(ref, draft(partial.Revision, selection), 0)
	if saved.Sync == nil || saved.Sync.Status != "complete" || !slices.Equal(saved.Sync.Set, []string{a, b}) || saved.Revision != placementRequest(t, f, f.operator, id, "", 200).Revision {
		t.Fatal("repair failed", saved)
	}
	eng.failClear = b
	moved := cli(id, draft(saved.Revision, `"mode":"pin","node_ids":["`+a+`"]`), 0)
	if moved.Sync == nil || moved.Sync.Status != "partial" || !slices.Equal(moved.Sync.Failed, []string{b}) || !slices.Equal(moved.Sync.Skipped, []string{a}) {
		t.Fatal("added before clearing", moved)
	}
	if rows, err := f.q.ListDeploymentSummariesByApplication(ctx, f.id); err != nil || len(rows) != 0 {
		t.Fatal("save deployed", err)
	}
	call("99999", body, "not_found:")
	cli("99999", "", 2)
	if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: f.uid}); err != nil {
		t.Fatal(err)
	}
	call(id, "", "forbidden:")
	call(id, body, "forbidden:")
	if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: f.uid, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	m, err := f.q.GetMembership(ctx, db.GetMembershipParams{OrganizationID: f.orgID, UserID: f.uid})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: m.ID, Role: "member"}); err != nil {
		t.Fatal(err)
	}
	revokedCall := `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"krill_set_placement","arguments":{"app":"99999",` + body[1:] + `}}`
	if code, _ := mcpCall(t, f.Config.Handler, f.operator, session.ID(), revokedCall); code != http.StatusUnauthorized {
		t.Fatalf("revoked MCP PAT: %d", code)
	}
	cli(id, body, 6)
}
