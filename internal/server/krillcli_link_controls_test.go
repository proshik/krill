package server_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/krillcli/cliconfig"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/server"
)

func linkControlsBinary(t *testing.T) string {
	t.Helper()
	if bin := os.Getenv("KRL102_TEST_CLI"); bin != "" {
		return bin
	}
	bin := filepath.Join(t.TempDir(), "krill-cli")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../cmd/krill-cli").CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v %s", err, out)
	}
	return bin
}

func linkControlsHome(t *testing.T, contexts map[string]cliconfig.Context) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv(cliconfig.EnvHome, home)
	if err := cliconfig.Save(&cliconfig.Store{Contexts: contexts}); err != nil {
		t.Fatal(err)
	}
	return home
}

func linkControlsRun(t *testing.T, bin, home string, exit int, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), bin, args...)
	cmd.Env = []string{"HOME=" + home, cliconfig.EnvHome + "=" + home}
	var out, diagnostic bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &diagnostic
	err := cmd.Run()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != exit {
		t.Fatalf("CLI exit %v, want %d (diagnostic %q)", err, exit, diagnostic.String())
	}
	return out.Bytes()
}

func TestKrillCLILinkControlsRejectMalformedOrUnsafeReplies(t *testing.T) {
	bin := linkControlsBinary(t)
	const canary = "fixture-canary"
	const appOK = `{"connected":false,"saved":null,"offered":[],"pending":false}`
	for _, tc := range []struct {
		name, path, body string
		status           int
		ok               bool
	}{
		{"status null", "/link", `null`, 200, false},
		{"status missing role", "/link", `{}`, 200, false},
		{"status duplicate escaped field", "/link", `{"role":"off","\u0072ole":"off"}`, 200, false},
		{"status duplicate nested field", "/link", `{"role":"client","client":{"state":"unpaired","STATE":"unpaired"}}`, 200, false},
		{"status missing client", "/link", `{"role":"client"}`, 200, false},
		{"status partial peer", "/link", `{"role":"relay","peers":[{"name":"peer-a","certificate":{"sha256":"test","not_after":"2027-01-01T00:00:00Z"}}]}`, 200, false},
		{"status invalid list element", "/link", `{"role":"relay","destinations":[null]}`, 200, false},
		{"status oversized", "/link", strings.Repeat(" ", 128<<10) + `{"role":"off"}`, 200, false},
		{"status empty omitted lists", "/link", `{"role":"relay","link_host":"relay.example.test"}`, 200, true},
		{"app status null", "/apps/10/link", `null`, 200, false},
		{"app status concatenated partial objects", "/apps/10/link", `{"pending":false}{}`, 200, false},
		{"app status missing saved", "/apps/10/link", `{"connected":false,"offered":[],"pending":false}`, 200, false},
		{"app status trailing object", "/apps/10/link", appOK + `{}`, 200, false},
		{"app status nil and empty lists", "/apps/10/link", appOK, 200, true},
		{"status unexpected success status", "/link", `{"role":"off"}`, 201, false},
		{"status proxy body", "/link", canary, 502, false},
		{"status redirect location", "/link", "", 307, false},
		{"status arbitrary error fields", "/link", `{"code":"` + canary + `","message":"` + canary + `","request_id":"` + canary + `"}`, 403, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1"+tc.path {
					t.Error("unexpected request or followed redirect")
				}
				if tc.status == 307 {
					w.Header().Set("Location", "/"+canary)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			home := linkControlsHome(t, map[string]cliconfig.Context{"fixture": {Server: srv.URL, Token: "fixture"}})
			args := []string{"--context", "fixture", "link", "status"}
			if tc.path != "/link" {
				args = []string{"--context", "fixture", "link", "app", "status", "10"}
			}
			cmd := exec.CommandContext(t.Context(), bin, args...)
			cmd.Env = []string{"HOME=" + home, cliconfig.EnvHome + "=" + home}
			var out, diagnostic bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &diagnostic
			err := cmd.Run()
			if (err == nil) != tc.ok || !tc.ok && (out.Len() != 0 || diagnostic.Len() == 0) {
				t.Error("wrong exit or output for Link reply")
			}
			if bytes.Contains(out.Bytes(), []byte(canary)) || bytes.Contains(diagnostic.Bytes(), []byte(canary)) {
				t.Error("CLI disclosed response data in diagnostics")
			}
		})
	}
}

