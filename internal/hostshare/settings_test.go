package hostshare

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A promotion paused on its target holds B's application row. Adding B to
// the second host must not hold A's claim while waiting for that parent.
func TestDomainAddVersusConditionalEditAndPromotion(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	a, b := f.appWithPrimary(t, f.envID, "a"), f.appWithPrimary(t, f.envID, "b")
	add := func(app int64, host, path string) int64 {
		t.Helper()
		d, err := f.store.Add(ctx, AddParams{AppID: app, Host: host, Paths: []string{path}})
		if err != nil {
			t.Fatal(err)
		}
		return d.ID
	}
	const h1, h2 = "one.example.test", "two.example.test"
	add(b.ID, h1, "/b")
	add(a.ID, h1, "/a")
	add(a.ID, h2, "/a")
	target := add(b.ID, "next.example.test", "/b")
	before, err := f.store.DomainSettings(ctx, a.ID, h1)
	if err != nil {
		t.Fatal(err)
	}
	gate, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback(context.Background())
	if _, err := gate.Exec(ctx, `SELECT id FROM domains WHERE id=$1 FOR UPDATE`, target); err != nil {
		t.Fatal(err)
	}
	wait := func(n int, done <-chan error) bool {
		t.Helper()
		for {
			var blocked int
			if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&blocked); err != nil {
				t.Fatal(err)
			}
			if blocked >= n {
				return false
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
				return true
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	promoted, added, edited := make(chan error, 1), make(chan error, 1), make(chan error, 1)
	go func() { promoted <- f.store.MakePrimary(ctx, target) }()
	wait(1, nil)
	go func() {
		_, err := f.store.Add(ctx, AddParams{AppID: b.ID, Host: h2, Paths: []string{"/b"}})
		added <- err
	}()
	wait(2, nil)
	go func() {
		_, err := f.store.SetDomainSetting(ctx, a.ID, h1, before.Revision, Exposure, true)
		edited <- err
	}()
	finished := wait(3, edited)
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-promoted; err != nil {
		t.Error(err)
	}
	if err := <-added; err != nil {
		t.Error(err)
	}
	if !finished {
		if err := <-edited; err != nil {
			t.Error(err)
		}
	}
}

func TestConditionalPromotionWaitsForPreviousPrimaryEdit(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	app := f.appWithPrimary(t, f.envID, "web")
	next, err := f.store.Add(ctx, AddParams{AppID: app.ID, Host: "next.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	before, err := f.store.DomainSettings(ctx, app.ID, next.Host)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `UPDATE domains SET allowed_ips='192.0.2.1/32' WHERE application_id=$1 AND is_primary`, app.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.store.SetDomainSetting(ctx, app.ID, next.Host, before.Revision, Primary, true)
		done <- err
	}()
	for {
		var blocked bool
		if err := f.store.pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, tx.Conn().PgConn().PID()).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrStaleDomain) {
		t.Fatalf("stale promotion after protection edit: %v", err)
	}
	if got := primaryOf(t, f, app.ID); got.Host != app.Domain || got.AllowedIps != "192.0.2.1/32" {
		t.Fatal("promotion displaced the edited primary")
	}
}
