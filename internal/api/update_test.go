package api

import (
	"context"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/proshik/krill/internal/auth"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/testutil"
)

func TestUpdateOperatorReservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	if err := auth.NewService(q).SeedAdmin(ctx, "operator@example.test", "fixture-password"); err != nil {
		t.Fatal(err)
	}
	var id Identity
	if err := pool.QueryRow(ctx, `INSERT INTO api_tokens(user_id,org_id,name,prefix,token_hash,level) SELECT user_id,organization_id,'local','fixture','fixture','operator' FROM members LIMIT 1 RETURNING id,user_id,org_id`).Scan(&id.TokenID, &id.UserID, &id.OrgID); err != nil {
		t.Fatal(err)
	}
	t.Run("role at connection limit", func(t *testing.T) {
		name := pool.Config().ConnConfig.Database
		role := pgx.Identifier{name}.Sanitize()
		if _, err := pool.Exec(ctx, `CREATE ROLE `+role+` LOGIN CONNECTION LIMIT 1 PASSWORD 'fixture'`); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := pool.Exec(context.Background(), `DROP OWNED BY `+role+`; DROP ROLE `+role); err != nil {
				t.Error(err)
			}
		}()
		if _, err := pool.Exec(ctx, `GRANT SELECT,UPDATE ON api_tokens,users,members TO `+role); err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(pool.Config().ConnString())
		if err != nil {
			t.Fatal(err)
		}
		u.User = url.UserPassword(name, "fixture")
		limited, err := pgxpool.New(ctx, u.String())
		if err != nil {
			t.Fatal(err)
		}
		defer limited.Close()
		if err := limited.Ping(ctx); err != nil {
			t.Fatal(err)
		}
		var pgErr *pgconn.PgError
		if extra, err := pgx.Connect(ctx, u.String()); err == nil {
			extra.Close(ctx)
			t.Fatal("second connection was not refused")
		} else if !errors.As(err, &pgErr) || pgErr.Code != "53300" {
			t.Fatalf("unexpected connection error: %v", err)
		}
		s := NewUpdates(nil, nil, limited)
		for _, step := range []string{"reservation", "replay"} {
			if err := s.admit(ctx, id, func() error { return nil }); err != nil {
				t.Errorf("%s with idle pooled connection: %v", step, err)
			}
		}
	})
	svc := NewUpdates(nil, nil, pool)
	guard := func(ctx context.Context, save func() error) error { return svc.admit(ctx, id, save) }
	if err := guard(ctx, func() error {
		for _, table := range []string{"api_tokens", "users", "members"} {
			var pgErr *pgconn.PgError
			_, err := pool.Exec(ctx, "SELECT 1 FROM "+table+" FOR UPDATE NOWAIT")
			if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
				t.Errorf("%s not locked during reservation: %v", table, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Losing the request after saving is different from losing the database
	// connection before COMMIT. Only the first can proceed with the restart.
	request, disconnect := context.WithCancel(ctx)
	defer disconnect()
	if err := guard(request, func() error { disconnect(); return nil }); err != nil {
		t.Fatalf("admission cancelled after save: %v", err)
	}
	var unavailable *Error
	err := guard(ctx, func() error {
		var killed bool
		if err := pool.QueryRow(ctx, `SELECT pg_terminate_backend(pid, 2000)
			FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid()
			AND state='idle in transaction' AND query LIKE 'WITH grant_rows AS MATERIALIZED%'`).Scan(&killed); err != nil || !killed {
			t.Fatalf("could not interrupt the test transaction: %v", err)
		}
		return nil
	})
	if !errors.As(err, &unavailable) || unavailable.Code != CodeUnavailable {
		t.Fatalf("commit failure did not stop admission: %v", err)
	}
	refused := errors.New("reservation failed")
	if err := guard(ctx, func() error { return refused }); !errors.Is(err, refused) {
		t.Fatalf("lost persistence failure: %v", err)
	}
	// Hold the membership row without changing it first, so the admission
	// acquires token and user locks before waiting for membership.
	roleTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer roleTx.Rollback(ctx)
	if _, err := roleTx.Exec(ctx, `SELECT id FROM members WHERE user_id=$1 FOR UPDATE`, id.UserID); err != nil {
		t.Fatal(err)
	}
	roleDone := make(chan error, 1)
	go func() { roleDone <- guard(ctx, func() error { return nil }) }()
	waitForLock := func(pid uint32, done <-chan error) {
		t.Helper()
		for {
			var blocked bool
			if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))`, int32(pid)).Scan(&blocked); err != nil {
				t.Fatal(err)
			}
			if blocked {
				return
			}
			select {
			case err := <-done:
				t.Fatalf("did not wait for revocation: %v", err)
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	waitForLock(roleTx.Conn().PgConn().PID(), roleDone)
	for _, table := range []string{"api_tokens", "users"} {
		var pgErr *pgconn.PgError
		_, err := pool.Exec(ctx, "SELECT 1 FROM "+table+" FOR UPDATE NOWAIT")
		if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			t.Errorf("%s not locked before members: %v", table, err)
		}
	}
	if err := roleTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-roleDone; err != nil {
		t.Fatalf("admission after unchanged membership lock: %v", err)
	}
	oldToken := id.TokenID
	for _, role := range []string{"member", "owner"} {
		if _, err := pool.Exec(ctx, `UPDATE members SET role=$2 WHERE user_id=$1`, id.UserID, role); err != nil {
			t.Fatal(err)
		}
		var denied *Error
		if err := guard(ctx, func() error { t.Error("revoked PAT admitted"); return nil }); !errors.As(err, &denied) || denied.Code != CodeForbidden {
			t.Fatalf("old PAT after %s: %v", role, err)
		}
	}
	if err := pool.QueryRow(ctx, `INSERT INTO api_tokens(user_id,org_id,name,prefix,token_hash,level) VALUES($1,$2,'replacement','fixture','fixture','operator') RETURNING id`, id.UserID, id.OrgID).Scan(&id.TokenID); err != nil {
		t.Fatal(err)
	}
	if id.TokenID == oldToken {
		t.Fatal("replacement reused the old PAT ID")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "DELETE FROM api_tokens WHERE id=$1", id.TokenID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	saved := make(chan struct{}, 1)
	go func() { done <- guard(ctx, func() error { saved <- struct{}{}; return nil }) }()
	waitForLock(tx.Conn().PgConn().PID(), done)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var denied *Error
	if err := <-done; !errors.As(err, &denied) || denied.Code != CodeForbidden || len(saved) != 0 {
		t.Fatalf("revocation lost: err=%v saved=%d", err, len(saved))
	}
}
