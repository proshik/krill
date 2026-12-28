package server_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/oplock"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/server"
)

type unavailableNodes struct{ noopEngine }

func (unavailableNodes) Nodes(context.Context) ([]docker.SwarmNode, error) {
	return nil, errors.New("canary")
}

func TestRuntimeSettingsOwnerDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name   string
		eng    docker.Engine
		status int
	}{
		{"unregistered drained worker", nodesEngine{live: []docker.SwarmNode{readyNode("A"), {ID: "B", State: "ready", Availability: "drain"}}}, 409},
		{"failed discovery", unavailableNodes{}, 503},
		{"empty discovery", nodesEngine{}, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := placementServer(t, tc.eng)
			owner := "123:123"
			vol, err := f.q.CreateVolume(t.Context(), db.CreateVolumeParams{ApplicationID: f.id, Name: "data", MountPath: "/data", Owner: &owner})
			if err != nil {
				t.Fatal(err)
			}
			rev := f.revision(t)
			for _, fields := range []string{`"action":"add","name":"cache","mount_path":"/cache","owner":"1000"`, `"action":"owner","name":"data","owner":"1000"`} {
				f.request(t, f.operator, "volumes", draft(rev, fields), tc.status)
			}
			f.request(t, f.operator, "volumes", draft(rev, `"action":"owner","name":"data","owner":""`), 200)
			if v, err := f.q.GetVolume(t.Context(), vol.ID); err != nil || v.Owner != nil {
				t.Fatal("owner not cleared", err)
			}
		})
	}
}

type delayedDiscovery struct {
	docker.Engine
	wait func(context.Context) error
}

func (e *delayedDiscovery) Nodes(ctx context.Context) ([]docker.SwarmNode, error) {
	if err := e.wait(ctx); err != nil {
		return nil, err
	}
	return e.Engine.Nodes(ctx)
}

func TestRuntimeSettingsExpiryDuringDiscovery(t *testing.T) {
	for name, engine := range map[string]docker.Engine{
		"single":      nodesEngine{live: []docker.SwarmNode{readyNode("A")}},
		"multi":       nodesEngine{live: []docker.SwarmNode{readyNode("A"), readyNode("B")}},
		"unavailable": unavailableNodes{},
	} {
		t.Run(name, func(t *testing.T) {
			eng := &delayedDiscovery{Engine: engine}
			f := placementServer(t, eng)
			rev := f.revision(t)
			eng.wait = func(ctx context.Context) error {
				_, err := f.pool.Exec(ctx, `SELECT pg_sleep_until(expires_at) FROM api_tokens WHERE level='operator'`)
				return err
			}
			if _, err := f.pool.Exec(t.Context(), `UPDATE api_tokens SET expires_at=clock_timestamp()+interval '1 second' WHERE level='operator'`); err != nil {
				t.Fatal(err)
			}
			f.request(t, f.operator, "volumes", draft(rev, `"action":"add","name":"cache","mount_path":"/cache","owner":"1000"`), 403)
			if f.revision(t) != rev {
				t.Fatal("expired token saved a mount")
			}
		})
	}
}

