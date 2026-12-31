package server_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"
)

func TestWorkspaceLiveGrantMatrix(t *testing.T) {
	f, pool := newProvisionServer(t, nil)
	op, m := dbOperator(t, f)
	h := &linkEnv{h: f.h}
	ctx := t.Context()
	tokens := map[api.Level]string{api.LevelOperator: op}
	for _, level := range []api.Level{api.LevelRead, api.LevelWrite, api.LevelProvision} {
		tokens[level] = issueAPIToken(t, f.q, m.UserID, f.orgID, level)
	}
	if _, err := pool.Exec(ctx, `UPDATE api_tokens SET created_at=now()-interval '1 year' WHERE user_id=$1`, m.UserID); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"member", "admin", "owner"} {
		if err := f.q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: m.ID, Role: role}); err != nil {
			t.Fatal(err)
		}
		for _, level := range []api.Level{api.LevelWrite, api.LevelProvision, api.LevelOperator} {
			if w := linkREST(h, tokens[level], "GET", "/workspace", ""); w.Code != 401 {
				t.Fatalf("role change retained %s token: %d", level, w.Code)
			}
			tokens[level] = issueAPIToken(t, f.q, m.UserID, f.orgID, level)
		}
		if _, err := pool.Exec(ctx, `UPDATE api_tokens SET created_at=now()-interval '1 year' WHERE user_id=$1`, m.UserID); err != nil {
			t.Fatal(err)
		}
		for _, instance := range []bool{false, true} {
			if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: m.UserID, IsAdmin: instance}); err != nil {
				t.Fatal(err)
			}
			for level, tok := range tokens {
				if w := linkREST(h, tok, "GET", "/workspace", ""); w.Code != 200 {
					t.Errorf("level %s role %s instance admin %t could not read: %d", level, role, instance, w.Code)
				}
				want := 403
				if level == api.LevelOperator && role != "member" && instance {
					want = 200
				}
				if w := linkREST(h, tok, "POST", "/projects", `{"name":"permission matrix"}`); w.Code != want {
					t.Errorf("level %s role %s instance admin %t write %d, want %d", level, role, instance, w.Code, want)
				}
			}
		}
	}
	op = tokens[api.LevelOperator]
	foreignOwner := mkUser(t, f.q, "separate-org@example.test")
	foreign, err := org.NewService(f.q).CreateOrg(ctx, foreignOwner, "Separate Org")
	if err != nil {
		t.Fatal(err)
	}
	p, err := org.NewService(f.q).CreateProject(ctx, foreign.ID, "Foreign", "")
	if err != nil {
		t.Fatal(err)
	}
	path := "/projects/" + i64(p.ID) + "/environments"
	if w := linkREST(h, op, "POST", path, fmt.Sprintf(`{"name":"forbidden env","expected_revision":%q}`, strings.Repeat("a", 64))); w.Code != 404 {
		t.Fatalf("operator discovered a foreign write target: %d", w.Code)
	}
}

