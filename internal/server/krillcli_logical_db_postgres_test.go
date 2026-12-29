//go:build integration

package server_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	db "github.com/proshik/krill/internal/database/gen"
)

func TestLogicalDBAPIPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	pg, err := postgres.Run(ctx, "postgres:16-alpine", postgres.WithDatabase("store"), postgres.WithUsername("postgres"), postgres.WithPassword("fixture-password"), testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2)))
	if err != nil {
		t.Fatal(err)
	}
	testcontainers.CleanupContainer(t, pg)
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal("fixture connection string")
	}
	holder, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("holder connection")
	}
	defer holder.Close(ctx)
	waiter, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("waiter connection")
	}
	defer waiter.Close(ctx)
	if _, err = holder.Exec(ctx, "SELECT pg_advisory_lock(42)"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := waiter.Exec(ctx, "SELECT pg_advisory_lock(42)"); done <- err }()
	defer func() {
		if _, err := holder.Exec(ctx, "SELECT pg_advisory_unlock(42)"); err != nil {
			t.Error(err)
			cancel()
		}
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for {
		var waiting bool
		if err := holder.QueryRow(ctx, "SELECT EXISTS (SELECT FROM pg_locks WHERE locktype='advisory' AND NOT granted)").Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	f, _ := newProvisionServer(t, provisionPostgres{container: pg.GetContainerID()})
	op, _ := dbOperator(t, f)
	ld, err := f.q.CreateLogicalDatabase(ctx, db.CreateLogicalDatabaseParams{InstanceID: f.instID, EnvironmentID: f.envID, Name: "logical", DbName: "store", Username: "postgres", Password: "write-canary"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(f.h)
	defer ts.Close()
	e := &linkEnv{h: f.h}
	w := linkREST(e, op, "GET", dbRoute+"/"+i64(ld.ID)+"/stats", "")
	text, failed := linkMCP(t, e, op)("krill_database_stats", `{"environment":"proj/prod","database_id":`+i64(ld.ID)+`}`)
	if w.Code != 200 || failed {
		t.Fatalf("stats REST %d, MCP failure %t", w.Code, failed)
	}
	cli := buildCLI(t, t.TempDir())(t, ts.URL, op, "", 0, "database-stats", f.envPath, i64(ld.ID))
	for _, raw := range [][]byte{w.Body.Bytes(), []byte(text), cli} {
		var counters map[string]int
		if json.Unmarshal(raw, &counters) != nil || counters["max_connections"] < 20 || counters["database_connections"] != 2 || counters["total_connections"] < 3 || counters["advisory_locks"] != 1 {
			t.Fatal("wrong connection budget or waiter counted as a held lock")
		}
	}
	missing, _, _ := dataFixture(t, f)
	if w := linkREST(e, op, "GET", dbRoute+"/"+i64(missing.ID)+"/stats", ""); w.Code != 503 {
		t.Fatalf("absent physical database: %d", w.Code)
	}
}
