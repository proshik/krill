package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/selfupdate"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/statebackup"
)

// TestKrillCLIClientAgainstTheServer drives krill-cli's client against the
// real router and handlers, so the answers the client tells apart — a
// missing app versus an operation the server lacks — are this server's
// actual answers, not the client tests' copies of them. Only the "current
// server" side can be run here; the older server's answers are pinned in
// internal/krillcli/client's tests.
func TestKrillCLIClientAgainstTheServer(t *testing.T) {
	h, q, orgSvc, _ := newDeployServer(t)
	fx := seedAPISuccessFixture(t, q, orgSvc)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := client.New(srv.URL, fx.token, "krill-cli/test")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	notOld := func(t *testing.T, err error) {
		t.Helper()
		var old *client.OldServerError
		if errors.As(err, &old) {
			t.Fatalf("a current server was taken for an older one: %v", err)
		}
	}

	who, err := c.Whoami(ctx)
	if err != nil || who.InstanceVersion() == "" {
		t.Fatalf("whoami: %+v, %v", who, err)
	}

	cfg, err := c.AppConfig(ctx, fx.path)
	if err != nil || cfg.ID != fx.appID {
		t.Fatalf("config: %+v, %v", cfg, err)
	}
	_, err = c.AppConfig(ctx, "proj/prod/typo")
	notOld(t, err)
	var ae *client.APIError
	if !errors.As(err, &ae) || !ae.IsNotFound() {
		t.Fatalf("config of a missing app: want 404, got %v", err)
	}

	if _, err := c.DomainStatus(ctx, fx.path); err != nil {
		t.Fatalf("domain status: %v", err)
	}

	if _, err := c.Backups(ctx, client.BackupFilter{Environment: "proj/prod"}); err != nil {
		t.Fatalf("backups: %v", err)
	}
	_, err = c.RunBackup(ctx, "database", 999999)
	notOld(t, err)
	if !errors.As(err, &ae) || !ae.IsNotFound() {
		t.Fatalf("run of a missing backup: want 404, got %v", err)
	}

	// The window filters probe whoami first; a current server passes, and
	// the read reaches the log handler of the right app.
	lines, err := c.Logs(ctx, fx.path, client.LogsQuery{Since: "10m", Contains: "x"})
	if err != nil {
		t.Fatalf("log window: %v", err)
	}
	if len(lines) != 0 {
		t.Fatalf("the no-op engine has no lines, got %+v", lines)
	}
	_, err = c.Logs(ctx, fx.path, client.LogsQuery{Since: "soon"})
	if !errors.As(err, &ae) || ae.HTTPStatus != 400 {
		t.Fatalf("a bad since must reach the handler and be refused there: %v", err)
	}

	// WaitLog is not driven here: this server's no-op engine has no log
	// stream to follow. Its answer's shape is pinned in the client's tests.

	_, err = c.DeploymentWait(ctx, 999999, 2*time.Second)
	if !errors.As(err, &ae) || !ae.IsNotFound() {
		t.Fatalf("wait on a missing deployment: want 404, got %v", err)
	}
}

