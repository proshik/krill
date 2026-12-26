package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/hostshare"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"
)

type domainSyncEngine struct {
	docker.Engine
	onUpdate func()
}

func (domainSyncEngine) ServiceLabels(context.Context, string) (map[string]string, bool, error) {
	return nil, true, nil
}

func (e domainSyncEngine) ServiceUpdateLabels(context.Context, string, map[string]string) error {
	e.onUpdate()
	return nil
}

func TestDomainSettingsGatewayLockThroughSync(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "gateway.lock")
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	accounts, orgs := auth.NewService(q), org.NewService(q)
	const email = "owner@example.test"
	if err := accounts.SeedAdmin(ctx, email, "fixture-password"); err != nil {
		t.Fatal(err)
	}
	u, err := q.GetUserByEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	o, err := orgs.CreateOrg(ctx, u.ID, "Domain test")
	if err != nil {
		t.Fatal(err)
	}
	p, err := orgs.CreateProject(ctx, o.ID, "project", "")
	if err != nil {
		t.Fatal(err)
	}
	env, err := orgs.CreateEnvironment(ctx, p.ID, "stage")
	if err != nil {
		t.Fatal(err)
	}
	hosts := hostshare.NewStore(pool)
	app, err := hosts.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: env.ID, Name: "web", Domain: "web.example.test", SourceType: "image", Image: "nginx", Tag: "alpine", Port: 80})
	if err != nil {
		t.Fatal(err)
	}
	updates := 0
	engine := domainSyncEngine{onUpdate: func() {
		updates++
		saved, err := hosts.DomainSettings(ctx, app.ID, app.Domain)
		if err != nil || !saved.Domain.Exposed {
			t.Fatalf("exposure not committed at sync: %v", err)
		}
		short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		lock, err := gatewayStartLock(short, path, dir)
		if lock != nil {
			lock.Close()
		}
		if !errors.Is(err, errGatewayWriterBusy) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ingress start must be blocked during label sync: %v", err)
		}
	}}
	srv := server.New(config.Config{Network: "test"}, accounts, orgs, q, nil, engine, nil, nil)
	srv.SetHostShare(hosts)
	svc := newStockAPI(q, engine, nil, true, path, dir)
	srv.SetAPI(api.NewAuthenticator(q, orgs), svc)
	id := api.Identity{UserID: u.ID, OrgID: o.ID, Level: api.LevelWrite, Role: auth.RoleOwner}
	ref := strconv.FormatInt(app.ID, 10)
	before, err := svc.DomainSettings(ctx, id, ref, app.Domain)
	if err != nil {
		t.Fatal(err)
	}
	in := api.DomainChange{Host: app.Domain, Setting: hostshare.Exposure, Value: true, ExpectedRevision: before.Revision}
	after, err := svc.SetDomain(ctx, id, ref, in)
	if err != nil || updates != 1 || after.LabelSync != "requested" {
		t.Fatalf("updates=%d sync=%s err=%v", updates, after.LabelSync, err)
	}
	lock, err := gatewayStartLock(ctx, path, dir)
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
	if err := os.WriteFile(filepath.Join(dir, "trial"), []byte("unknown hold"), 0600); err != nil {
		t.Fatal(err)
	}
	in.ExpectedRevision, in.Value = after.Revision, false
	var denied *api.Error
	if _, err := svc.SetDomain(ctx, id, ref, in); !errors.As(err, &denied) || denied.Code != api.CodeIngressLocked || updates != 1 {
		t.Fatalf("unrecognized journal did not block the write: %v", err)
	}
	if got, err := hosts.DomainSettings(ctx, app.ID, app.Domain); err != nil || got.Revision != after.Revision {
		t.Fatalf("blocked change reached the database: %v", err)
	}
}
