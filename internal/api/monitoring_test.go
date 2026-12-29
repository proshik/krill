package api_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/testutil"
)

func TestMonitoringStableSnapshot(t *testing.T) {
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	if err := q.UpsertNodeCapacity(ctx, db.UpsertNodeCapacityParams{Node: "control-plane", Ncpu: 2}); err != nil {
		t.Fatal(err)
	}
	s := api.NewService(q, nil, nil)
	s.SetEnvTransactions(func(ctx context.Context, opts pgx.TxOptions, read func(pgx.Tx) error) error {
		return pgx.BeginTxFunc(ctx, pool, opts, func(tx pgx.Tx) error {
			// Commit a capacity change from another connection after the snapshot starts.
			if _, err := db.New(tx).ListNodeCapacity(ctx); err != nil {
				return err
			}
			if err := q.UpsertNodeCapacity(ctx, db.UpsertNodeCapacityParams{Node: "control-plane", Ncpu: 4}); err != nil {
				return err
			}
			if _, err := pool.Exec(ctx, `INSERT INTO metric_samples (node, component, ts, cpu_pct, mem_bytes)
				VALUES ('control-plane', 'test', now()-interval '5 seconds', 100, 80)`); err != nil {
				return err
			}
			return read(tx)
		})
	})
	id := api.Identity{Level: api.LevelOperator, Role: auth.RoleOwner, InstanceAdmin: true}
	for _, want := range []int{2, 4} {
		r, err := s.Monitoring(ctx, id, api.MonitoringInput{Range: new("1h")})
		if err != nil || len(r.Nodes) != 1 || r.Nodes[0].NCPU == nil || *r.Nodes[0].NCPU != want || r.Nodes[0].CapacitySampledAt.After(r.AsOf) {
			t.Fatalf("expected %d cores in the corresponding snapshot: %v", want, err)
		}
		n := r.Nodes[0]
		if (n.Current != nil) != (want == 4) || (n.History[len(n.History)-1] != nil) != (want == 4) {
			t.Fatal("usage and capacity must see the same commits")
		}
		s.SetEnvTransactions(deploy.PoolConfigTx(pool))
	}
}

func TestMonitoringRejectsAmbiguousNode(t *testing.T) {
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	if _, err := q.CreateClusterNode(t.Context(), db.CreateClusterNodeParams{Name: "control-plane"}); err != nil {
		t.Fatal(err)
	}
	s := api.NewService(q, nil, nil)
	s.SetEnvTransactions(deploy.PoolConfigTx(pool))
	id := api.Identity{Level: api.LevelOperator, Role: auth.RoleOwner, InstanceAdmin: true}
	r, err := s.Monitoring(t.Context(), id, api.MonitoringInput{Range: new("1h")})
	if e, ok := errors.AsType[*api.Error](err); !ok || e.Code != api.CodeConflict || len(r.Nodes) != 0 {
		t.Fatalf("expected conflict instead of merged nodes: %v", err)
	}
}

func TestMonitoringBeforeLookup(t *testing.T) {
	s := api.NewService(nil, nil, nil)
	bad := "2h"
	for _, id := range []api.Identity{
		{Level: api.LevelRead, Role: auth.RoleOwner, InstanceAdmin: true},
		{Level: api.LevelWrite, Role: auth.RoleOwner, InstanceAdmin: true},
		{Level: api.LevelProvision, Role: auth.RoleAdmin, InstanceAdmin: true},
		{Level: api.LevelOperator, Role: auth.RoleMember, InstanceAdmin: true},
		{Level: api.LevelOperator, Role: auth.RoleOwner},
	} {
		for _, window := range []*string{nil, &bad} {
			_, err := s.Monitoring(t.Context(), id, api.MonitoringInput{Range: window})
			if e, ok := errors.AsType[*api.Error](err); !ok || e.Code != api.CodeForbidden {
				t.Fatalf("%+v: expected forbidden, got %v", id, err)
			}
		}
	}
}