func TestKrillCLILinkControlsReadPrivilegesAndModes(t *testing.T) {
	bin := linkControlsBinary(t)
	e := newLinkServer(t, "198.51.100.10", withLinkAPI)
	const email = "operator@example.test"
	token, oid := linkOperatorToken(t, e, email)
	_, _, appOrg, app := egressOrg(t, e, "app-admin@example.test")
	ctx := t.Context()
	if err := e.link.SetClient(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.link.SetGrant(ctx, appOrg, true); err != nil {
		t.Fatal(err)
	}
	admin, err := e.q.GetUserByEmail(ctx, "app-admin@example.test")
	if err != nil {
		t.Fatal(err)
	}
	appToken := issueAPIToken(t, e.q, admin.ID, appOrg, api.LevelRead)
	operator, err := e.q.GetUserByEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	member, err := e.q.GetMembership(ctx, db.GetMembershipParams{UserID: operator.ID, OrganizationID: oid})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(e.h)
	defer ts.Close()
	contexts := map[string]cliconfig.Context{
		"op":  {Server: ts.URL, Token: token, Level: "read"},
		"app": {Server: ts.URL, Token: appToken},
	}
	for _, level := range []api.Level{api.LevelRead, api.LevelWrite, api.LevelProvision} {
		contexts[string(level)] = cliconfig.Context{Server: ts.URL, Token: issueAPIToken(t, e.q, operator.ID, oid, level), Level: "operator"}
	}
	home := linkControlsHome(t, contexts)
	compare := func(credential, path, tool, params string, args ...string) {
		t.Helper()
		rest := linkREST(e, credential, http.MethodGet, path, "")
		mcp, failed := linkMCP(t, e, credential)(tool, params)
		cli := linkControlsRun(t, bin, home, 0, args...)
		var values [3]any
		for i, raw := range [][]byte{rest.Body.Bytes(), []byte(mcp), cli} {
			if rest.Code != 200 || failed || json.Unmarshal(raw, &values[i]) != nil || !reflect.DeepEqual(values[0], values[i]) {
				t.Fatalf("REST/MCP/CLI payloads differ for %s", path)
			}
		}
	}
	compare(token, "/link", "krill_link_status", `{}`, "--context", "op", "link", "status")
	compare(appToken, "/apps/"+i64(app)+"/link", "krill_app_link", `{"app":"`+i64(app)+`"}`, "--context", "app", "link", "app", "status", i64(app))
	for _, name := range []string{"read", "write", "provision"} {
		linkControlsRun(t, bin, home, 6, "--context", name, "link", "status")
	}
	call := linkMCP(t, e, token)
	for _, r := range []struct {
		role     string
		instance bool
	}{{"member", true}, {"owner", false}} {
		if err := e.q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: member.ID, Role: r.role}); err != nil {
			t.Fatal(err)
		}
		if err := e.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: operator.ID, IsAdmin: r.instance}); err != nil {
			t.Fatal(err)
		}
		linkControlsRun(t, bin, home, 6, "--context", "op", "link", "status")
		assertRoleRevokedPAT(t, e, token, call)
		token = issueAPIToken(t, e.q, operator.ID, oid, api.LevelOperator)
		call = linkMCP(t, e, token)
		contexts["op"] = cliconfig.Context{Server: ts.URL, Token: token, Level: "operator"}
		home = linkControlsHome(t, contexts)
		linkControlsRun(t, bin, home, 6, "--context", "op", "link", "status")
		if text, failed := call("krill_link_status", `{}`); !failed || !strings.HasPrefix(text, "forbidden:") {
			t.Fatal("existing MCP session did not see a demotion")
		}
	}
	if err := e.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: operator.ID, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	if err := e.link.SetGrant(ctx, oid, true); err != nil {
		t.Fatal(err)
	}
	linkControlsRun(t, bin, home, 2, "--context", "op", "link", "app", "status", i64(app))
	if err := e.link.SetGrant(ctx, appOrg, false); err != nil {
		t.Fatal(err)
	}
	linkControlsRun(t, bin, home, 2, "--context", "app", "link", "app", "status", i64(app))
	cfg := config.Config{AgentAPIEnabled: true}
	for name, h := range map[string]http.Handler{
		"fixed":       server.InstalledIngressHTTP(e.pool, nil, &server.ClientIngressBackends{Config: cfg}, panel.Tokens{}, api.NewService(e.q, nil, nil)),
		"return-only": server.IngressReturnHTTP(e.pool, cfg, api.NewService(e.q, nil, nil)),
		"api-off":     newLinkServer(t, "").h,
	} {
		t.Run(name, func(t *testing.T) {
			route := httptest.NewServer(h)
			defer route.Close()
			home := linkControlsHome(t, map[string]cliconfig.Context{"op": {Server: route.URL, Token: token}})
			linkControlsRun(t, bin, home, 2, "--context", "op", "link", "status")
			linkControlsRun(t, bin, home, 2, "--context", "op", "link", "app", "status", i64(app))
		})
	}
}
