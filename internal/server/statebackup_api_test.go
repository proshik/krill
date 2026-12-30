package server_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/backup"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/statebackup"
	"github.com/proshik/krill/internal/testutil"
)

const stateBackupPath = "/state-backup"
const stateBackupRuns = stateBackupPath + "/runs"
const stateBackupFirst = "fcad84c0-b9bc-4e01-9de8-33eb6c86c101"
const stateBackupSecond = "fcad84c0-b9bc-4e01-9de8-33eb6c86c102"
const stateBackupThird = "fcad84c0-b9bc-4e01-9de8-33eb6c86c103"
const stateBackupFourth = "fcad84c0-b9bc-4e01-9de8-33eb6c86c104"

func TestStateBackupAgentAPI(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgSvc := org.NewService(q)
	store := statebackup.NewDBStore(q)
	uid := mkUser(t, q, "operator@example.test")
	o, err := orgSvc.CreateOrg(ctx, uid, "Operator")
	if err != nil {
		t.Fatal(err)
	}
	admin := func(on bool) {
		t.Helper()
		if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: uid, IsAdmin: on}); err != nil {
			t.Fatal(err)
		}
	}
	admin(true)
	op := issueAPIToken(t, q, uid, o.ID, api.LevelOperator)
	nonOp := issueAPIToken(t, q, uid, o.ID, api.LevelProvision)

	dsn, err := url.Parse(pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	dsn.Host = net.JoinHostPort("127.0.0.1", dsn.Port())
	engine, err := docker.NewEngine("")
	if err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	entered := make(chan struct{})
	var unblock sync.Once
	release := func() { unblock.Do(func() { close(gate) }) }
	t.Cleanup(release)
	runner := &stateBackupGate{OneOffRunner: engine.(docker.OneOffRunner), gate: gate, entered: entered}
	svc := statebackup.New(pool, runner, store, dsn.String(), true)
	mount := func(svc *statebackup.Service) *linkEnv {
		srv := server.New(config.Config{AgentAPIEnabled: true}, auth.NewService(q), orgSvc, q, nil, nil, nil, nil)
		srv.SetStateBackup(svc, true)
		srv.SetAPI(api.NewAuthenticator(q, orgSvc), api.NewService(q, nil, nil))
		return &linkEnv{h: srv.Router()}
	}
	e := mount(svc)
	checkREST := func(e *linkEnv, token, method, path, input string, want int) string {
		t.Helper()
		rec := linkREST(e, token, method, path, input)
		if rec.Code != want {
			t.Fatalf("%s %s returned %d, want %d", method, path, rec.Code, want)
		}
		return strings.TrimSpace(rec.Body.String())
	}
	checkREST(e, "", "GET", stateBackupPath, "", 401)
	checkREST(e, nonOp, "GET", stateBackupPath, "", 403)
	checkREST(e, nonOp, "POST", stateBackupRuns, operationInput(stateBackupFirst), 403)
	checkREST(e, op, "GET", stateBackupPath, "", 200)
	checkREST(e, op, "POST", stateBackupRuns, `{"id":"not a UUID"}`, 400)
	checkREST(e, op, "POST", stateBackupRuns, operationInput(stateBackupFirst), 409)
	checkREST(e, op, "GET", stateBackupRuns+"/"+stateBackupFirst, "", 404)
	call := linkMCP(t, e, op)

	mi := testutil.NewMinio(t)
	dst := backup.Destination{Endpoint: mi.Endpoint, Bucket: mi.Bucket(t, "agent-state"), Region: mi.Region, AccessKey: mi.AccessKey, SecretKey: mi.SecretKey}
	if err := backup.CreateBucket(ctx, dst, true); err != nil {
		t.Fatal(err)
	}
	ageKey, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	settings := statebackup.Settings{Endpoint: dst.Endpoint, Bucket: dst.Bucket, Region: dst.Region, AccessKey: dst.AccessKey, SecretKey: dst.SecretKey, Prefix: "agent-prefix", Recipient: ageKey.Recipient().String(), Retention: 14}
	if err := store.Save(ctx, settings); err != nil {
		t.Fatal(err)
	}
	t.Run("caller cancels before reservation commits", func(t *testing.T) {
		locked, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer locked.Rollback(ctx)
		if _, err := locked.Exec(ctx, `LOCK TABLE state_backup_operations IN SHARE MODE`); err != nil {
			t.Fatal(err)
		}
		const id = "fcad84c0-b9bc-4e01-9de8-33eb6c86c107"
		requestCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		r := httptest.NewRequestWithContext(requestCtx, "POST", "/api/v1"+stateBackupRuns, strings.NewReader(operationInput(id)))
		r.Header.Set("Authorization", "Bearer "+op)
		done := make(chan struct{})
		go func() {
			defer close(done)
			e.h.ServeHTTP(httptest.NewRecorder(), r)
		}()
		for {
			var blocked bool
			err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock'
				AND query LIKE '%INSERT INTO state_backup_operations%')`).Scan(&blocked)
			if err != nil {
				t.Fatal(err)
			}
			if blocked {
				break
			}
			select {
			case <-done:
				t.Fatal("start finished without waiting for its reservation")
			case <-ctx.Done():
				t.Fatal("timed out waiting for the reservation attempt")
			case <-time.After(10 * time.Millisecond):
			}
		}
		cancel()
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("start did not stop after request cancellation")
		}
		if svc.InFlight() != 0 {
			t.Fatal("cancelled reservation kept the run slot")
		}
		checkREST(e, op, "GET", stateBackupRuns+"/"+id, "", 404)
	})
	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			responses <- linkREST(e, op, "POST", stateBackupRuns, operationInput(stateBackupFirst))
		}()
	}
	first, repeat := <-responses, <-responses
	if first.Code != 202 {
		first, repeat = repeat, first
	}
	if first.Code != 202 || repeat.Code != 200 || first.Body.String() != repeat.Body.String() {
		t.Fatalf("concurrent starts got %d and %d, want one admission and one identical replay", first.Code, repeat.Code)
	}
	started := strings.TrimSpace(first.Body.String())
	assertStateBackupOperation(t, started, stateBackupFirst, "running")
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("the accepted run did not reach the dump runner")
	}
	if text, failed := call("krill_state_backup_run", operationInput(stateBackupFirst)); failed || text != started {
		t.Fatalf("MCP repeat did not return the same running operation")
	}
	checkREST(e, op, "POST", stateBackupRuns, operationInput(stateBackupSecond), 409)
	busy := checkREST(e, op, "GET", stateBackupPath, "", 200)
	wantBusy, err := json.Marshal(api.StateBackupOverview{
		Ready: true, Busy: true, Revision: stateBackupRevision(t, busy), Schedule: "off", Retention: 14,
		PreUpdateSnapshot: "skipped_paused", RecentRuns: []api.StateBackupRunView{},
	})
	if err != nil || busy != string(wantBusy) {
		t.Fatal("unexpected busy summary (or fields)")
	}
	if text, failed := call("krill_state_backup_overview", `{}`); failed || text != busy {
		t.Fatal("MCP overview did not match the REST summary")
	}
	t.Run("MCP does not echo the name of an invalid argument", func(t *testing.T) {
		call := linkMCP(t, e, op)
		if text, failed := call("krill_state_backup_overview", `{"fixture-private-field":true}`); !failed || strings.Contains(text, "fixture-private-field") {
			t.Fatal("MCP returned an unsafe argument diagnostic")
		}
	})
	if err := svc.Start(statebackup.TriggerManual); err != statebackup.ErrStateBackupRunning {
		t.Fatalf("panel start share: %v", err)
	}
	if err := svc.Start(statebackup.TriggerSchedule); err != statebackup.ErrStateBackupRunning {
		t.Fatalf("schedule start share: %v", err)
	}
	if err := svc.SetEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Snapshot(ctx, "v1.0.0", "v1.1.0"); err != statebackup.ErrStateBackupRunning {
		t.Fatalf("pre-update snapshot share: %v", err)
	}

	admin(false)
	checkREST(e, op, "GET", stateBackupRuns+"/"+stateBackupFirst, "", 403)
	checkREST(e, op, "POST", stateBackupRuns, operationInput(stateBackupFirst), 403)
	for _, tool := range []string{"krill_state_backup_status", "krill_state_backup_run"} {
		if text, failed := call(tool, operationInput(stateBackupFirst)); !failed || !strings.HasPrefix(text, "forbidden:") {
			t.Fatalf("open MCP session kept demoted rights for %s", tool)
		}
	}
	admin(true)

	restarted := mount(statebackup.New(pool, runner, store, dsn.String(), true))
	assertStateBackupOperation(t, checkREST(restarted, op, "GET", stateBackupRuns+"/"+stateBackupFirst, "", 200), stateBackupFirst, "unknown")
	assertStateBackupOperation(t, checkREST(restarted, op, "POST", stateBackupRuns, operationInput(stateBackupFirst), 200), stateBackupFirst, "unknown")
	release()
	await := func(id, want string) {
		t.Helper()
		for {
			result := checkREST(e, op, "GET", stateBackupRuns+"/"+id, "", 200)
			if !strings.Contains(result, `"status":"running"`) && svc.InFlight() == 0 {
				assertStateBackupOperation(t, result, id, want)
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("operation %s did not finish", id)
			case <-time.After(time.Second):
			}
		}
	}
	await(stateBackupFirst, "stored")
	assertStateBackupOperation(t, checkREST(restarted, op, "POST", stateBackupRuns, operationInput(stateBackupFirst), 200), stateBackupFirst, "stored")
	objects, err := backup.List(ctx, dst, "agent-prefix/krill-state/", true)
	if err != nil || len(objects) != 1 || objects[0].Size <= 0 {
		t.Fatal("expected one nonempty snapshot in the test bucket")
	}

	payload := make([]byte, 6<<20)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE backup_fixture (payload BYTEA)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO backup_fixture VALUES ($1)`, payload); err != nil {
		t.Fatal(err)
	}
	settings.SecretKey = "wrong-fixture-secret"
	if err := store.Save(ctx, settings); err != nil {
		t.Fatal(err)
	}
	if text, failed := call("krill_state_backup_run", operationInput(stateBackupSecond)); failed {
		t.Fatal("MCP could not admit the second run with the saved settings")
	} else {
		assertStateBackupOperation(t, text, stateBackupSecond, "running")
	}
	await(stateBackupSecond, "failed")
	if text, failed := call("krill_state_backup_status", operationInput(stateBackupSecond)); failed {
		t.Fatal("MCP could not read the failed run")
	} else {
		assertStateBackupOperation(t, text, stateBackupSecond, "failed")
	}
	assertStateBackupOperation(t, checkREST(e, op, "GET", stateBackupRuns+"/"+stateBackupFirst, "", 200), stateBackupFirst, "stored")
	objects, err = backup.List(ctx, dst, "agent-prefix/krill-state/", true)
	if err != nil || len(objects) != 1 {
		t.Fatal("repeat or rejected upload wrote another object")
	}

	settings.SecretKey = dst.SecretKey
	upstream, err := url.Parse(dst.Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	unverifiable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "HEAD" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(unverifiable.Close)
	settings.Endpoint = unverifiable.URL
	if err := store.Save(ctx, settings); err != nil {
		t.Fatal(err)
	}
	assertStateBackupOperation(t, checkREST(e, op, "POST", stateBackupRuns, operationInput(stateBackupThird), 202), stateBackupThird, "running")
	await(stateBackupThird, "unknown")
	const multipartID = "fcad84c0-b9bc-4e01-9de8-33eb6c86c105"
	var committed atomic.Bool
	var retried atomic.Bool
	multipartProxy := httputil.NewSingleHostReverseProxy(upstream)
	multipartProxy.ModifyResponse = func(resp *http.Response) error {
		if resp.Request.Method == "POST" && resp.Request.URL.Query().Has("uploadId") && resp.StatusCode == 200 {
			committed.Store(true)
			resp.Body.Close()
			resp.Body = io.NopCloser(strings.NewReader(""))
			resp.StatusCode = http.StatusBadGateway
			resp.ContentLength = 0
			resp.Header.Set("Content-Length", "0")
		}
		return nil
	}
	uncertain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Query().Has("uploadId") && committed.Load() {
			retried.Store(true)
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<Error><Code>NoSuchUpload</Code></Error>`)
			return
		}
		multipartProxy.ServeHTTP(w, r)
	}))
	t.Cleanup(uncertain.Close)
	settings.Endpoint = uncertain.URL
	if err := store.Save(ctx, settings); err != nil {
		t.Fatal(err)
	}
	assertStateBackupOperation(t, checkREST(e, op, "POST", stateBackupRuns, operationInput(multipartID), 202), multipartID, "running")
	await(multipartID, "unknown")
	objects, err = backup.List(ctx, dst, "agent-prefix/krill-state/", true)
	if err != nil || !retried.Load() || len(objects) != 2 {
		t.Fatal("expected storage to commit the multipart object before the retry got NoSuchUpload")
	}
	settings.Endpoint = dst.Endpoint
	if err := store.Save(ctx, settings); err != nil {
		t.Fatal(err)
	}

	t.Run("CLI starts and waits for its exact run", func(t *testing.T) {
		var lostContact atomic.Bool
		h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if lostContact.Load() {
				http.Error(w, "fixture-proxy-detail", http.StatusServiceUnavailable)
				return
			}
			e.h.ServeHTTP(w, r)
		}))
		defer h.Close()
		dir := t.TempDir()
		binary := filepath.Join(dir, "krill-cli")
		if out, err := exec.CommandContext(ctx, "go", "build", "-o", binary, "../../cmd/krill-cli").CombinedOutput(); err != nil {
			t.Fatalf("build CLI: %v: %s", err, out)
		}
		configHome := t.TempDir()
		cli := func(token string, args ...string) (string, error) {
			t.Helper()
			cmd := exec.CommandContext(ctx, binary, append([]string{"--server", h.URL, "--json", "state-backup"}, args...)...)
			cmd.Env = append(os.Environ(), "KRILL_TOKEN="+token, "XDG_CONFIG_HOME="+configHome, "HOME="+configHome)
			got, err := cmd.Output()
			return strings.TrimSpace(string(got)), err
		}
		if got, err := cli(op, "run", stateBackupFourth, "--wait"); err != nil {
			t.Fatalf("CLI start and wait: %v", err)
		} else {
			assertStateBackupOperation(t, got, stateBackupFourth, "stored")
		}
		if got, err := cli(op, "run", stateBackupFirst, "--wait"); err != nil {
			t.Fatalf("CLI repeat: %v", err)
		} else {
			assertStateBackupOperation(t, got, stateBackupFirst, "stored")
		}
		if got, err := cli(op, "status", stateBackupSecond); exitStatus(err) != 1 {
			t.Fatalf("CLI failed status exit: %v", err)
		} else {
			assertStateBackupOperation(t, got, stateBackupSecond, "failed")
		}
		if got, err := cli(op, "status", stateBackupThird); exitStatus(err) != 4 {
			t.Fatalf("CLI unknown status exit: %v", err)
		} else {
			assertStateBackupOperation(t, got, stateBackupThird, "unknown")
		}
		if _, err := cli(nonOp, "status"); exitStatus(err) != 6 {
			t.Fatalf("CLI authorization exit: %v", err)
		}
		lostContact.Store(true)
		if _, err := cli(op, "status", stateBackupFirst); exitStatus(err) != 4 {
			t.Fatalf("CLI status after losing contact exited %d, want 4", exitStatus(err))
		}
		_, err := cli(op, "status")
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || strings.Contains(string(exitErr.Stderr), "fixture-proxy-detail") ||
			!strings.Contains(string(exitErr.Stderr), "Service Unavailable") {
			t.Fatal("CLI did not report a safe proxy failure")
		}
	})

	t.Run("reply lost after result write failed", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `
			CREATE FUNCTION refuse_backup_result() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'fixture result write failure'; END; $$;
			CREATE TRIGGER refuse_backup_result BEFORE UPDATE ON state_backup_operations
			FOR EACH ROW EXECUTE FUNCTION refuse_backup_result();`); err != nil {
			t.Fatal(err)
		}
		const id = "fcad84c0-b9bc-4e01-9de8-33eb6c86c106"
		assertStateBackupOperation(t, checkREST(e, op, "POST", stateBackupRuns, operationInput(id), 202), id, "running")
		await(id, "unknown")
		assertStateBackupOperation(t, checkREST(restarted, op, "POST", stateBackupRuns, operationInput(id), 200), id, "unknown")
		objects, err := backup.List(ctx, dst, "agent-prefix/krill-state/", true)
		if err != nil || len(objects) != 4 {
			t.Fatal("expected a single new snapshot despite the lost result")
		}
	})
}

func assertStateBackupOperation(t *testing.T, body, id, status string) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &fields); err != nil {
		t.Fatal("expected a JSON operation")
	}
	if string(fields["id"]) != fmt.Sprintf("%q", id) || string(fields["status"]) != fmt.Sprintf("%q", status) {
		t.Fatalf("expected operation %s in status %s, got status %s", id, status, fields["status"])
	}
	for key := range fields {
		switch key {
		case "id", "status", "started_at", "finished_at":
		default:
			t.Fatal("operation exposes fields outside the contract")
		}
	}
}

func operationInput(id string) string { return fmt.Sprintf(`{"id":%q}`, id) }

func exitStatus(err error) int {
	if e, ok := err.(*exec.ExitError); ok {
		return e.ExitCode()
	}
	return 0
}

type stateBackupGate struct {
	docker.OneOffRunner
	gate    <-chan struct{}
	entered chan struct{}
	once    sync.Once
}

func (g *stateBackupGate) RunOneOff(ctx context.Context, spec docker.OneOffSpec, out io.Writer) error {
	g.once.Do(func() { close(g.entered) })
	select {
	case <-g.gate:
		return g.OneOffRunner.RunOneOff(ctx, spec, out)
	case <-ctx.Done():
		return ctx.Err()
	}
}
