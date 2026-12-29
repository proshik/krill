package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/builder"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/secret"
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
		if args[0] == "deploy" || args[0] == "up" {
			cmd.Env = append(cmd.Env, "PATH="+dir)
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		if strings.Contains(stdout.String()+stderr.String(), "write-canary") {
			t.Fatal("CLI disclosed an env value")
		}
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != exit || exit != 0 && (stdout.Len() != 0 || stderr.Len() == 0) {
			t.Fatalf("CLI %s: expected exit %d, got %v (stdout %d bytes, stderr %d bytes)", args[0], exit, err, stdout.Len(), stderr.Len())
		}
		return stdout.Bytes()
	}

	t.Run("application writes", func(t *testing.T) {
		secret.Init("cli-release-test")
		t.Cleanup(func() { secret.Init("") })
		f := runtimeServer(t)
		ctx := t.Context()
		id := i64(f.id)
		c, err := client.New(f.URL, f.write, "krill-cli/test")
		if err != nil {
			t.Fatal(err)
		}
		checkEnv := func(want string) {
			t.Helper()
			a, err := f.q.GetApplication(ctx, f.id)
			if err != nil || a.EnvText != want {
				t.Fatal("wrong saved env")
			}
		}
		for _, useCLI := range []bool{false, true} {
			for _, edit := range []struct{ action, arg, want string }{
				{"set", "MODE=write-canary café", "MODE=write-canary café"},
				{"set", "MODE=", "MODE="},
				{"rm", "MODE", ""},
			} {
				if useCLI {
					run(t, f.URL, f.write, "", 0, "env", edit.action, edit.arg, id)
				} else {
					_, value, _ := strings.Cut(edit.arg, "=")
					if err := c.SetEnv(ctx, id, "MODE", value, edit.action == "rm"); err != nil {
						t.Fatal("client env edit failed")
					}
				}
				checkEnv(edit.want)
			}
		}
		run(t, f.URL, f.write, "", 2, "env", "set", "MODE=write-canary\nBAD=x", id)
		checkEnv("")
		if rows, err := f.q.ListDeploymentsByApplication(ctx, f.id); err != nil || len(rows) != 0 {
			t.Fatal("env edit deployed the app")
		}

		// Skip local delivery. The CLI still probes a manifest; keep that probe offline.
		project := filepath.Join(dir, "krill.yaml")
		if err := os.WriteFile(project, []byte("app: Proj/production/web\nimage:\n  repository: nginx\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Remove(project); err != nil {
				t.Error(err)
			}
		})
		if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
		for _, cmd := range []string{"deploy", "up"} {
			if out := run(t, f.URL, f.write, "", 0, cmd, "--dry-run", "--skip-build", "--skip-push", "--tag", "preview"); !bytes.Contains(out, []byte("Dry run")) {
				t.Fatalf("%s did not preview local delivery", cmd)
			}
		}
		t.Run("explicit empty arguments", func(t *testing.T) {
			for _, args := range [][]string{
				{"remote-deploy"}, {"remote-deploy", ""},
				{"remote-deploy", id, "--tag", ""}, {"remote-deploy", id, "--tag="},
				{"remote-deploy", id, "--tag=", "--tag=v2"}, {"reload", ""},
			} {
				t.Run(strings.Join(args, " "), func(t *testing.T) {
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
						http.Error(w, "unexpected request", http.StatusBadRequest)
					}))
					defer srv.Close()
					run(t, srv.URL, f.write, "", 2, args...)
				})
			}
		})
		var restart client.ReloadResult
		if json.Unmarshal(run(t, f.URL, f.write, "", 0, "reload"), &restart) != nil || restart != (client.ReloadResult{Action: "restart", Status: "ok"}) {
			t.Fatal("reload without APP did not use the project target")
		}
		run(t, f.URL, f.write, "", 0, "deploy", "--tag", "v2", "--skip-build", "--skip-push", "--allow-missing-image", "--no-watch")
		rows, err := f.q.ListDeploymentSummariesByApplication(ctx, f.id)
		if err != nil || len(rows) != 1 {
			t.Fatal("CLI deploy did not queue one attempt")
		}
		first := rows[0].ID
		waitDeployment(t, f.q, first, "done")
		if a, err := f.q.GetApplication(ctx, f.id); err != nil || a.Tag != "v2" {
			t.Fatal("CLI tag not applied")
		}
		run(t, f.URL, f.write, "", 0, "env", "set", "MODE=next", id)
		var applied client.Accepted
		if json.Unmarshal(run(t, f.URL, f.write, "", 0, "apply-settings", id, "--expected-latest-deployment-id", i64(first)), &applied) != nil || applied.DeploymentID <= first {
			t.Fatal("invalid Apply receipt")
		}
		waitDeployment(t, f.q, applied.DeploymentID, "done")
		var rolled client.RollbackAccepted
		if json.Unmarshal(run(t, f.URL, f.write, "", 0, "rollback", id, i64(first), "--expected-latest-deployment-id", i64(applied.DeploymentID)), &rolled) != nil || rolled.SourceDeploymentID != first {
			t.Fatal("invalid Rollback receipt")
		}
		waitDeployment(t, f.q, rolled.DeploymentID, "done")
		checkEnv("")
		if res, err := c.Reload(ctx, id); err != nil || res != (client.ReloadResult{Action: "restart", Status: "ok"}) {
			t.Fatalf("restart: %+v, %v", res, err)
		}
		if err := c.Stop(ctx, id); err != nil {
			t.Fatal(err)
		}
		accepted, err := c.Deploy(ctx, id, "")
		if err != nil {
			t.Fatal(err)
		}
		waitDeployment(t, f.q, accepted.DeploymentID, "done")
		run(t, f.URL, f.write, "", 0, "stop", id)
		a, err := f.q.GetApplication(ctx, f.id)
		if err != nil || a.Tag != "v2" || a.Status != "idle" {
			t.Fatal("untagged deploy or Stop changed the wrong state")
		}
		source, err := f.q.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: a.EnvironmentID, Name: "source", Domain: "source.example.test", SourceType: "dockerfile", Port: 80})
		if err != nil {
			t.Fatal(err)
		}
		built, err := c.Rebuild(ctx, i64(source.ID))
		if err != nil {
			t.Fatal(err)
		}
		waitDeployment(t, f.q, built.DeploymentID, "done")
		var rebuilt client.Accepted
		if json.Unmarshal(run(t, f.URL, f.write, "", 0, "rebuild", i64(source.ID)), &rebuilt) != nil || rebuilt.DeploymentID <= built.DeploymentID {
			t.Fatal("missing rebuild receipt")
		}
		waitDeployment(t, f.q, rebuilt.DeploymentID, "done")
	})

	t.Run("stock deploy and restart receipts", func(t *testing.T) {
		eng := &reloadEngine{state: docker.ServiceState{Found: true, Desired: 1}}
		b := lifecycleBuilder{requests: make(chan builder.BuildRequest, 3)}
		f := lifecycleServer(t, eng, b, true)
		ctx := t.Context()
		f.dep.Start(ctx)
		e := &linkEnv{h: f.Config.Handler}
		call := linkMCP(t, e, f.write)
		const ref = "Proj/production/web"
		id := i64(f.id)
		var previous int64
		for _, op := range []string{"reload", "tag", "image", "dockerfile"} {
			verb, body, extra := "deploy", `{}`, ""
			args := []string{"remote-deploy", ref}
			switch op {
			case "reload":
				verb, args = "reload", []string{"reload", ref}
			case "tag":
				body, extra = `{"tag":"v2"}`, `,"tag":"v2"`
				args = []string{"remote-deploy", id, "--tag", "v2"}
			case "dockerfile":
				if _, err := f.pool.Exec(ctx, `UPDATE applications SET source_type='dockerfile', git_url='https://example.test/app.git' WHERE id=$1`, f.id); err != nil {
					t.Fatal(err)
				}
				run(t, f.URL, f.write, "", 2, "remote-deploy", id, "--tag", "wrong")
			}
			for _, via := range []string{"CLI", "REST", "MCP"} {
				var receipt []byte
				switch via {
				case "CLI":
					receipt = run(t, f.URL, f.write, "", 0, args...)
				case "REST":
					w := linkREST(e, f.write, "POST", "/apps/"+id+"/"+verb, body)
					if w.Code != 200 {
						t.Fatal(w.Code)
					}
					receipt = w.Body.Bytes()
				case "MCP":
					text, failed := call("krill_"+verb, `{"app":"`+ref+`"`+extra+`}`)
					if failed {
						t.Fatalf("MCP %s failed", op)
					}
					receipt = []byte(text)
				}
				if op == "reload" {
					var out map[string]string
					if json.Unmarshal(receipt, &out) != nil || len(out) != 2 || out["action"] != "restart" || out["status"] != "ok" {
						t.Fatalf("%s: expected restart without ID", via)
					}
					continue
				}
				var out api.DeployAccepted
				d := latestDeployment(t, f.q, f.id)
				if json.Unmarshal(receipt, &out) != nil || out.Status != "running" || out.DeploymentID != d.ID || d.ID <= previous || d.Trigger != "api" {
					t.Fatalf("%s %s: wrong attempt %+v", via, op, out)
				}
				previous = d.ID
				d = waitDeployment(t, f.q, d.ID, "done")
				if op == "dockerfile" {
					select {
					case req := <-b.requests:
						if req.DeployID != d.ID || req.NoCache || req.GitURL != "https://example.test/app.git" {
							t.Fatalf("%s: wrong build", via)
						}
					default:
						t.Fatalf("%s: no build", via)
					}
				} else if d.ImageTag != "nginx:v2" {
					t.Fatalf("%s %s: wrong image %s", via, op, d.ImageTag)
				}
			}
		}
		if rows, err := f.q.ListDeploymentSummariesByApplication(ctx, f.id); err != nil || len(rows) != 9 || eng.restarts.Load() != 3 {
			t.Fatal("expected three restarts and nine deployments", err)
		}
		var final client.DeploymentDetail
		if json.Unmarshal(run(t, f.URL, f.write, "", 0, "deployment", i64(previous), "--watch"), &final) != nil || final.ID != previous || final.Status != "done" {
			t.Fatal("watch did not return the accepted attempt")
		}
	})

	t.Run("refusals and lost submission", func(t *testing.T) {
		f := lifecycleServer(t, stoppedEngine{}, noopBuilder{}, true)
		id := i64(f.id)
		ctx := t.Context()
		read := issueAPIToken(t, f.q, f.uid, f.orgID, api.LevelRead)
		other, err := org.NewService(f.q).CreateOrg(ctx, f.uid, "Other")
		if err != nil {
			t.Fatal(err)
		}
		foreign := issueAPIToken(t, f.q, f.uid, other.ID, api.LevelWrite)
		run(t, f.URL, read, "", 6, "remote-deploy", id)
		run(t, f.URL, foreign, "", 2, "remote-deploy", id)
		run(t, f.URL, f.write, "", 2, "remote-deploy", id, "--tag", "other:v2")
		var posts atomic.Int32
		lost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.Config.Handler.ServeHTTP(w, r)
			if r.Method == "POST" {
				posts.Add(1)
				panic(http.ErrAbortHandler) // Drop the buffered receipt after admission.
			}
		}))
		defer lost.Close()
		run(t, lost.URL, f.write, "", 4, "remote-deploy", id, "--tag", "next")
		run(t, f.URL, f.write, "", 3, "remote-deploy", id, "--tag", "wrong")
		run(t, f.URL, f.write, "", 3, "reload", id)
		member, err := f.q.GetMembership(ctx, db.GetMembershipParams{OrganizationID: f.orgID, UserID: f.uid})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: member.ID, Role: "member"}); err != nil {
			t.Fatal(err)
		}
		run(t, f.URL, f.write, "", 6, "remote-deploy", id)
		run(t, f.URL, f.write, "", 6, "reload", id)
		if a, err := f.q.GetApplication(ctx, f.id); err != nil || a.Tag != "next" || posts.Load() != 1 {
			t.Fatal("wrong tag or replayed submission", err)
		}
		if rows, err := f.q.ListDeploymentSummariesByApplication(ctx, f.id); err != nil || len(rows) != 1 {
			t.Fatal("expected one accepted attempt", err)
		}
	})

	t.Run("no fixed or return-only deploy", func(t *testing.T) {
		f := runtimeServer(t)
		cfg := config.Config{AgentAPIEnabled: true}
		svc := api.NewService(f.q, installedIngressLogFixture{}, nil)
		svc.SetIngressDeploy(func(context.Context, db.Application, string) (int64, error) {
			t.Error("invoked special fixed deploy")
			return 73, nil
		})
		for _, h := range []http.Handler{
			server.InstalledIngressHTTP(f.pool, nil, &server.ClientIngressBackends{Config: cfg}, panel.Tokens{}, svc),
			server.IngressReturnHTTP(f.pool, cfg, api.NewService(f.q, nil, nil)),
		} {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/deploy") {
					t.Error("sent stock Deploy outside stock mode")
				}
				h.ServeHTTP(w, r)
			}))
			t.Cleanup(ts.Close)
			run(t, ts.URL, f.write, "", 2, "remote-deploy", i64(f.id), "--tag", "next")
			run(t, ts.URL, f.write, "", 2, "reload", i64(f.id))
		}
	})

	t.Run("literal application references", func(t *testing.T) {
		f := runtimeServer(t)
		ctx := t.Context()
		session, err := mcp.NewClient(&mcp.Implementation{Name: "refs", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: f.URL + "/mcp", DisableStandaloneSSE: true, HTTPClient: &http.Client{Transport: releaseTokenTransport(f.operator)},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		call := func(tool, ref string) []byte {
			t.Helper()
			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: map[string]string{"app": ref}})
			if err != nil || res.IsError || len(res.Content) != 1 {
				t.Fatalf("%s %q: %v", tool, ref, err)
			}
			return []byte(res.Content[0].(*mcp.TextContent).Text)
		}
		chain, err := f.q.GetApplicationChain(ctx, f.id)
		if err != nil {
			t.Fatal(err)
		}
		check := func(ref string) {
			t.Helper()
			for _, data := range [][]byte{call("krill_app_status", ref), run(t, f.URL, f.write, "", 0, "status", ref)} {
				var status api.AppStatus
				if json.Unmarshal(data, &status) != nil || status.ID != f.id || status.Path != ref && ref != i64(f.id) {
					t.Fatalf("wrong target for %q: %d %q", ref, status.ID, status.Path)
				}
			}
		}
		check(i64(f.id))
		for name := range strings.FieldsSeq("logs env deployments deploy rebuild reload stop domains db-links config domain-status link egress volumes ports healthcheck resources placement env-batch domain-settings apply-settings rollback") {
			if _, err := f.pool.Exec(ctx, `UPDATE applications SET name=$1 WHERE id=$2`, name, f.id); err != nil {
				t.Fatal(err)
			}
			check("Proj/production/" + name)
		}
		if err := org.NewService(f.q).RenameProject(ctx, chain.ProjectID, "."); err != nil {
			t.Fatal(err)
		}
		read := issueAPIToken(t, f.q, f.uid, f.orgID, api.LevelRead)
		run(t, f.URL, read, "", 6, "stop", "./production/missing")
		run(t, f.URL, f.write, "", 6, "placement", "./production/missing")
		seedBackupsOfEachKind(t, f.q, f.orgID, f.id)
		for _, name := range []string{".", "..", "%2F", "Ops + café%2F;?#", " Ops"} {
			if err := f.q.UpdateProjectName(ctx, db.UpdateProjectNameParams{ID: chain.ProjectID, Name: name}); err != nil {
				t.Fatal(err)
			}
			ref := name + "/production/rollback"
			check(ref)
			for _, data := range [][]byte{call("krill_list_backups", ref), run(t, f.URL, f.write, "", 0, "backups", "--app", ref)} {
				var backups []api.BackupInfo
				if json.Unmarshal(data, &backups) != nil || len(backups) != 1 || backups[0].Kind != "volume" {
					t.Fatalf("wrong backup filter for %q", ref)
				}
			}
			run(t, f.URL, f.write, "", 0, "env", "set", "MODE=ok", ref)
		}
	})

	t.Run("ambiguous application references", func(t *testing.T) {
		eng := &resolvingEngine{}
		f := placementServer(t, eng)
		ctx := t.Context()
		orgs := org.NewService(f.q)
		other, err := orgs.CreateOrg(ctx, f.uid, "Foreign")
		if err != nil {
			t.Fatal(err)
		}
		foreign := seedLookalike(t, f.q, other.ID, f.id, "foreign")
		const ref = "Proj/production/web"
		e := &linkEnv{h: f.Config.Handler}
		call := linkMCP(t, e, f.operator)
		checkID := func(arg string, want int64) {
			t.Helper()
			text, failed := call("krill_app_status", `{"app":"`+arg+`"}`)
			for _, data := range [][]byte{[]byte(text), run(t, f.URL, f.write, "", 0, "status", arg)} {
				var st api.AppStatus
				if failed || json.Unmarshal(data, &st) != nil || st.ID != want {
					t.Fatalf("%s: expected app %d", arg, want)
				}
			}
		}
		checkID(ref, f.id)
		for _, malformed := range []string{"Proj//web", "/production/web", "Proj/production/web/stop"} {
			if text, failed := call("krill_stop", `{"app":"`+malformed+`"}`); !failed || !strings.HasPrefix(text, "invalid:") {
				t.Fatalf("MCP accepted malformed reference %q: %s", malformed, text)
			}
			run(t, f.URL, f.write, "", 2, "stop", malformed)
		}
		second := seedLookalike(t, f.q, f.orgID, f.id, "second")
		checkID(i64(f.id), f.id)
		checkID(i64(second), second)
		run(t, f.URL, f.write, "", 2, "status", i64(foreign))
		before, err := f.q.GetApplication(ctx, f.id)
		if err != nil {
			t.Fatal(err)
		}
		for _, op := range []struct{ method, path, tool, body string }{
			{"GET", "/apps/" + ref, "krill_app_status", `{}`},
			{"GET", "/apps/" + ref + "/config", "krill_app_config", `{}`},
			{"GET", "/backups?app=" + ref, "krill_list_backups", `{}`},
			{"POST", "/apps/" + ref + "/deploy", "krill_deploy", `{"tag":"wrong"}`},
			{"POST", "/apps/" + ref + "/stop", "krill_stop", `{}`},
			{"POST", "/apps/" + ref + "/env", "krill_set_env", `{"key":"MODE","value":"wrong"}`},
			{"POST", "/apps/" + ref + "/domains", "krill_add_domain", `{"host":"new.example.test"}`},
			{"POST", "/apps/" + ref + "/db-links", "krill_link_database", `{"var":"DB_URL","server":"cache"}`},
			{"GET", "/apps/" + ref + "/placement", "krill_app_placement", `{}`},
			{"PUT", "/apps/" + ref + "/resources", "krill_set_resources", draft("rev", `"replicas":3`)},
		} {
			w := linkREST(e, f.operator, op.method, op.path, op.body)
			args := `{"app":"` + ref + `"` + strings.Replace(op.body, "{", ",", 1)
			if op.body == `{}` {
				args = `{"app":"` + ref + `"}`
			}
			text, failed := call(op.tool, args)
			if w.Code != 400 || !strings.Contains(w.Body.String(), "numeric") || !failed || !strings.HasPrefix(text, "invalid:") || !strings.Contains(text, "numeric") {
				t.Fatalf("%s: expected ambiguity with ID hint, REST %d, MCP %s", op.tool, w.Code, text)
			}
			assertAPIErrorCode(t, w, "invalid")
		}
		for _, cmd := range [][]string{{"config", ref}, {"stop", ref}, {"env", "set", "MODE=wrong", ref}, {"backups", "--app", ref}, {"init", "--app", ref}} {
			run(t, f.URL, f.write, "", 2, cmd...)
		}
		if deploys, scales := eng.counts(); deploys != 0 || scales != 0 {
			t.Fatal("ambiguous service write")
		}
		for _, id := range []int64{f.id, second, foreign} {
			a, err := f.q.GetApplication(ctx, id)
			if err != nil || a.EnvText != "" || id == f.id && a.Tag != before.Tag || id != f.id && a.Tag != "stable" {
				t.Fatal("changed target", id, err)
			}
			if rows, err := f.q.ListDeploymentsByApplication(ctx, id); err != nil || len(rows) != 0 {
				t.Fatal("queued deployment", id, err)
			}
		}
		listing := string(run(t, f.URL, f.write, "", 0, "--json=false", "apps"))
		if !strings.Contains(listing, "numeric id "+i64(f.id)) || !strings.Contains(listing, "numeric id "+i64(second)) {
			t.Fatal("missing numeric id hints for duplicate paths")
		}
		run(t, f.URL, f.write, "", 0, "init", "--app", i64(second))
		var selected api.AppStatus
		if json.Unmarshal(run(t, f.URL, f.write, "", 0, "status"), &selected) != nil || selected.ID != second {
			t.Fatal("chosen ID was not pinned")
		}
		if err := os.Remove(filepath.Join(dir, "krill.yaml")); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("application lookup DB failure", func(t *testing.T) {
		f := runtimeServer(t)
		e := &linkEnv{h: f.Config.Handler}
		id := i64(f.id)
		call := linkMCP(t, e, f.operator)
		if _, err := f.pool.Exec(t.Context(), `ALTER TABLE applications RENAME TO unavailable_apps`); err != nil {
			t.Fatal(err)
		}
		for _, ref := range []string{id, "Proj/production/web"} {
			for _, op := range []struct{ method, suffix, body string }{
				{"GET", "", ""}, {"GET", "/config", ""}, {"GET", "/placement", ""},
				{"PUT", "/healthcheck", draft("rev", `"command":"check"`)},
				{"PUT", "/resources", draft("rev", `"replicas":2`)},
			} {
				w := linkREST(e, f.operator, op.method, "/apps/"+ref+op.suffix, op.body)
				if w.Code != 500 {
					t.Errorf("%s%s: expected internal error, got %d", ref, op.suffix, w.Code)
					continue
				}
				assertAPIErrorCode(t, w, "internal")
			}
			if text, failed := call("krill_app_status", `{"app":"`+ref+`"}`); !failed || !strings.HasPrefix(text, "internal error,") {
				t.Errorf("%s: expected private MCP error", ref)
			}
			run(t, f.URL, f.write, "", 1, "status", ref)
		}
	})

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
				receipt = run(t, f.URL, f.write, "", 0, "reload", ref)
			}
			rows, err := f.q.ListDeploymentSummariesByApplication(t.Context(), f.id)
			if err != nil || len(rows) != 1 || rows[0].Trigger != "api" {
				t.Fatalf("expected exactly one API deployment: %v", err)
			}
			var out api.ReloadResult
			if json.Unmarshal(receipt, &out) != nil || out.Action != "deploy" || out.Status != "running" || out.DeploymentID != rows[0].ID {
				t.Fatal("reload receipt did not identify the queued deployment")
			}
			var history []client.Deployment
			if json.Unmarshal(run(t, f.URL, f.write, "", 0, "deployments", ref), &history) != nil || len(history) != 1 || history[0].ID != rows[0].ID {
				t.Fatal("CLI history does not identify the reload deployment")
			}
		})
	}
}
