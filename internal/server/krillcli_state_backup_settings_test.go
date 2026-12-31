package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/backup"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/statebackup"
	"github.com/proshik/krill/internal/testutil"
)

func TestStateBackupSettingsContract(t *testing.T) {
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgs := org.NewService(q)
	uid := mkUser(t, q, "state-operator@example.test")
	workspace, err := orgs.CreateOrg(ctx, uid, "Operator")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: uid, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	op := issueAPIToken(t, q, uid, workspace.ID, api.LevelOperator)
	write := issueAPIToken(t, q, uid, workspace.ID, api.LevelWrite)
	store := statebackup.NewDBStore(q)
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(ctx, statebackup.Settings{Bucket: "test-bucket", Recipient: identity.Recipient().String(), Schedule: "0 3 * * *", Retention: 14}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordRun(ctx, statebackup.Run{Trigger: statebackup.TriggerManual, Status: "ok", ObjectKey: "sensitive-object-name", Error: "sensitive-diagnostic", SizeBytes: 42, StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	srv := server.New(config.Config{AgentAPIEnabled: true}, auth.NewService(q), orgs, q, nil, nil, nil, nil)
	srv.SetStateBackup(statebackup.New(pool, nil, store, "", false), true)
	apiSvc := api.NewService(q, nil, nil)
	apiSvc.SetEnvTransactions(deploy.PoolConfigTx(pool))
	srv.SetAPI(api.NewAuthenticator(q, orgs), apiSvc)
	e := &linkEnv{h: srv.Router()}
	call := func(token, method, path, body string, status int) string {
		t.Helper()
		r := linkREST(e, token, method, path, body)
		if r.Code != status {
			t.Fatalf("%s %s: status %d, want %d: %s", method, path, r.Code, status, r.Body)
		}
		return r.Body.String()
	}
	body := call(op, http.MethodGet, stateBackupPath, "", 200)
	var got struct {
		Revision string `json:"revision"`
		Recent   []struct {
			Trigger string `json:"trigger"`
			Size    int    `json:"size_bytes"`
			Warning string `json:"warning"`
		} `json:"recent_runs"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if got.Revision == "" || len(got.Recent) != 1 || got.Recent[0].Trigger != "manual" || got.Recent[0].Size != 42 || got.Recent[0].Warning != "retention_incomplete" || strings.Contains(body, "sensitive-") {
		t.Fatalf("unexpected overview: %s", body)
	}
	path := stateBackupPath + "/settings"
	input, err := json.Marshal(map[string]any{"kind": "policy", "expected_revision": got.Revision, "schedule": "off", "retention": 9})
	if err != nil {
		t.Fatal(err)
	}
	call(write, http.MethodPut, path, string(input), 403)
	call(op, http.MethodPut, path, string(input), 200)
	call(op, http.MethodPut, path, string(input), 409)
	saved, err := store.LoadView(ctx)
	if err != nil || saved.Schedule != "" || saved.Retention != 9 || saved.Enabled {
		t.Fatalf("policy not saved as requested: %+v, %v", saved, err)
	}
	mcp := linkMCP(t, e, op)
	if text, fail := mcp("krill_state_backup_set_settings", `{"kind":"apply"}`); !fail || !strings.Contains(text, "protected_input_required") {
		t.Fatal("MCP did not require protected operator input")
	}
	if text, fail := mcp("krill_state_backup_set_settings", fmt.Sprintf(`{"kind":"policy","expected_revision":%q,"schedule":"off","retention":7}`, got.Revision)); !fail || !strings.Contains(text, "stale_revision") {
		t.Fatal("MCP did not reject a stale revision")
	}
	member, err := q.GetMembership(ctx, db.GetMembershipParams{OrganizationID: workspace.ID, UserID: uid})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: member.ID, Role: "member"}); err != nil {
		t.Fatal(err)
	}
	if text, fail := mcp("krill_state_backup_set_settings", `{"kind":"apply"}`); !fail || !strings.HasPrefix(text, "unauthorized:") {
		t.Fatal("existing MCP session kept lost org privileges")
	}
	if err := q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: member.ID, Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	assertRoleRevokedPAT(t, e, op, mcp)
	op = issueAPIToken(t, q, uid, workspace.ID, api.LevelOperator)
	mcp = linkMCP(t, e, op)
	if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: uid, IsAdmin: false}); err != nil {
		t.Fatal(err)
	}
	if text, fail := mcp("krill_state_backup_set_enabled", `{"enabled":true}`); !fail || !strings.HasPrefix(text, "forbidden:") {
		t.Fatal("existing MCP session kept lost instance privileges")
	}
	if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: uid, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(e.h)
	defer h.Close()
	cli := buildCLI(t, t.TempDir())
	cli(t, h.URL, op, "", 0, "state-backup", "settings", "--revision", stateBackupRevision(t, call(op, http.MethodGet, stateBackupPath, "", 200)), "--schedule", "off", "--retention", "8")
	out := cli(t, h.URL, op, "", 0, "--json", "state-backup", "status")
	if !strings.Contains(string(out), `"retention": 8`) {
		t.Fatal("built CLI did not see its policy write")
	}
	cli(t, h.URL, op, "", 3, "state-backup", "target", "--bucket", "not-used", "--recipient", identity.Recipient().String())

	for _, mode := range []struct {
		name    string
		handler http.Handler
		status  int
	}{
		{"fixed", server.InstalledIngressHTTP(pool, nil, &server.ClientIngressBackends{Config: config.Config{AgentAPIEnabled: true}}, panel.Tokens{}, api.NewService(q, nil, nil)), 423},
		{"return", server.IngressReturnHTTP(pool, config.Config{AgentAPIEnabled: true}, api.NewService(q, nil, nil)), 423},
		{"disabled", server.New(config.Config{}, nil, nil, q, nil, nil, nil, nil).Router(), 404},
	} {
		t.Run(mode.name, func(t *testing.T) {
			e := &linkEnv{h: mode.handler}
			if w := linkREST(e, op, http.MethodGet, stateBackupPath, ""); w.Code != 404 {
				t.Fatalf("overview HTTP status = %d, want 404", w.Code)
			}
			for _, suffix := range []string{"/settings", "/enabled", "/target"} {
				if w := linkREST(e, op, http.MethodPut, stateBackupPath+suffix, string(input)); w.Code != mode.status {
					t.Fatalf("%s HTTP status = %d, want %d", suffix, w.Code, mode.status)
				}
			}
			listener := httptest.NewServer(mode.handler)
			defer listener.Close()
			cli(t, listener.URL, op, "", 2, "state-backup", "settings", "--revision", got.Revision, "--schedule", "off", "--retention", "8")
			init := httptest.NewRecorder()
			mode.handler.ServeHTTP(init, mcpRequest("/mcp", mcpInitializeBody, op, ""))
			if mode.status == 404 {
				if init.Code != 404 {
					t.Fatalf("disabled MCP HTTP status = %d, want 404", init.Code)
				}
				return
			}
			sid := init.Header().Get("Mcp-Session-Id")
			if init.Code != 200 || sid == "" {
				t.Fatalf("restricted MCP could not initialize: HTTP %d", init.Code)
			}
			defer func() {
				r := mcpRequest("/mcp", "", op, sid)
				r.Method = http.MethodDelete
				mode.handler.ServeHTTP(httptest.NewRecorder(), r)
			}()
			list := httptest.NewRecorder()
			mode.handler.ServeHTTP(list, mcpRequest("/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, op, sid))
			var listed mcpRPCEnvelope
			var tools struct{ Tools []struct{ Name string } }
			if list.Code != 200 || json.Unmarshal(list.Body.Bytes(), &listed) != nil || listed.Error != nil || json.Unmarshal(listed.Result, &tools) != nil || len(tools.Tools) == 0 {
				t.Fatalf("restricted MCP did not list its allowed tools: HTTP %d", list.Code)
			}
			for _, tool := range tools.Tools {
				if strings.HasPrefix(tool.Name, "krill_state_backup_") {
					t.Fatalf("restricted MCP advertised %s", tool.Name)
				}
			}
		})
	}
}

func TestStateBackupCLISettingsWire(t *testing.T) {
	var requests atomic.Int32
	type reply struct {
		code int
		body string
	}
	var response atomic.Pointer[reply]
	response.Store(&reply{200, `{"status":"saved"}`})
	retention := make(chan int, 32)
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var in struct{ Retention int }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			w.WriteHeader(400)
			return
		}
		retention <- in.Retention
		rep := response.Load()
		w.Header().Set("Location", "/write-canary")
		w.WriteHeader(rep.code)
		_, _ = io.WriteString(w, rep.body)
	}))
	defer h.Close()
	cli := buildCLI(t, t.TempDir())
	args := []string{"state-backup", "settings", "--revision", strings.Repeat("a", 64), "--schedule", "off", "--retention", "010"}
	t.Run("decimal", func(t *testing.T) {
		cli(t, h.URL, "fixture-token", "", 0, args...)
		if got := <-retention; got != 10 {
			t.Fatalf("retention = %d, want 10", got)
		}
	})
	t.Run("reject before HTTP", func(t *testing.T) {
		before := requests.Load()
		cli(t, h.URL, "fixture-token", "", 2, append(args, "--retention=2")...)
		cli(t, h.URL, "fixture-token", "", 2, append(args[:len(args)-1:len(args)-1], "0x10")...)
		cli(t, h.URL, "fixture-token", "", 2, "state-backup", "target", "--bucket", "fixture", "--recipient", "age1fixture", "--retention", "10", "--retention=2")
		if requests.Load() != before {
			t.Fatal("invalid input reached the server")
		}
	})
	for _, tc := range []reply{
		{200, `{"status":"saved"}{}`}, {200, `{"status":"invalid","status":"saved"}`}, {200, `{"status":"saved","other":"write-canary"}`},
		{200, `{"status":"saved"}` + strings.Repeat(" ", 16<<10)}, {200, `{}`}, {307, "write-canary"}, {408, "write-canary"}, {499, "write-canary"}, {503, "write-canary"},
	} {
		response.Store(&tc)
		before := requests.Load()
		cli(t, h.URL, "fixture-token", "", 4, args...)
		if requests.Load() != before+1 {
			t.Fatal("submission was retried or redirected")
		}
	}
	response.Store(&reply{200, `{"status":"saved"}{}`})
	cli(t, h.URL, "fixture-token", "", 4, "state-backup", "pause", "--revision", strings.Repeat("a", 64), "--confirm-skip-snapshot")
	cli(t, h.URL, "fixture-token", "", 4, "state-backup", "resume", "--revision", strings.Repeat("a", 64))
}

func stateBackupRevision(t *testing.T, body string) string {
	t.Helper()
	var v struct {
		Revision string `json:"revision"`
	}
	if err := json.Unmarshal([]byte(body), &v); err != nil || v.Revision == "" {
		t.Fatal("missing revision")
	}
	return v.Revision
}

func TestStateBackupGrantAfterWait(t *testing.T) {
	secret.Init("synthetic-grant-test-key")
	t.Cleanup(func() { secret.Init("") })
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgs := org.NewService(q)
	uid := mkUser(t, q, "backup-grant@example.test")
	o, err := orgs.CreateOrg(ctx, uid, "Grant")
	if err != nil {
		t.Fatal(err)
	}
	setAdmin := func(on bool) {
		t.Helper()
		if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: uid, IsAdmin: on}); err != nil {
			t.Fatal(err)
		}
	}
	setAdmin(true)
	tok := issueAPIToken(t, q, uid, o.ID, api.LevelOperator)
	ageID, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	store := statebackup.NewDBStore(q)
	if err := store.Save(ctx, statebackup.Settings{Bucket: "initial", Recipient: ageID.Recipient().String(), Retention: 14}); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}, 1), make(chan struct{})
	var probes atomic.Int32
	var holdProbe atomic.Bool
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead || r.URL.Path != "/candidate" {
			w.WriteHeader(400)
			return
		}
		probes.Add(1)
		if !holdProbe.Load() {
			w.WriteHeader(400)
			return
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			w.WriteHeader(200)
		case <-r.Context().Done():
		}
	}))
	defer s3.Close()
	defer cancel()
	apiSvc := api.NewService(q, nil, nil)
	apiSvc.SetEnvTransactions(deploy.PoolConfigTx(pool))
	srv := server.New(config.Config{AgentAPIEnabled: true}, auth.NewService(q), orgs, q, nil, nil, nil, nil)
	srv.SetAPI(api.NewAuthenticator(q, orgs), apiSvc)
	srv.SetStateBackup(statebackup.New(pool, nil, store, "", true), true)
	e := &linkEnv{h: srv.Router()}
	revision := stateBackupRevision(t, linkREST(e, tok, "GET", stateBackupPath, "").Body.String())
	makeRequest := func(token, suffix string, body io.Reader) *http.Request {
		r := httptest.NewRequest(http.MethodPut, "https://fixture.test/api/v1"+stateBackupPath+suffix, body).WithContext(ctx)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		return r
	}
	makeApply := func(t *testing.T, token string) string {
		t.Helper()
		target := statebackup.Target{Endpoint: s3.URL, Bucket: "candidate", Region: "us-east-1", Recipient: ageID.Recipient().String(), Schedule: "off", Retention: 10}
		raw, err := json.Marshal(api.StateBackupSettingsInput{Kind: "preview", ExpectedRevision: revision, Target: &target})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, makeRequest(token, "/settings", strings.NewReader(string(raw))))
		var reply api.StateBackupSettingsResult
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply.Preview == nil || reply.Preview.Confirmation == "" {
			t.Fatalf("preview failed: %d", w.Code)
		}
		raw, err = json.Marshal(api.StateBackupTargetInput{ExpectedRevision: revision, Confirmation: reply.Preview.Confirmation, Target: reply.Preview.Target, AccessKey: "fixture-access", SecretKey: "fixture-secret"})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	await := func(t *testing.T, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	apply := makeApply(t, tok)
	t.Run("demoted while body pending", func(t *testing.T) {
		body, write := io.Pipe()
		defer write.Close()
		started, done := make(chan struct{}), make(chan struct{})
		w := httptest.NewRecorder()
		go func() {
			defer close(done)
			r := makeRequest(tok, "/target", body)
			r.Body = notifyingBackupBody{ReadCloser: body, started: started}
			e.h.ServeHTTP(w, r)
		}()
		await(t, started)
		setAdmin(false)
		if _, err := io.WriteString(write, apply); err != nil {
			t.Fatal(err)
		}
		write.Close()
		await(t, done)
		setAdmin(true)
		if w.Code != 403 || probes.Load() != 0 {
			t.Fatalf("demotion before probe: status %d, probes %d", w.Code, probes.Load())
		}
	})
	t.Run("MCP expiry after stock fence", func(t *testing.T) {
		call := linkMCP(t, e, tok)
		apiSvc.SetDomainWriteLock(func(ctx context.Context) (func(), error) {
			_, err := pool.Exec(ctx, `UPDATE api_tokens SET expires_at=clock_timestamp() WHERE user_id=$1`, uid)
			return func() {}, err
		})
		t.Cleanup(func() {
			apiSvc.SetDomainWriteLock(nil)
			if _, err := pool.Exec(ctx, `UPDATE api_tokens SET expires_at=NULL WHERE user_id=$1`, uid); err != nil {
				t.Error(err)
			}
		})
		in := fmt.Sprintf(`{"kind":"policy","expected_revision":%q,"schedule":"off","retention":2}`, revision)
		if text, failed := call("krill_state_backup_set_settings", in); !failed || !strings.HasPrefix(text, "forbidden:") {
			t.Fatal("MCP write did not recheck expiry")
		}
	})
	t.Run("stock fence refusal", func(t *testing.T) {
		apiSvc.SetDomainWriteLock(func(context.Context) (func(), error) { return nil, errors.New("private fence diagnostic") })
		defer apiSvc.SetDomainWriteLock(nil)
		w := linkREST(e, tok, "PUT", stateBackupPath+"/enabled", fmt.Sprintf(`{"expected_revision":%q,"enabled":false}`, revision))
		if w.Code != 423 || strings.Contains(w.Body.String(), "private fence diagnostic") {
			t.Fatalf("stock fence refusal status %d", w.Code)
		}
	})
	t.Run("demoted while settings row is locked", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `SELECT id FROM state_backup_settings WHERE id=1 FOR UPDATE`); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		w := httptest.NewRecorder()
		go func() {
			defer close(done)
			body := fmt.Sprintf(`{"kind":"policy","expected_revision":%q,"schedule":"off","retention":5}`, revision)
			e.h.ServeHTTP(w, makeRequest(tok, "/settings", strings.NewReader(body)))
		}()
		waitCtx, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			var waiting bool
			if err := pool.QueryRow(waitCtx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%state_backup_settings%')`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting {
				break
			}
			select {
			case <-done:
				t.Fatal("write finished without waiting for the settings lock")
			case <-waitCtx.Done():
				t.Fatal(waitCtx.Err())
			case <-tick.C:
			}
		}
		if err := q.SetUserAdmin(waitCtx, db.SetUserAdminParams{ID: uid, IsAdmin: false}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		await(t, done)
		setAdmin(true)
		if w.Code != 403 {
			t.Fatalf("demotion while waiting for row: HTTP %d", w.Code)
		}
	})
	t.Run("token revoked during probe", func(t *testing.T) {
		holdProbe.Store(true)
		done := make(chan struct{})
		w := httptest.NewRecorder()
		go func() {
			defer close(done)
			e.h.ServeHTTP(w, makeRequest(tok, "/target", strings.NewReader(apply)))
		}()
		await(t, entered)
		lockCtx, stop := context.WithTimeout(ctx, 2*time.Second)
		defer stop()
		_, err := pool.Exec(lockCtx, `DELETE FROM api_tokens WHERE user_id=$1`, uid)
		close(release)
		await(t, done)
		if err != nil {
			t.Fatalf("token revocation blocked on the S3 probe: %v", err)
		}
		if w.Code != 403 {
			t.Fatalf("revocation during probe: HTTP %d", w.Code)
		}
	})
	v, err := store.LoadView(ctx)
	if err != nil || v.Bucket != "initial" || v.Retention != 14 {
		t.Fatal("a refused mutation changed state backup settings")
	}
}

type notifyingBackupBody struct {
	io.ReadCloser
	started chan struct{}
}

func (b notifyingBackupBody) Read(p []byte) (int, error) {
	select {
	case <-b.started:
	default:
		close(b.started)
	}
	return b.ReadCloser.Read(p)
}

func TestStateBackupProtectedTarget(t *testing.T) {
	secret.Init("synthetic-state-key")
	t.Cleanup(func() { secret.Init("") })
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgs := org.NewService(q)
	uid := mkUser(t, q, "backup-target@example.test")
	o, err := orgs.CreateOrg(ctx, uid, "Target")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: uid, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	token := issueAPIToken(t, q, uid, o.ID, api.LevelOperator)
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	oldAccess, oldSecret := "synthetic-old-access", "synthetic-old-secret"
	var unexpected atomic.Int32
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { unexpected.Add(1); w.WriteHeader(403) }))
	defer old.Close()
	store := statebackup.NewDBStore(q)
	if err := store.Save(ctx, statebackup.Settings{Endpoint: old.URL, Bucket: "old-bucket", Region: "us-east-1", Prefix: "prior", Recipient: id.Recipient().String(), AccessKey: oldAccess, SecretKey: oldSecret, Retention: 14}); err != nil {
		t.Fatal(err)
	}
	srv := server.New(config.Config{AgentAPIEnabled: true}, auth.NewService(q), orgs, q, nil, nil, nil, nil)
	apiSvc := api.NewService(q, nil, nil)
	apiSvc.SetEnvTransactions(deploy.PoolConfigTx(pool))
	srv.SetAPI(api.NewAuthenticator(q, orgs), apiSvc)
	srv.SetStateBackup(statebackup.New(pool, nil, store, "", true), true)
	he := &linkEnv{h: srv.Router()}
	tlsServer := httptest.NewTLSServer(he.h)
	defer tlsServer.Close()
	request := func(method, path string, body any, code int) string {
		t.Helper()
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r, err := http.NewRequestWithContext(ctx, method, tlsServer.URL+"/api/v1"+path, strings.NewReader(string(b)))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		resp, err := tlsServer.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != code {
			t.Fatalf("%s %s: status %d, want %d, err=%v", method, path, resp.StatusCode, code, err)
		}
		for _, sensitive := range []string{oldAccess, oldSecret, id.String()} {
			if strings.Contains(string(out), sensitive) {
				t.Fatal("API exposed sensitive data")
			}
		}
		return string(out)
	}
	m := testutil.NewMinio(t)
	dst := backup.Destination{Endpoint: m.Endpoint, Bucket: m.Bucket(t, "protected-state"), Region: m.Region, AccessKey: m.AccessKey, SecretKey: m.SecretKey}
	if err := backup.CreateBucket(ctx, dst, true); err != nil {
		t.Fatal(err)
	}
	rev := stateBackupRevision(t, request(http.MethodGet, stateBackupPath, nil, 200))
	target := statebackup.Target{Endpoint: dst.Endpoint, Bucket: dst.Bucket, Region: dst.Region, Prefix: "next", Recipient: id.Recipient().String(), Schedule: "off", Retention: 10}
	intent := map[string]any{"kind": "preview", "expected_revision": rev, "target": target}
	mcp := linkMCP(t, he, token)
	previewArgs, err := json.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	if text, failed := mcp("krill_state_backup_set_settings", string(previewArgs)); failed || strings.Contains(text, "confirmation") || !strings.Contains(text, dst.Bucket) {
		t.Fatal("MCP preview was not a public-only projection of the candidate")
	}
	invalid := target
	invalid.Recipient = id.String()
	if text := request(http.MethodPut, stateBackupPath+"/settings", map[string]any{"kind": "preview", "expected_revision": rev, "target": invalid}, 400); !strings.Contains(text, "invalid_recipient") {
		t.Fatal("a private age identity was not refused as a recipient")
	}
	var reply struct {
		Preview statebackup.TargetPreview `json:"preview"`
	}
	if err := json.Unmarshal([]byte(request(http.MethodPut, stateBackupPath+"/settings", intent, 200)), &reply); err != nil || reply.Preview.Confirmation == "" || !reply.Preview.RequiresCredentials {
		t.Fatal("missing protected preview")
	}
	apply := api.StateBackupTargetInput{ExpectedRevision: rev, Confirmation: reply.Preview.Confirmation, Target: reply.Preview.Target, AccessKey: oldAccess, SecretKey: oldSecret}
	request(http.MethodPut, stateBackupPath+"/target", apply, 409)
	apply.AccessKey = dst.AccessKey
	request(http.MethodPut, stateBackupPath+"/target", apply, 409)
	apply.SecretKey = dst.SecretKey
	spoof := apply
	spoof.Target.Endpoint = old.URL
	request(http.MethodPut, stateBackupPath+"/target", spoof, 409)
	b, err := json.Marshal(apply)
	if err != nil {
		t.Fatal(err)
	}
	if rec := linkREST(he, token, http.MethodPut, stateBackupPath+"/target", string(b)); rec.Code != 409 || !strings.Contains(rec.Body.String(), "protected_input_required") {
		t.Fatal("plaintext write did not refuse")
	}
	request(http.MethodPut, stateBackupPath+"/target", apply, 200)
	request(http.MethodPut, stateBackupPath+"/target", apply, 409)
	if unexpected.Load() != 0 {
		t.Fatal("unconfirmed request reached old destination")
	}
	stored, err := store.Load(ctx)
	if err != nil || stored.Endpoint != dst.Endpoint || stored.Bucket != dst.Bucket || stored.Prefix != "next" || stored.SecretKey != dst.SecretKey || stored.Enabled {
		t.Fatal("confirmed configuration did not persist")
	}
	checked, err := q.GetStateBackupSettings(ctx)
	if err != nil || !strings.HasPrefix(checked.SecretKey, "enc:v1:") {
		t.Fatal("secret not encrypted")
	}
	orev := stateBackupRevision(t, request(http.MethodGet, stateBackupPath, nil, 200))
	next, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	rotated := reply.Preview.Target
	rotated.Recipient = next.Recipient().String()
	if text := request(http.MethodPut, stateBackupPath+"/settings", map[string]any{"kind": "preview", "expected_revision": orev, "target": rotated}, 400); !strings.Contains(text, "recipient_requires_new_namespace") {
		t.Fatal("the age recipient could be rotated in the old backup namespace")
	}
	request(http.MethodPut, stateBackupPath+"/enabled", map[string]any{"expected_revision": orev, "enabled": true}, 200)
	orev = stateBackupRevision(t, request(http.MethodGet, stateBackupPath, nil, 200))
	request(http.MethodPut, stateBackupPath+"/enabled", map[string]any{"expected_revision": orev, "enabled": false}, 409)
	request(http.MethodPut, stateBackupPath+"/enabled", map[string]any{"expected_revision": orev, "enabled": false, "confirm_skip_snapshot": true}, 200)
}
