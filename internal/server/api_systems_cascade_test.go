package server_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
)

func TestSystemsCascadeLocking(t *testing.T) {
	f, pool := newProvisionServer(t, nil)
	ctx := t.Context()
	op, _ := dbOperator(t, f)
	h := &linkEnv{h: f.h}
	env, err := f.q.GetEnvironment(ctx, f.envID)
	if err != nil {
		t.Fatal(err)
	}
	group, err := f.q.CreateSystem(ctx, db.CreateSystemParams{EnvironmentID: env.ID, Name: "group"})
	if err != nil {
		t.Fatal(err)
	}
	newApp := func(name string) int64 {
		t.Helper()
		a, err := f.q.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: env.ID, Name: name, Image: "placeholder", Tag: "1", Domain: name + ".example.test", Port: 80, SourceType: "image", DockerfilePath: "Dockerfile"})
		if err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	t.Run("delete application first", func(t *testing.T) {
		app := newApp("delete-first")
		var snap api.EnvironmentSystems
		decodeInto(t, linkREST(h, op, "GET", "/environments/"+i64(env.ID)+"/systems", ""), &snap)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if err := db.New(tx).DeleteApplication(ctx, app); err != nil {
			t.Fatal(err)
		}
		result := make(chan int, 1)
		go func() {
			body := fmt.Sprintf(`{"environment_id":%d,"application_id":%d,"system_id":%d,"expected_revision":%q}`, env.ID, app, group.ID, snap.Revision)
			result <- linkREST(h, op, "POST", "/systems/add", body).Code
		}()
		awaitGroupingWaiters(t, pool, "LockSystemApplications", 1)
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if code := <-result; code != 404 {
			t.Fatalf("application vanished before grouping: %d", code)
		}
	})
	t.Run("grouping before application deletion", func(t *testing.T) {
		app := newApp("grouping-first")
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		q := db.New(tx)
		if err := api.LockGrouping(ctx, q, f.orgID, env.ProjectID, env.ID); err != nil {
			t.Fatal(err)
		}
		if err := q.SetAppSystem(ctx, db.SetAppSystemParams{ApplicationID: app, SystemID: group.ID}); err != nil {
			t.Fatal(err)
		}
		result := make(chan error, 1)
		go func() { result <- f.q.DeleteApplication(ctx, app) }()
		awaitGroupingWaiters(t, pool, "name: DeleteApplication", 1)
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		if members, err := f.q.ListSystemMembersByEnvironment(ctx, env.ID); err != nil || len(members) != 0 {
			t.Fatalf("orphaned membership: %+v (%v)", members, err)
		}
	})
	for _, target := range []string{"environment", "project"} {
		t.Run(target+" cascade after grouping", func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			q := db.New(tx)
			if err := api.LockGrouping(ctx, q, f.orgID, env.ProjectID, env.ID); err != nil {
				t.Fatal(err)
			}
			created, err := q.CreateSystem(ctx, db.CreateSystemParams{EnvironmentID: env.ID, Name: "cascade target"})
			if err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			query := "name: DeleteEnvironment"
			if target == "environment" {
				go func() { result <- f.q.DeleteEnvironment(ctx, env.ID) }()
			} else {
				query = "name: DeleteProject"
				go func() { result <- f.q.DeleteProject(ctx, env.ProjectID) }()
			}
			awaitGroupingWaiters(t, pool, query, 1)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			if _, err := f.q.GetSystem(ctx, created.ID); !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("system survived cascade: %v", err)
			}
		})
		if target == "environment" {
			env, err = f.q.CreateEnvironment(ctx, db.CreateEnvironmentParams{ProjectID: env.ProjectID, Name: "replacement", Slug: "replacement"})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}