func TestMonitoringBoundsAndFreshness(t *testing.T) {
	ctx := t.Context()
	tx, err := testutil.NewTestDB(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	// PostgreSQL now() is constant within a transaction, including at both edges.
	_, err = tx.Exec(ctx, `INSERT INTO metric_samples (node, component, ts, cpu_pct, mem_bytes) VALUES
		('control-plane','a',now()-interval '1 hour 1 microsecond',900,900),
		('control-plane','a',now()-interval '1 hour',10,10),
		('control-plane','a',now()-interval '59 minutes 30 seconds',30,30),
		('control-plane','b',now()-interval '1 hour',5,5),
		('control-plane','a',now()-interval '59 minutes',0,0),
		('control-plane','a',now()-interval '2 minutes',0,0),
		('control-plane','b',now()-interval '2 minutes 1 microsecond',50,50),
		('control-plane','a',now(),800,800),
		('control-plane','a',now()+interval '1 hour',700,700),
		('former','a',now()-interval '3 hours',10,10)`)
	if err != nil {
		t.Fatal(err)
	}
	s := api.NewService(db.New(tx), nil, nil)
	s.SetEnvTransactions(func(_ context.Context, _ pgx.TxOptions, read func(pgx.Tx) error) error { return read(tx) })
	s.SetSelfComponentFn(func() string { return "a" })
	s.SetMetricsInterval(30 * time.Second)
	id := api.Identity{Level: api.LevelOperator, Role: auth.RoleAdmin, InstanceAdmin: true}
	for _, window := range []string{"1h", "6h", "24h"} {
		r, err := s.Monitoring(ctx, id, api.MonitoringInput{Range: &window})
		if err != nil {
			t.Fatal(err)
		}
		span, _ := time.ParseDuration(window)
		if r.Range != window || r.AsOf.Sub(*r.Start) != span || r.AsOf.Sub(r.FreshSince) != 2*time.Minute {
			t.Fatal("wrong range or freshness cutoff")
		}
		n := r.Nodes[0]
		if n.Node != "control-plane" || !n.Listed || n.Stale || n.Current == nil ||
			n.Current.CPUCorePct != 0 || n.Current.MemoryBytes != 0 || n.CPUNodePct != nil ||
			n.MemoryTotalBytes != nil || n.LastSampleAt == nil || !n.LastSampleAt.Equal(r.FreshSince) {
			t.Fatalf("zero with unknown capacity: %+v", n)
		}
		if window == "1h" {
			if len(r.Nodes) != 1 || len(n.History) != 60 || n.History[0] == nil || n.History[0].CPUCorePct != 25 ||
				n.History[0].MemoryBytes != 25 || n.History[1] == nil || n.History[1].MemoryBytes != 0 ||
				n.History[2] != nil || n.History[59] != nil {
				t.Fatal("expected half-open buckets, sum of component means and gaps")
			}
		} else {
			if len(r.Nodes) != 2 || r.Nodes[1].Groups["control"] != nil {
				t.Fatal("a worker container with the same name is not the control plane")
			}
			gone := r.Nodes[1]
			if gone.Node != "former" || gone.Listed || !gone.Stale || gone.Current != nil || gone.LastSampleAt == nil ||
				len(gone.History) != 240 || window == "6h" && (gone.History[120] == nil || gone.History[120].MemoryBytes != 10) {
				t.Fatalf("historical node: %+v", gone)
			}
		}
	}
}

func TestMonitoringRefusesPartialTotals(t *testing.T) {
	pool := testutil.NewTestDB(t)
	_, err := pool.Exec(t.Context(), `INSERT INTO node_capacity (node) SELECT 'worker-' || i FROM generate_series(1,64) i`)
	if err != nil {
		t.Fatal(err)
	}
	s := api.NewService(db.New(pool), nil, nil)
	s.SetEnvTransactions(deploy.PoolConfigTx(pool))
	id := api.Identity{Level: api.LevelOperator, Role: auth.RoleAdmin, InstanceAdmin: true}
	r, err := s.Monitoring(t.Context(), id, api.MonitoringInput{})
	if e, ok := errors.AsType[*api.Error](err); !ok || e.Code != api.CodeUnavailable || len(r.Nodes) != 0 {
		t.Fatalf("expected no partial cluster for 65 nodes: %v", err)
	}
}
