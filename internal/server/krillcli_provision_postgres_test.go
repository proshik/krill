//go:build integration

package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os/exec"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/secret"
)

type provisionPostgres struct {
	noopEngine
	container string
}

func (p provisionPostgres) Exec(ctx context.Context, _ string, argv, _ []string, stdin io.Reader, stdout io.Writer) error {
	cmd := exec.CommandContext(ctx, "docker", append([]string{"exec", "-i", p.container}, argv...)...)
	cmd.Stdin, cmd.Stdout = stdin, stdout
	return cmd.Run()
}

func TestKrillCLIProvisionPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	pg, err := postgres.Run(ctx, "postgres:16-alpine", postgres.WithDatabase("postgres"), postgres.WithUsername("postgres"), postgres.WithPassword("fixture-password"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2)))
	if err != nil {
		t.Fatal(err)
	}
	testcontainers.CleanupContainer(t, pg)
	f, _ := newProvisionServer(t, provisionPostgres{container: pg.GetContainerID()})
	ts := httptest.NewServer(f.h)
	defer ts.Close()
	run := buildCLI(t, t.TempDir())
	out := run(t, ts.URL, f.provTok, "", 0, "create-database", f.envPath, "bot", "--db-server", "main")
	var result api.DatabaseResult
	if json.Unmarshal(out, &result) != nil || !result.Created {
		t.Fatal("expected a new database")
	}
	ld, err := f.q.GetLogicalDatabase(ctx, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	password, err := secret.Dec(ld.Password)
	if err != nil || password == "" || bytes.Contains(out, []byte(password)) {
		t.Fatal("missing or disclosed database credentials")
	}
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Database, cfg.User, cfg.Password = "bot", "bot", password
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal("generated credentials cannot connect to the logical database")
	}
	defer conn.Close(ctx)
	var owner bool
	if err := conn.QueryRow(ctx, "SELECT pg_get_userbyid(datdba) = current_user FROM pg_database WHERE datname=current_database()").Scan(&owner); err != nil || !owner {
		t.Fatal("logical database is not owned by the generated role")
	}
}