func TestKrillCLISurface(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "krill-cli")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../cmd/krill-cli").CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v %s", err, out)
	}
	run := func(t *testing.T, url, token, stdin string, exit int, args ...string) []byte {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, append([]string{"--json"}, args...)...)
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader(stdin)
		cmd.Env = []string{"HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "KRILL_TOKEN=" + token, "KRILL_SERVER=" + url}
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != exit || exit != 0 && (stdout.Len() != 0 || stderr.Len() == 0) {
			t.Fatalf("CLI %v: expected exit %d, got %v (stdout %d bytes, stderr %d bytes)", args, exit, err, stdout.Len(), stderr.Len())
		}
		return stdout.Bytes()
	}

	t.Run("instance reads and live roles", func(t *testing.T) {
		e := newLinkServer(t, "192.0.2.10", func(s *server.Server, e *linkEnv) {
			c := selfupdate.NewChecker("owner/repo", 0, false)
			s.SetInstanceUpdates(c, selfupdate.NewUpdater(nil, c, "owner/repo", false, nil), e.pool)
			s.SetStateBackup(statebackup.New(e.pool, nil, statebackup.NewDBStore(e.q), "", false), true)
		}, withLinkAPI)
		ts := httptest.NewServer(e.h)
		defer ts.Close()
		const email = "instance@example.test"
		base, cookie, orgID := nodesOrg(t, e.q, e.orgSvc, email, "Surface")
		user, err := e.q.GetUserByEmail(t.Context(), email)
		if err != nil {
			t.Fatal(err)
		}
		member, err := e.q.GetMembership(t.Context(), db.GetMembershipParams{OrganizationID: orgID, UserID: user.ID})
		if err != nil {
			t.Fatal(err)
		}
		operator := issueAPIToken(t, e.q, user.ID, orgID, api.LevelOperator)
		call := linkMCP(t, e, operator)
		reads := []struct{ page, route, tool, cmd, field string }{
			{"/updates", "/updates", "krill_update_status", "update status", "current"},
			{"/krill-backups", "/state-backup", "krill_state_backup_overview", "state-backup status", "ready"},
			{"/link", "/link/ingress", "krill_link_ingress_status", "link ingress status", "role"},
		}
		for _, op := range reads {
			w := linkREST(e, operator, "GET", op.route, "")
			text, failed := call(op.tool, `{}`)
			cli := run(t, ts.URL, operator, "", 0, strings.Fields(op.cmd)...)
			var want, fromTool, fromCLI map[string]any
			if w.Code != 200 || failed || json.Unmarshal(w.Body.Bytes(), &want) != nil || want[op.field] == nil ||
				json.Unmarshal([]byte(text), &fromTool) != nil || json.Unmarshal(cli, &fromCLI) != nil ||
				!reflect.DeepEqual(want, fromTool) || !reflect.DeepEqual(want, fromCLI) {
				t.Fatalf("%s, %s and %s disagree on operator JSON", op.route, op.tool, op.cmd)
			}
		}
		deny := func(token string, invoke func(string, string) (string, bool)) {
			t.Helper()
			for _, op := range reads {
				if text, failed := invoke(op.tool, `{}`); !failed || !strings.HasPrefix(text, "forbidden:") {
					t.Errorf("%s did not refuse a non-operator", op.tool)
				}
				run(t, ts.URL, token, "", 6, strings.Fields(op.cmd)...)
			}
		}
		for _, level := range []api.Level{api.LevelWrite, api.LevelProvision} {
			token := issueAPIToken(t, e.q, user.ID, orgID, level)
			deny(token, linkMCP(t, e, token))
		}
		// A panel instance admin only needs membership. A bearer needs both
		// roles, even for inherited write and provision in the open session.
		for _, rights := range []struct {
			role  string
			admin bool
			page  int
		}{{"member", true, 200}, {"owner", false, 404}} {
			if err := e.q.UpdateMemberRole(t.Context(), db.UpdateMemberRoleParams{ID: member.ID, Role: rights.role}); err != nil {
				t.Fatal(err)
			}
			if err := e.q.SetUserAdmin(t.Context(), db.SetUserAdminParams{ID: user.ID, IsAdmin: rights.admin}); err != nil {
				t.Fatal(err)
			}
			for _, op := range reads {
				if got := getWithCookie(t, e.h, base+op.page, cookie).Code; got != rights.page {
					t.Errorf("panel %s for %s/admin=%t: got %d, want %d", op.page, rights.role, rights.admin, got, rights.page)
				}
			}
			deny(operator, call)
			for tool, args := range map[string]string{
				"krill_set_env":    `{"app":"1","key":"MODE","value":"worker"}`,
				"krill_create_app": `{"environment":"demo/test","name":"web","image":"nginx","port":80}`,
			} {
				if text, failed := call(tool, args); !failed || !strings.HasPrefix(text, "forbidden:") {
					t.Errorf("demoted operator retained %s", tool)
				}
			}
			text, failed := call("krill_whoami", `{}`)
			var who api.WhoamiResult
			if failed || json.Unmarshal([]byte(text), &who) != nil || who.OrgID != orgID || who.Role != rights.role || who.CanWrite {
				t.Fatal("demoted operator should retain only organization read")
			}
		}
	})

	t.Run("privileged app operations", func(t *testing.T) {
		f := placementServer(t, nodesEngine{live: []docker.SwarmNode{readyNode("A")}})
		id := i64(f.id)
		configRev := f.revision(t)
		placementRev := placementRequest(t, f, f.operator, id, "", 200).Revision
		for _, level := range []api.Level{api.LevelWrite, api.LevelProvision} {
			token := issueAPIToken(t, f.q, f.uid, f.orgID, level)
			call := linkMCP(t, &linkEnv{h: f.Config.Handler}, token)
			for _, op := range []struct{ tool, command, body string }{
				{"krill_set_volume", "set-volume", draft(configRev, `"action":"add","name":"data","mount_path":"/data"`)},
				{"krill_set_port", "set-port", draft(configRev, `"action":"add","host_port":2345,"container_port":80,"protocol":"tcp"`)},
				{"krill_set_healthcheck", "set-healthcheck", draft(configRev, `"command":"check"`)},
				{"krill_set_resources", "set-resources", draft(configRev, `"replicas":3`)},
				{"krill_app_placement", "placement", ""},
				{"krill_set_placement", "set-placement", draft(placementRev, `"mode":"pin","node_ids":["A"]`)},
			} {
				args := `{"app":"` + id + `"}`
				if op.body != "" {
					args = `{"app":"` + id + `",` + op.body[1:]
				}
				if text, failed := call(op.tool, args); !failed || !strings.HasPrefix(text, "forbidden:") {
					t.Errorf("%s should not grant %s", level, op.tool)
				}
				run(t, f.URL, token, op.body, 6, op.command, id)
			}
		}
		if f.revision(t) != configRev || placementRequest(t, f, f.operator, id, "", 200).Revision != placementRev {
			t.Fatal("refused agent calls changed the app")
		}
	})

	t.Run("rebuild refuses a running image without stopping it", func(t *testing.T) {
		f := placementServer(t, noopEngine{})
		e := &linkEnv{h: f.Config.Handler}
		if err := f.q.UpdateApplicationStatus(t.Context(), db.UpdateApplicationStatusParams{ID: f.id, Status: "running"}); err != nil {
			t.Fatal(err)
		}
		id := i64(f.id)
		w := linkREST(e, f.write, "POST", "/apps/"+id+"/rebuild", `{}`)
		var out struct{ Code string }
		if w.Code != 400 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Code != "invalid" {
			t.Fatalf("REST image rebuild: got %d %s, want 400 invalid", w.Code, out.Code)
		}
		if text, failed := linkMCP(t, e, f.write)("krill_rebuild", `{"app":"`+id+`"}`); !failed || !strings.HasPrefix(text, "invalid:") {
			t.Fatal("MCP image rebuild must be invalid")
		}
		run(t, f.URL, f.write, "", 2, "rebuild", id)
		app, err := f.q.GetApplication(t.Context(), f.id)
		if err != nil || app.Status != "running" {
			t.Fatalf("image app must remain running: %s, %v", app.Status, err)
		}
		if rows, err := f.q.ListDeploymentSummariesByApplication(t.Context(), f.id); err != nil || len(rows) != 0 {
			t.Fatalf("expected no deployments, got %d: %v", len(rows), err)
		}
	})

	for _, adapter := range []string{"REST", "MCP", "CLI"} {
		t.Run("reload stopped via "+adapter, func(t *testing.T) {
			f := placementServer(t, stoppedEngine{})
			e := &linkEnv{h: f.Config.Handler}
			other, err := org.NewService(f.q).CreateOrg(t.Context(), f.uid, "Other")
			if err != nil {
				t.Fatal(err)
			}
			foreign := issueAPIToken(t, f.q, f.uid, other.ID, api.LevelWrite)
			const ref = "Proj/production/web"
			var receipt []byte
			switch adapter {
			case "REST":
				w := linkREST(e, f.write, "POST", "/apps/"+ref+"/reload", `{}`)
				if w.Code != 200 {
					t.Fatalf("reload: %d", w.Code)
				}
				receipt = w.Body.Bytes()
			case "MCP":
				args := `{"app":"` + i64(f.id) + `"}`
				if text, failed := linkMCP(t, e, foreign)("krill_reload", args); !failed || !strings.HasPrefix(text, "not_found:") {
					t.Fatal("foreign MCP reload must be not_found")
				}
				text, failed := linkMCP(t, e, f.write)("krill_reload", args)
				if failed {
					t.Fatal("MCP reload failed")
				}
				receipt = []byte(text)
			case "CLI":
				run(t, f.URL, foreign, "", 2, "reload", i64(f.id))
				run(t, f.URL, f.write, "", 0, "reload", ref)
			}
			rows, err := f.q.ListDeploymentSummariesByApplication(t.Context(), f.id)
			if err != nil || len(rows) != 1 || rows[0].Trigger != "api" {
				t.Fatalf("expected exactly one API deployment: %v", err)
			}
			// KRL-103: CLI discards the receipt today. Check the effect, not that loss.
			if adapter != "CLI" {
				var out api.ReloadResult
				if json.Unmarshal(receipt, &out) != nil || out.Action != "deploy" || out.Status != "running" || out.DeploymentID != rows[0].ID {
					t.Fatal("reload receipt did not identify the queued deployment")
				}
			}
			var history []client.Deployment
			if json.Unmarshal(run(t, f.URL, f.write, "", 0, "deployments", ref), &history) != nil || len(history) != 1 || history[0].ID != rows[0].ID {
				t.Fatal("CLI history does not identify the reload deployment")
			}
		})
	}
}