func TestRuntimeSettingsDependencies(t *testing.T) {
	f := runtimeServer(t)
	ctx := t.Context()
	q := f.q
	data, console := int32(9000), int32(9001)
	inst, err := q.CreateDBInstance(ctx, db.CreateDBInstanceParams{OrganizationID: f.orgID, Name: "store", AppName: "krill-store", Engine: "minio", Image: "minio", ExternalPort: &data, ConsoleExternalPort: &console})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.CreateMetricsEndpoint(ctx, db.CreateMetricsEndpointParams{ApplicationID: f.id, Port: 9090, Path: "/metrics"}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.CreateDBLink(ctx, db.CreateDBLinkParams{ApplicationID: f.id, InstanceID: &inst.ID, VarName: "STORE", Field: "host"}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetApplicationMetricsEnabled(ctx, db.SetApplicationMetricsEnabledParams{ID: f.id, MetricsEnabled: true}); err != nil {
		t.Fatal(err)
	}
	other := seedAPISuccessFixture(t, q, org.NewService(q))
	if _, err := q.CreateAppPort(ctx, db.CreateAppPortParams{ApplicationID: other.appID, Protocol: "tcp", HostPort: 9091, ContainerPort: 80}); err != nil {
		t.Fatal(err)
	}
	rev := f.revision(t)
	for _, tc := range []struct{ host, target, want int }{{0, 80, 400}, {65536, 80, 400}, {80, 65536, 400}, {9000, 80, 409}, {9001, 80, 409}, {8000, 9090, 409}, {9091, 80, 409}} {
		f.request(t, f.operator, "ports", draft(rev, fmt.Sprintf(`"action":"add","host_port":%d,"container_port":%d,"protocol":"tcp"`, tc.host, tc.target)), tc.want)
	}
	for _, key := range []string{"STORE", "KRILL_METRICS_TOKEN"} {
		f.request(t, f.write, "env-batch", draft(rev, `"edits":[{"key":"A","value":"old"},{"key":"`+key+`","value":"canary"}]`), 409)
	}
	for _, fields := range []string{`"command":"canary","retries":-1`, `"command":"canary","timeout":"-1s"`, `"command":"canary","interval":"soon"`, `"Command":"canary"`, `"command":null`, `"command":"canary","command":""`, `"command":"canary","replicas":1`, `"interval":"3s"`} {
		f.request(t, f.operator, "healthcheck", draft(rev, fields), 400)
	}
	f.request(t, f.operator, "volumes", draft(rev, `"action":"add","name":"data","mount_path":"/proc/run"`), 400)
	if f.revision(t) != rev {
		t.Fatal("rejected change altered revision")
	}
	f.request(t, f.operator, "ports", draft(rev, `"action":"add","host_port":9000,"container_port":9090,"protocol":"udp"`), 200)
	rev = f.revision(t)
	f.request(t, f.operator, "volumes", draft(rev, `"action":"add","name":"data","mount_path":"/data"`), 200)
	vols, err := q.ListVolumesByApplication(ctx, f.id)
	if err != nil || len(vols) != 1 {
		t.Fatal(err)
	}
	dst, err := q.CreateDestination(ctx, db.CreateDestinationParams{OrganizationID: f.orgID, Name: "backup"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := q.CreateVolumeBackup(ctx, db.CreateVolumeBackupParams{AppVolumeID: vols[0].ID, DestinationID: dst.ID, Retention: 3, Schedule: "0 0 * * *", Enabled: false})
	if err != nil {
		t.Fatal(err)
	}
	rev = f.revision(t)
	f.request(t, f.operator, "volumes", draft(rev, `"action":"detach","name":"data"`), 409)
	f.request(t, f.operator, "volumes", draft(rev, `"action":"add","name":"other","mount_path":"/data"`), 409)
	if _, err := q.CreateClusterNode(ctx, db.CreateClusterNodeParams{Name: "worker", SwarmNodeID: "w1", SshHost: "192.0.2.1", SshPort: 22}); err != nil {
		t.Fatal(err)
	}
	const owner = `"action":"owner","name":"data","owner":"1000:42"`
	f.request(t, f.operator, "volumes", draft(rev, owner), 409)
	if err := q.SetApplicationPlacement(ctx, db.SetApplicationPlacementParams{ID: f.id, PlacementMode: "pin", PlacementNodes: "w1"}); err != nil {
		t.Fatal(err)
	}
	f.request(t, f.operator, "volumes", draft(f.revision(t), owner), 200)
	rev = f.revision(t)
	rec := postForm(t, f.Config.Handler, f.ui+"/volumes/"+i64(vols[0].ID)+"/owner", f.cookie, url.Values{"owner": {"2000"}})
	if rec.Code != 303 || hasErrFlash(rec) {
		t.Fatal("UI owner change failed")
	}
	f.request(t, f.operator, "volumes", draft(rev, owner), 409)
	f.request(t, f.operator, "volumes", draft(f.revision(t), `"action":"owner","name":"data","owner":""`), 200)
	if rows, err := q.ListVolumeBackupsByVolume(ctx, vols[0].ID); err != nil || len(rows) != 1 || rows[0].ID != b.ID {
		t.Fatal("backup schedule lost", err)
	}
	if v, err := q.GetVolume(ctx, vols[0].ID); err != nil || v.Owner != nil {
		t.Fatal("owner not cleared in place", err)
	}
}

func TestConditionalSettingsRequireTransactions(t *testing.T) {
	f := runtimeServer(t)
	svc := api.NewService(f.q, nil, nil)
	id, err := api.NewAuthenticator(f.q, org.NewService(f.q)).Authenticate(t.Context(), f.operator, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ref := i64(f.id)
	rev := f.revision(t)
	_, runtimeErr := svc.SaveRuntime(t.Context(), id, ref, "healthcheck", []byte(draft(rev, `"command":"check"`)))
	_, resourcesErr := svc.SaveResources(t.Context(), id, ref, []byte(draft(rev, `"replicas":2`)))
	_, placementErr := svc.SavePlacement(t.Context(), id, ref, []byte(draft(rev, `"mode":"any","node_ids":[]`)))
	for _, err := range []error{runtimeErr, resourcesErr, placementErr} {
		if e, ok := errors.AsType[*api.Error](err); !ok || e.Code != api.CodeUnavailable {
			t.Errorf("expected unavailable without transactions: %v", err)
		}
	}
	if f.revision(t) != rev {
		t.Fatal("wrote outside a transaction")
	}
}

func TestRuntimeSettingsAccessAndIngress(t *testing.T) {
	f := runtimeServer(t)
	ctx := t.Context()
	rev := f.revision(t)
	other, err := org.NewService(f.q).CreateOrg(ctx, f.uid, "Foreign")
	if err != nil {
		t.Fatal(err)
	}
	foreign := issueAPIToken(t, f.q, f.uid, other.ID, api.LevelOperator)
	installed := server.InstalledIngressHTTP(f.pool, nil, &server.ClientIngressBackends{}, panel.Tokens{}, api.NewService(f.q, nil, nil))
	sid := mcpInit(t, installed, f.operator)
	listed := httptest.NewRecorder()
	installed.ServeHTTP(listed, mcpRequest("/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, f.operator, sid))
	tools := string(decodeMCPEnvelope(t, listed).Result)
	if !strings.Contains(tools, "krill_set_env") {
		t.Fatal("missing installed env draft tool")
	}
	for _, op := range []struct{ section, tool, fields string }{
		{"healthcheck", "krill_set_healthcheck", `"command":"check"`},
		{"env-batch", "krill_batch_env", `"edits":[{"key":"A","value":"x"}]`},
		{"volumes", "krill_set_volume", `"action":"add","name":"data","mount_path":"/data"`},
		{"ports", "krill_set_port", `"action":"add","host_port":2222,"container_port":22,"protocol":"tcp"`},
	} {
		body := draft(rev, op.fields)
		f.request(t, foreign, op.section, body, 404)
		f.request(t, issueAPIToken(t, f.q, f.uid, f.orgID, api.LevelRead), op.section, body, 403)
		req := httptest.NewRequest(http.MethodPut, "/api/v1/apps/"+i64(f.id)+"/"+op.section, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+f.operator)
		rec := httptest.NewRecorder()
		installed.ServeHTTP(rec, req)
		if rec.Code != 423 || strings.Contains(tools, op.tool) {
			t.Fatalf("installed ingress exposed %s", op.section)
		}
		_, res := mcpCall(t, installed, f.operator, sid, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"`+op.tool+`","arguments":{}}}`)
		if !res.IsError || !strings.HasPrefix(res.Content[0].Text, "ingress_gateway_locked:") {
			t.Fatal("installed MCP did not refuse", op.tool)
		}
	}
	body := draft(rev, `"command":"check"`)
	f.svc.SetDomainWriteLock(func(context.Context) (func(), error) { return nil, errors.New("transition") })
	f.request(t, f.operator, "healthcheck", body, 423)
	f.svc.SetDomainWriteLock(func(ctx context.Context) (func(), error) {
		// The original request was authenticated before waiting for the gateway.
		if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: f.uid}); err != nil {
			return nil, err
		}
		return func() {}, nil
	})
	f.request(t, f.operator, "healthcheck", body, 403)
	if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: f.uid, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	f.svc.SetDomainWriteLock(nil)
	if err := f.q.SetDomainViaRelayByHost(ctx, db.SetDomainViaRelayByHostParams{Host: "settings.example.test", ViaRelay: true}); err != nil {
		t.Fatal(err)
	}
	f.request(t, f.operator, "healthcheck", body, 423)
	if f.revision(t) != rev {
		t.Fatal("blocked change persisted")
	}
}

func TestRuntimeSettingsMalformedMCP(t *testing.T) {
	f := runtimeServer(t)
	h := f.Config.Handler
	sid := mcpInit(t, h, f.operator)
	for _, params := range []string{
		`{"name":"krill_batch_env","_meta":false,"arguments":{"edits":[{"key":"A","value":"canary"}]}}`,
		`{"name":[],"arguments":{"command":"canary"}}`,
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, mcpRequest("/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":`+params+`}`, f.operator, sid))
		if strings.Contains(rec.Body.String(), "canary") || (rec.Code != 400 && !strings.Contains(rec.Body.String(), `"error"`)) {
			t.Error("malformed tool envelope was not safely rejected")
		}
	}
}

func TestRuntimeSettingsMalformedSSE(t *testing.T) {
	f := runtimeServer(t)
	h := f.Config.Handler
	sid := mcpInit(t, h, f.operator)
	// A legacy batch containing subscriptions/listen forces SSE even with
	// JSONResponse. Invalid listen params also make the stream finite.
	req := mcpRequest("/mcp", `[
		{"jsonrpc":"2.0","id":2,"method":"subscriptions/listen","params":{"_meta":false}},
		{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"krill_set_healthcheck","_meta":false,"arguments":{"command":"canary"}}}
	]`, f.operator, sid)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req.WithContext(ctx))
	if rec.Header().Get("Content-Type") != "text/event-stream" || !strings.Contains(rec.Body.String(), `"id":3`) || !strings.Contains(rec.Body.String(), `"code":-32602`) || strings.Contains(rec.Body.String(), "canary") {
		t.Fatalf("SSE parameter error missing or unsafe: status %d, type %q", rec.Code, rec.Header().Get("Content-Type"))
	}
}

func TestRuntimeSettingsIndependentPorts(t *testing.T) {
	f := runtimeServer(t)
	ctx := t.Context()
	app, err := f.q.GetApplication(ctx, f.id)
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.q.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: app.EnvironmentID, Name: "metrics", Domain: "metrics.example.test", SourceType: "image", Image: "nginx", Tag: "alpine", Port: 80})
	if err != nil {
		t.Fatal(err)
	}
	key := oplock.AppRouting(other.ID)
	if !oplock.TryAcquire(key) {
		t.Fatal("routing busy before test")
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	defer func() {
		oplock.Release(key)
		if rec := <-done; rec.Code != 303 || hasErrFlash(rec) {
			t.Error("metrics update failed")
		}
	}()
	target := strings.TrimSuffix(f.ui, i64(f.id)) + i64(other.ID) + "/metrics/endpoints"
	go func() {
		done <- postForm(t, f.Config.Handler, target, f.cookie, url.Values{"port": {"9090"}, "path": {"/metrics"}})
	}()
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		n, err := f.q.CountMetricsEndpointsByApplication(wait, other.ID)
		if err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.request(t, f.operator, "ports", draft(f.revision(t), `"action":"add","host_port":18080,"container_port":9090,"protocol":"tcp"`), 200)
}

func TestRuntimeSettingsBusyReservations(t *testing.T) {
	f := runtimeServer(t)
	f.svc.SetDomainWriteLock(func(context.Context) (func(), error) {
		t.Error("busy app took the global gateway lock")
		return nil, errors.New("busy")
	})
	rev := f.revision(t)
	const port = `"action":"add","host_port":8000,"container_port":80,"protocol":"tcp"`
	for _, tc := range []struct{ key, section, fields string }{
		{oplock.AppPlacement(f.id), "volumes", `"action":"add","name":"data","mount_path":"/data"`},
		{api.EnvReservationLock(f.id), "env-batch", `"edits":[{"key":"A","value":"B"}]`},
		{api.ContainerPortLock(f.id), "ports", port},
		{api.PortReservationLock, "ports", port},
	} {
		t.Run(tc.key, func(t *testing.T) {
			if !oplock.TryAcquire(tc.key) {
				t.Fatal("reservation busy before test")
			}
			defer oplock.Release(tc.key)
			f.request(t, f.operator, tc.section, draft(rev, tc.fields), 409)
		})
	}
	if !oplock.TryAcquire(api.ContainerPortLock(f.id)) {
		t.Fatal("leaked app reservation after global conflict")
	}
	oplock.Release(api.ContainerPortLock(f.id))
}

func TestRuntimeSettingsDetachWaitsForSchedule(t *testing.T) {
	f := runtimeServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	v, err := f.q.CreateVolume(ctx, db.CreateVolumeParams{ApplicationID: f.id, Name: "data", MountPath: "/data"})
	if err != nil {
		t.Fatal(err)
	}
	dst, err := f.q.CreateDestination(ctx, db.CreateDestinationParams{OrganizationID: f.orgID, Name: "backup"})
	if err != nil {
		t.Fatal(err)
	}
	rev := f.revision(t)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	// The FK holds KEY SHARE. Waiting only at DELETE would cascade away
	// the newly committed schedule after an empty dependency check.
	b, err := f.q.WithTx(tx).CreateVolumeBackup(ctx, db.CreateVolumeBackupParams{AppVolumeID: v.ID, DestinationID: dst.ID, Retention: 3, Schedule: "0 0 * * *"})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequestWithContext(ctx, http.MethodPut, "/api/v1/apps/"+i64(f.id)+"/volumes", strings.NewReader(draft(rev, `"action":"detach","name":"data"`)))
	r.Header.Set("Authorization", "Bearer "+f.operator)
	done := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		f.Config.Handler.ServeHTTP(w, r)
		done <- w.Code
	}()
	waitResourceLock(t, ctx, tx)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != 409 {
		t.Fatalf("detach returned HTTP %d", code)
	}
	if rows, err := f.q.ListVolumeBackupsByVolume(ctx, v.ID); err != nil || len(rows) != 1 || rows[0].ID != b.ID {
		t.Fatal("lost concurrent schedule", err)
	}
}

func TestRuntimeSettingsConcurrentLink(t *testing.T) {
	f := runtimeServer(t)
	ctx := t.Context()
	inst, err := f.q.CreateDBInstance(ctx, db.CreateDBInstanceParams{OrganizationID: f.orgID, Name: "cache", AppName: "krill-cache", Engine: "redis", Image: "redis"})
	if err != nil {
		t.Fatal(err)
	}
	rev := f.revision(t)
	// Pause the panel after the name check but before the FK insert.
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `LOCK TABLE app_db_links IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- postForm(t, f.Config.Handler, f.ui+"/db-links", f.cookie, url.Values{"db_ref": {"inst:" + i64(inst.ID)}, "var_name": {"CACHE"}})
	}()
	defer func() {
		if err := tx.Rollback(ctx); err != nil {
			t.Error(err)
		}
		if rec := <-done; rec.Code != 303 || hasErrFlash(rec) {
			t.Error("link did not persist")
		}
	}()
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		var blocked bool
		if err := f.pool.QueryRow(wait, `SELECT EXISTS (SELECT FROM pg_locks WHERE relation='app_db_links'::regclass AND database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND NOT granted)`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.request(t, f.write, "env-batch", draft(rev, `"edits":[{"key":"CACHE","value":"canary"}]`), 409)
}

func TestRuntimeSettingsConcurrent(t *testing.T) {
	f := runtimeServer(t)
	rev := f.revision(t)
	start := make(chan struct{})
	codes := make(chan int, 2)
	for _, key := range []string{"A", "B"} {
		body := draft(rev, `"edits":[{"key":"`+key+`","value":"1"},{"key":"`+key+`2","value":"2"}]`)
		req := httptest.NewRequest(http.MethodPut, "/api/v1/apps/"+i64(f.id)+"/env-batch", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+f.write)
		go func() {
			<-start
			rec := httptest.NewRecorder()
			f.Config.Handler.ServeHTTP(rec, req)
			codes <- rec.Code
		}()
	}
	close(start)
	statuses := []int{<-codes, <-codes}
	slices.Sort(statuses)
	app, err := f.q.GetApplication(t.Context(), f.id)
	if !slices.Equal(statuses, []int{200, 409}) || err != nil || (app.EnvText != "A=1\nA2=2" && app.EnvText != "B=1\nB2=2") {
		t.Fatalf("not exactly one complete batch: %v %v", statuses, err)
	}
}