func TestWorkspaceGrantAndIngressRecheckedAfterWait(t *testing.T) {
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgs := org.NewService(q)
	cfg := config.Config{AgentAPIEnabled: true}
	panel := server.New(cfg, auth.NewService(q), orgs, q, nil, nil, nil, nil)
	svc := api.NewService(q, nil, nil)
	svc.SetEnvTransactions(deploy.PoolConfigTx(pool))
	panel.SetAPI(api.NewAuthenticator(q, orgs), svc)
	f := seedProvisionOn(t, panel.Router(), q, orgs)
	op, m := dbOperator(t, f)
	h := &linkEnv{h: f.h}
	var catalog api.WorkspaceCatalog
	decodeInto(t, linkREST(h, op, "GET", "/workspace", ""), &catalog)
	p := catalog.Projects[0]
	path := func(id int64) string { return "/projects/" + i64(id) + "/rename" }
	body := fmt.Sprintf(`{"name":"must not persist","expected_revision":%q}`, p.Revision)
	svc.SetDomainWriteLock(func(context.Context) (func(), error) { return nil, errors.New("private ingress diagnostic") })
	if w := linkREST(h, op, "POST", path(p.ID), body); w.Code != 423 || strings.Contains(w.Body.String(), "private ingress") {
		t.Fatalf("stock fence refusal status %d", w.Code)
	}
	ts := httptest.NewServer(f.h)
	t.Cleanup(ts.Close)
	cli := buildCLI(t, t.TempDir())
	cli(t, ts.URL, op, "", 2, "rename-project", i64(p.ID), "must not persist", "--expected-revision", p.Revision)
	call := linkMCP(t, h, op)
	args := fmt.Sprintf(`{"project_id":%d,"name":"must not persist","expected_revision":%q}`, p.ID, p.Revision)
	if msg, failed := call("krill_rename_project", args); !failed || !strings.HasPrefix(msg, "ingress_locked:") || strings.Contains(msg, "private ingress") {
		t.Fatal("MCP did not return the redacted stock fence refusal")
	}
	for _, tc := range []struct{ demote, restore func(context.Context) error }{
		{func(ctx context.Context) error {
			return q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: m.ID, Role: "member"})
		}, func(ctx context.Context) error {
			return q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: m.ID, Role: "admin"})
		}},
		{func(ctx context.Context) error {
			return q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: m.UserID, IsAdmin: false})
		}, func(ctx context.Context) error {
			return q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: m.UserID, IsAdmin: true})
		}},
	} {
		svc.SetDomainWriteLock(func(ctx context.Context) (func(), error) { return func() {}, tc.demote(ctx) })
		if w := linkREST(h, op, "POST", path(999999), body); w.Code != 403 {
			t.Fatalf("role loss after initial authentication did not precede lookup: %d", w.Code)
		}
		if err := tc.restore(ctx); err != nil {
			t.Fatal(err)
		}
		if w := linkREST(h, op, "GET", "/whoami", ""); w.Code == 401 {
			op = issueAPIToken(t, q, m.UserID, f.orgID, api.LevelOperator)
		}
	}
	svc.SetDomainWriteLock(nil)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT id FROM projects WHERE id=$1 FOR NO KEY UPDATE`, p.ID); err != nil {
		t.Fatal(err)
	}
	var expiry time.Time
	if err := pool.QueryRow(ctx, `UPDATE api_tokens SET expires_at=clock_timestamp()+interval '2 seconds' WHERE user_id=$1 RETURNING expires_at`, m.UserID).Scan(&expiry); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() { done <- linkREST(h, op, "POST", path(p.ID), body).Code }()
	waitWorkspaceLock(t, pool, "LockWorkspaceProject")
	timer := time.NewTimer(time.Until(expiry) + 100*time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != 403 {
		t.Fatalf("write past expiry status %d", code)
	}
	row, err := q.GetProject(ctx, p.ID)
	if err != nil || row.Name != p.Name {
		t.Fatal("refused request mutated project", err)
	}
}

func waitWorkspaceLock(t *testing.T, pool *pgxpool.Pool, query string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var waiting bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE $1)`, "%-- name: "+query+" %").Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("query %s never waited on a DB lock", query)
		}
	}
}

func TestWorkspaceMCPTokenRevocationAndExpiry(t *testing.T) {
	f, pool := newProvisionServer(t, nil)
	op, m := dbOperator(t, f)
	ctx := t.Context()
	for _, kind := range []string{"expiry", "revoke"} {
		t.Run(kind, func(t *testing.T) {
			tok := op
			if kind == "revoke" {
				tok = issueAPIToken(t, f.q, m.UserID, f.orgID, api.LevelOperator)
			}
			init := httptest.NewRecorder()
			f.h.ServeHTTP(init, mcpRequest("/mcp", mcpInitializeBody, tok, ""))
			sid := init.Header().Get("Mcp-Session-Id")
			if init.Code != 200 || sid == "" {
				t.Fatal("MCP initialization failed")
			}
			request := func(token string) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				f.h.ServeHTTP(w, mcpRequest("/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"krill_workspace","arguments":{}}}`, token, sid))
				return w
			}
			if w := request(tok); w.Code != 200 || !strings.Contains(w.Body.String(), "projects") {
				t.Fatal("expected catalog before token invalidation")
			}
			if w := request(f.readTok); w.Code != 403 {
				t.Fatalf("different token used open session: %d", w.Code)
			}
			if kind == "expiry" {
				if _, err := pool.Exec(ctx, `UPDATE api_tokens SET expires_at=$2 WHERE user_id=$1`, m.UserID, time.Now().Add(-time.Hour)); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := pool.Exec(ctx, `DELETE FROM api_tokens WHERE user_id=$1`, m.UserID); err != nil {
					t.Fatal(err)
				}
			}
			if w := request(tok); w.Code != 401 {
				t.Fatalf("%s did not invalidate session request: %d", kind, w.Code)
			}
			if kind == "expiry" {
				if _, err := pool.Exec(ctx, `UPDATE api_tokens SET expires_at=NULL WHERE user_id=$1`, m.UserID); err != nil {
					t.Fatal(err)
				}
				r := mcpRequest("/mcp", "", tok, sid)
				r.Method = http.MethodDelete
				f.h.ServeHTTP(httptest.NewRecorder(), r)
			}
		})
	}
}
