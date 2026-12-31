package server_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"
)

func TestSystemsLiveGrantAfterWait(t *testing.T) {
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
	var start api.EnvironmentSystems
	decodeInto(t, linkREST(h, op, "GET", "/environments/"+i64(f.envID)+"/systems", ""), &start)
	change := func(env int64) string {
		return fmt.Sprintf(`{"environment_id":%d,"expected_revision":%q,"name":"must not appear"}`, env, start.Revision)
	}
	post := func(env int64) int { return linkREST(h, op, "POST", "/systems/create", change(env)).Code }
	svc.SetDomainWriteLock(func(context.Context) (func(), error) { return nil, errors.New("private ingress details") })
	if code := post(f.envID); code != 423 {
		t.Fatalf("gateway ownership failure: %d", code)
	}
	for _, tc := range []struct {
		name            string
		revoke, restore func(context.Context) error
	}{
		{"org role", func(ctx context.Context) error {
			return q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: m.ID, Role: "member"})
		}, func(ctx context.Context) error {
			return q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: m.ID, Role: "admin"})
		}},
		{"instance role", func(ctx context.Context) error {
			return q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: m.UserID, IsAdmin: false})
		}, func(ctx context.Context) error {
			return q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: m.UserID, IsAdmin: true})
		}},
	} {
		svc.SetDomainWriteLock(func(ctx context.Context) (func(), error) { return func() {}, tc.revoke(ctx) })
		if code := post(999999); code != 403 {
			t.Fatalf("%s checked after lookup: %d", tc.name, code)
		}
		if err := tc.restore(ctx); err != nil {
			t.Fatal(err)
		}
		if w := linkREST(h, op, "GET", "/whoami", ""); w.Code == 401 {
			op = issueAPIToken(t, q, m.UserID, f.orgID, api.LevelOperator)
		}
	}
	// The bearer reaches the gateway while valid; it expires while the DB target is locked.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT id FROM environments WHERE id=$1 FOR UPDATE`, f.envID); err != nil {
		t.Fatal(err)
	}
	var expiry time.Time
	if err := pool.QueryRow(ctx, `UPDATE api_tokens SET expires_at=clock_timestamp()+interval '1 second' WHERE user_id=$1 RETURNING expires_at`, m.UserID).Scan(&expiry); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	svc.SetDomainWriteLock(func(context.Context) (func(), error) { close(entered); return func() {}, nil })
	done := make(chan int, 1)
	go func() { done <- post(f.envID) }()
	select {
	case <-entered:
	case code := <-done:
		t.Fatalf("request did not reach the gateway: %d", code)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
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
		t.Fatalf("grant expired during DB wait: %d", code)
	}
	if groups, err := q.ListSystemsByEnvironment(ctx, f.envID); err != nil || len(groups) != 0 {
		t.Fatalf("denied request changed groups: %v %v", groups, err)
	}
}
