//go:build integration

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/testutil"
	"github.com/proshik/krill/internal/traefik"
)

func TestFixedIngressRecoveryWaitsForEnqueueOutcome(t *testing.T) {
	pool := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	q := db.New(pool)
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	u, err := q.CreateUser(ctx, db.CreateUserParams{Email: "fixture@example.test", PasswordHash: "fixture"})
	must(t, err)
	o, err := q.CreateOrganization(ctx, db.CreateOrganizationParams{Name: "Org", Slug: "org", OwnerID: u.ID})
	must(t, err)
	p, err := q.CreateProject(ctx, db.CreateProjectParams{OrganizationID: o.ID, Name: "Project", Slug: "project"})
	must(t, err)
	e, err := q.CreateEnvironment(ctx, db.CreateEnvironmentParams{ProjectID: p.ID, Name: "Environment", Slug: "environment"})
	must(t, err)
	a, err := q.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: e.ID, Name: "App", SourceType: "image", Image: "fixture/app", Tag: "old", Domain: "hook.example.test"})
	must(t, err)
	cfg := pool.Config()
	cfg.MaxConns = 1
	cfg.ConnConfig.RuntimeParams["application_name"] = "fixed-ingress-recovery-fixture"
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	recovery, err := pgxpool.NewWithConfig(ctx, cfg)
	must(t, err)
	defer recovery.Close()
	h := &fixedIngressHandoff{pool: recovery}
	for _, tc := range []struct {
		name, want string
		finish     func(context.Context, pgx.Tx) error
	}{{"commit", "running", func(ctx context.Context, tx pgx.Tx) error { return tx.Commit(ctx) }},
		{"rollback", "unaccepted", func(ctx context.Context, tx pgx.Tx) error { return tx.Rollback(ctx) }}} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			must(t, err)
			defer tx.Rollback(ctx)
			_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('installed-ingress-deploy:' || $1::text, 0))`, strconv.FormatInt(a.ID, 10))
			must(t, err)
			d, err := db.New(tx).CreateDeployment(ctx, db.CreateDeploymentParams{ApplicationID: a.ID, Trigger: deploy.TriggerManual})
			must(t, err)
			journal := traefik.InstalledIngressDeploy{ID: d.ID, Repository: a.Image, OldTag: a.Tag, Tag: "new", Phase: handoffPlanned}
			if tc.name == "rollback" {
				blocked, stop := context.WithTimeout(ctx, 200*time.Millisecond)
				state, err := h.recoverDeployState(blocked, a.ID, journal)
				stop()
				if !errors.Is(err, context.DeadlineExceeded) || state != "" {
					t.Fatalf("unknown outcome was classified: state=%q err=%v", state, err)
				}
			}
			type result struct {
				state string
				err   error
			}
			done := make(chan result, 1)
			go func() {
				state, err := h.recoverDeployState(ctx, a.ID, journal)
				done <- result{state, err}
			}()
			must(t, awaitIngress(ctx, func(ctx context.Context) error {
				var waiting bool
				err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE application_name='fixed-ingress-recovery-fixture' AND wait_event='advisory')`).Scan(&waiting)
				if err == nil && !waiting {
					err = errors.New("recovery has not reached the advisory lock")
				}
				return err
			}))
			must(t, tc.finish(ctx, tx))
			got := <-done
			if got.err != nil || got.state != tc.want {
				t.Fatalf("after %s: state=%q err=%v, want %q", tc.name, got.state, got.err, tc.want)
			}
		})
	}
}

func TestIngressCLIRefusesUninstalledBinary(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "krill")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build krill: %v\n%s", err, out)
	}
	for _, tt := range []struct {
		verb string
		code int
		want string
	}{
		{"status", 3, "requires a root-operated Linux/systemd host installation"},
		{"start", 3, "requires a root-operated Linux/systemd host installation"},
		{"confirm", 3, "requires a root-operated Linux/systemd host installation"},
		{"return", 3, "requires a root-operated Linux/systemd host installation"},
		{"invalid", 2, "usage: krill ingress start|status|confirm|return"},
	} {
		t.Run(tt.verb, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), binary, "ingress", tt.verb)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
			out, err := cmd.CombinedOutput()
			exit, ok := err.(*exec.ExitError)
			if !ok || exit.ExitCode() != tt.code || !strings.Contains(string(out), tt.want) {
				t.Fatalf("krill ingress %s: exit=%v, output=%q; want exit=%d and %q", tt.verb, err, out, tt.code, tt.want)
			}
		})
	}
}
