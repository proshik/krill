//go:build integration

package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/swarm"
	dockerclient "github.com/docker/docker/client"
	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/oplock"
	"github.com/proshik/krill/internal/secret"
	"github.com/testcontainers/testcontainers-go/network"
)

type dbInstanceFixtureEngine struct {
	docker.Engine
	docker.DBInstanceEngine
	afterImage       func(context.Context) error
	terminalRollback bool
}

func (e *dbInstanceFixtureEngine) InspectDBInstance(ctx context.Context, name, node string) (docker.DBInstanceRuntime, error) {
	r, err := e.DBInstanceEngine.InspectDBInstance(ctx, name, node)
	if err == nil && e.terminalRollback && r.ServiceID != "" {
		r.UpdateState = "rollback_completed"
	}
	return r, err
}

func (e *dbInstanceFixtureEngine) EnsureDBInstanceImage(ctx context.Context, name, node string) error {
	if err := e.DBInstanceEngine.EnsureDBInstanceImage(ctx, name, node); err != nil {
		return err
	}
	if e.afterImage != nil {
		return e.afterImage(ctx)
	}
	return nil
}

func TestDBInstancesIsolatedSwarm(t *testing.T) {
	if os.Getenv("KRILL_DB_INSTANCE_FIXTURE") != "isolated-dind" {
		t.Skip("requires a disposable TLS DinD daemon")
	}
	ctx := t.Context()
	nw, err := network.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := nw.Remove(context.Background()); err != nil {
			t.Error(err)
		}
	})
	cli, addr := placementDaemon(t, nw.Name)
	cache, err := dockerclient.NewClientWithOpts(dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	images, err := cache.ImageSave(ctx, []string{"postgres:17", "redis:7-alpine"})
	if err != nil {
		t.Fatalf("need cached PostgreSQL and Redis fixture images: %v", err)
	}
	defer images.Close()
	load, err := cli.ImageLoad(ctx, images, dockerclient.ImageLoadWithQuiet(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, load.Body); err != nil {
		t.Error(err)
	}
	if err := load.Body.Close(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"postgres:17", "redis:7-alpine"} {
		if _, err := cli.ImageInspect(ctx, name); err != nil {
			t.Fatalf("fixture image %s not inside DinD", name)
		}
	}
	node, err := cli.SwarmInit(ctx, swarm.InitRequest{ListenAddr: "0.0.0.0:2377", AdvertiseAddr: addr})
	if err != nil {
		t.Fatal(err)
	}
	secret.Init("temporary isolated database instance fixture")
	t.Cleanup(func() { secret.Init("") })
	eng := docker.EngineForClient(cli)
	engine := &dbInstanceFixtureEngine{Engine: eng, DBInstanceEngine: eng.(docker.DBInstanceEngine)}
	f, pool := newProvisionServer(t, engine)
	op, operator := dbOperator(t, f)
	e := &linkEnv{h: f.h}
	call := linkMCP(t, e, op)
	live := httptest.NewServer(f.h)
	t.Cleanup(live.Close)
	run := buildCLI(t, t.TempDir())
	netName := "krill-org-fixture"
	if _, err := eng.NetworkEnsure(ctx, netName); err != nil {
		t.Fatal(err)
	}
	if err := f.q.SetOrganizationNetwork(ctx, db.SetOrganizationNetworkParams{ID: f.orgID, NetworkName: netName}); err != nil {
		t.Fatal(err)
	}
	const base = "/db-instances"
	check := func(method, path, body string, want int) []byte {
		t.Helper()
		w := linkREST(e, op, method, path, body)
		if w.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		return w.Body.Bytes()
	}
	var sequence int
	key := func() string { sequence++; return fmt.Sprintf("8b89b292-b4cc-4095-a74c-%012d", sequence) }
	for _, tc := range []struct{ engine, version string }{{"postgres", "17"}, {"redis", "7-alpine"}, {"valkey", "8.1.4"}, {"dragonfly", "v1.29.0"}, {"minio", "RELEASE.2026-10-26T00-00-00Z"}} {
		t.Run(tc.engine, func(t *testing.T) {
			create := fmt.Sprintf(`{"name":%q,"engine":%q,"version":%q,"placement":"manager","confirm":true}`, "instance-"+tc.engine, tc.engine, tc.version)
			var row, replay api.DBInstanceSummary
			responses := make(chan *httptest.ResponseRecorder, 2)
			for range 2 {
				go func() { responses <- linkREST(e, op, "POST", base, create) }()
			}
			one, two := <-responses, <-responses
			if one.Code == 200 {
				one, two = two, one
			}
			if one.Code != 201 || two.Code != 200 || json.Unmarshal(one.Body.Bytes(), &row) != nil || json.Unmarshal(two.Body.Bytes(), &replay) != nil || row.ID != replay.ID || row.ID <= 0 {
				t.Fatal("concurrent exact creates must agree on one instance")
			}
			check("POST", base, strings.Replace(create, `"placement":"manager"`, `"placement":"node","node_id":"`+node+`"`, 1), 409)
			inst, err := f.q.GetDBInstance(ctx, row.ID)
			if err != nil || !strings.HasPrefix(inst.SuperuserPassword, "enc:v1:") || inst.ExternalPort != nil || inst.ConsoleExternalPort != nil {
				t.Fatal("invalid internal instance record")
			}
			before, err := eng.ServiceState(ctx, inst.AppName)
			if err != nil || before.Found {
				t.Fatal("creating the row deployed a service")
			}
			if tc.engine != "postgres" && tc.engine != "redis" {
				return
			}
			scope := base + "/" + i64(row.ID)
			args := func(request string) string {
				var d api.DBInstanceDiagnostics
				if err := json.Unmarshal(check("GET", scope+"/diagnostics", "", 200), &d); err != nil || d.Revision == "" {
					t.Fatal("missing revision")
				}
				return fmt.Sprintf(`{"confirm":true,"expected_revision":%q,"request_id":%q}`, d.Revision, request)
			}
			assertReceipt := func(payload []byte, request, state string) api.DBInstanceReceipt {
				var receipt api.DBInstanceReceipt
				if err := json.Unmarshal(payload, &receipt); err != nil || receipt.RequestID != request || receipt.AcceptedAt.IsZero() || receipt.State != state {
					if tasks, err := cli.TaskList(ctx, swarm.TaskListOptions{Filters: filters.NewArgs(filters.Arg("service", inst.AppName))}); err == nil {
						for _, task := range tasks {
							t.Logf("fixture Swarm task: desired=%s actual=%s", task.DesiredState, task.Status.State)
						}
					}
					t.Fatalf("wanted %s receipt: %s", state, payload)
				}
				return receipt
			}
			pending := key()
			pendingArgs := args(pending)
			lock := oplock.DBInstance(inst.AppName)
			if !oplock.TryAcquire(lock) {
				t.Fatal("cannot reserve fixture instance")
			}
			func() { defer oplock.Release(lock); check("POST", scope+"/deploy", pendingArgs, 409) }()
			first := assertReceipt(check("POST", scope+"/deploy", pendingArgs, 200), pending, "succeeded")
			if got := assertReceipt(check("POST", scope+"/deploy", pendingArgs, 200), pending, "succeeded"); !reflect.DeepEqual(first, got) {
				t.Fatal("deploy replay changed the receipt")
			}
			inspect := func() swarm.Service {
				t.Helper()
				svc, _, err := cli.ServiceInspectWithRaw(ctx, inst.AppName, swarm.ServiceInspectOptions{})
				if err != nil {
					t.Fatal(err)
				}
				return svc
			}
			initial := inspect()
			if initial.Spec.UpdateConfig.Order != "stop-first" || initial.Spec.TaskTemplate.Placement.Constraints[0] != "node.id=="+node {
				t.Fatal("service lost StopFirst or immutable node ID")
			}
			exec := func(write bool) string {
				t.Helper()
				var cmd, env []string
				if tc.engine == "postgres" {
					ready, cancel := context.WithTimeout(ctx, 20*time.Second)
					defer cancel()
					tick := time.NewTicker(250 * time.Millisecond)
					defer tick.Stop()
					for eng.Exec(ready, inst.AppName, []string{"pg_isready", "-h", "127.0.0.1", "-U", "postgres"}, nil, nil, io.Discard) != nil {
						select {
						case <-ready.Done():
							t.Fatal("PostgreSQL did not become ready in DinD")
						case <-tick.C:
						}
					}
					sql := "SELECT value FROM krl_marker"
					if write {
						sql = "CREATE TABLE krl_marker (value text); INSERT INTO krl_marker VALUES ('preserved')"
					}
					cmd = []string{"psql", "-U", "postgres", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-Atc", sql}
				} else {
					pw, err := secret.Dec(inst.SuperuserPassword)
					if err != nil {
						t.Fatal("decrypt test Redis credential")
					}
					env = []string{"REDISCLI_AUTH=" + pw}
					cmd = []string{"redis-cli", "GET", "krl-marker"}
					if write {
						cmd = []string{"redis-cli", "SET", "krl-marker", "preserved"}
					}
				}
				var out strings.Builder
				if err := eng.Exec(ctx, inst.AppName, cmd, env, nil, &out); err != nil {
					t.Fatal("database process did not answer the fixture query")
				}
				return strings.TrimSpace(out.String())
			}
			exec(true)
			stop := key()
			body := args(stop)
			text, failed := call("krill_stop_db_instance", `{"id":`+i64(row.ID)+`,`+body[1:])
			if failed {
				t.Fatalf("MCP stop refused: %s", text)
			}
			assertReceipt([]byte(text), stop, "succeeded")
			if r, err := eng.(docker.DBInstanceEngine).InspectDBInstance(ctx, inst.AppName, node); err != nil || r.Active != 0 || r.Desired != 0 {
				t.Fatal("stop returned before task termination")
			}
			start := key()
			assertReceipt(run(t, live.URL, op, args(start), 0, "start-db-instance", i64(row.ID)), start, "succeeded")
			after := inspect()
			if after.ID != initial.ID || !reflect.DeepEqual(initial.Spec.TaskTemplate, after.Spec.TaskTemplate) {
				t.Fatal("Start/Stop rewrote the task template")
			}
			if got := exec(false); got != "preserved" {
				t.Fatal("database marker lost after stop/start")
			}
			deploy := key()
			assertReceipt(check("POST", scope+"/deploy", args(deploy), 200), deploy, "succeeded")
			if got := exec(false); got != "preserved" {
				t.Fatal("database marker lost after redeploy")
			}
			assertReceipt(check("GET", scope+"/operations/"+deploy, "", 200), deploy, "succeeded")
			lost := key()
			lostBody := args(lost)
			var diag api.DBInstanceActionInput
			if err := json.Unmarshal([]byte(lostBody), &diag); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO db_instance_operations(instance_id,request_id,action,revision,state) VALUES($1,$2,'stop',$3,'accepted')`, row.ID, lost, diag.ExpectedRevision); err != nil {
				t.Fatal(err)
			}
			assertReceipt(check("POST", scope+"/stop", lostBody, 200), lost, "unknown")
			if got := exec(false); got != "preserved" {
				t.Fatal("interrupted request replay changed the service")
			}
			revoked := key()
			version := inspect().Version.Index
			engine.afterImage = func(ctx context.Context) error {
				return f.q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: operator.ID, Role: "member"})
			}
			result := assertReceipt(check("POST", scope+"/deploy", args(revoked), 200), revoked, "failed")
			engine.afterImage = nil
			if err := f.q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: operator.ID, Role: "admin"}); err != nil {
				t.Fatal(err)
			}
			if result.Reason != "grant_unavailable" || inspect().Version.Index != version {
				t.Fatal("revoked grant reached the Docker apply")
			}
			assertRoleRevokedPAT(t, e, op, call)
			op = issueAPIToken(t, f.q, operator.UserID, f.orgID, api.LevelOperator)
			call = linkMCP(t, e, op)
			lastStop := key()
			engine.terminalRollback = true
			assertReceipt(check("POST", scope+"/stop", args(lastStop), 200), lastStop, "succeeded")
			engine.terminalRollback = false
			containers, err := cli.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(filters.Arg("label", "com.docker.swarm.service.id="+initial.ID))})
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range containers {
				if c.State == "running" {
					t.Fatal("actual container still running after Stop")
				}
				if err := cli.ContainerRemove(ctx, c.ID, container.RemoveOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			if err := cli.VolumeRemove(ctx, inst.AppName+"-data", false); err != nil {
				t.Fatal(err)
			}
			missing := key()
			if r := assertReceipt(check("POST", scope+"/start", args(missing), 200), missing, "failed"); r.Reason != "data_volume_unverified" {
				t.Fatal("Start did not refuse the missing historical data volume")
			}
			if r, err := eng.ServiceState(ctx, inst.AppName); err != nil || r.Desired != 0 {
				t.Fatal("Start changed the replicas despite a missing volume")
			}
		})
	}
	if err := eng.NodeSetAvailability(ctx, node, "pause"); err != nil {
		t.Fatal(err)
	}
	check("POST", base, `{"name":"unavailable","engine":"redis","version":"7","placement":"manager","confirm":true}`, 409)
}
