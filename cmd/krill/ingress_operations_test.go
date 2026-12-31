package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/hostshare"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/testutil"
	"github.com/proshik/krill/internal/traefik"
)

func TestIngressReleasedHistorySurvivesConfigurationChange(t *testing.T) {
	secret.Init("fixture")
	defer secret.Init("")
	t.Setenv("DOCKER_HOST", "")
	cfg := config.Config{DatabaseURL: "postgres://old:one@localhost/fixture", ListenAddr: ":18080"}
	old := installedOperations(cfg)
	old.dir = t.TempDir()
	binding := managementBinding(cfg)
	book := operationBook{Version: 1, Entries: []*ingressOperation{{ID: "op", Epoch: "epoch", Released: true}}}
	if err := old.save(book); err != nil {
		t.Fatal(err)
	}
	cfg.ListenAddr, cfg.AdvertiseAddr = ":18081", "192.0.2.1"
	if managementBinding(cfg) == binding {
		t.Fatal("management address change did not invalidate the live binding")
	}
	changedPort := installedOperations(cfg)
	changedPort.dir = old.dir
	live := traefik.InstalledIngressView{Epoch: "epoch", Phase: traefik.InstalledIngressConfirmed, Plan: traefik.InstalledIngressPlan{OperationID: "op", ManagementBinding: binding}}
	if _, err := changedPort.loadForTrial(t.Context(), cfg, live); !errors.Is(err, errOperationStorage) {
		t.Fatalf("adopted live operation on new port: %v", err)
	}
	binding = managementBinding(cfg)
	cfg.DatabaseURL = "postgres://new:two@localhost/fixture"
	cfg.DockerHost = "unix:///var/run/docker.sock"
	changed := installedOperations(cfg)
	changed.dir = old.dir
	if managementBinding(cfg) == binding {
		t.Fatal("live epoch binding weakened")
	}
	if got, err := changed.load(); err != nil || got.head() != "op" || !got.current().Released {
		t.Fatalf("lost history: %v", err)
	}
	cfg.DatabaseURL = "postgres://localhost/other"
	other := installedOperations(cfg)
	other.dir = old.dir
	if _, err := other.load(); err == nil {
		t.Fatal("read another installation's history")
	}
}

func TestIngressHistoryMigrationRequiresReleasedOwner(t *testing.T) {
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	secret.Init("fixture")
	defer secret.Init("")
	if err := db.New(pool).InitPanelGateway(ctx, secret.Enc("fixture-provider")); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{DatabaseURL: pool.Config().ConnString(), DockerHost: "unix:///var/run/docker.sock", SecretKey: "fixture", ListenAddr: ":18080", AdvertiseAddr: "192.0.2.1"}
	store := installedOperations(cfg)
	store.dir = t.TempDir()
	legacy := operationStore{dir: store.dir, identity: "krill ingress operations v1:previous"}
	book := operationBook{Version: 1, Entries: []*ingressOperation{{ID: "op", Epoch: "e", Start: actionRecord{Dispatch: "start"}}}}
	if err := legacy.save(book); err != nil {
		t.Fatal(err)
	}
	v := traefik.InstalledIngressView{Epoch: "e", Phase: traefik.InstalledIngressConfirmed, Plan: traefik.InstalledIngressPlan{OperationID: "op", StartDispatch: "start", ManagementBinding: "previous", LegacyURL: "http://192.0.2.1:18080" + panel.ProviderPath, Token: panel.DeriveTokens("fixture-provider").Provider}}
	if _, err := store.loadForTrial(ctx, cfg, v); err == nil {
		t.Fatal("adopted a live epoch across configuration drift")
	}
	v.Released = true
	v.Phase = traefik.InstalledIngressReturned
	good := v.Plan.Token
	v.Plan.Token = "other"
	if err := store.rememberRelease(ctx, cfg, v); err == nil {
		t.Fatal("adopted another provider's history")
	}
	v.Plan.Token = good
	if err := store.rememberRelease(ctx, cfg, v); err != nil {
		t.Fatal(err)
	}
	store.legacy = ""
	if b, err := store.load(); err != nil || b.head() != "op" || !b.current().Released {
		t.Fatalf("migration: %v", err)
	}
}

func TestIngressPortChangeMigratesReleasedV2History(t *testing.T) {
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	secret.Init("fixture")
	defer secret.Init("")
	if err := db.New(pool).InitPanelGateway(ctx, secret.Enc("fixture-provider")); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{DatabaseURL: pool.Config().ConnString(), DockerHost: "unix:///var/run/docker.sock", SecretKey: "fixture", ListenAddr: "0.0.0.0:18080", AdvertiseAddr: "192.0.2.1"}
	conn := pool.Config().ConnConfig
	old := operationStore{dir: t.TempDir(), identity: "krill ingress operations v2:" + secret.Fingerprint("installed ingress history", []byte(strings.Join([]string{
		cfg.ListenAddr, cfg.AdvertiseAddr, conn.Host, strconv.Itoa(int(conn.Port)), conn.Database,
	}, "\x00")))}
	v := traefik.InstalledIngressView{Epoch: "epoch", Phase: traefik.InstalledIngressConfirmed, Plan: traefik.InstalledIngressPlan{
		OperationID: "current", StartDispatch: "worker", ManagementBinding: managementBinding(cfg),
		LegacyURL: "http://192.0.2.1:18080" + panel.ProviderPath, Token: panel.DeriveTokens("fixture-provider").Provider,
	}}
	if err := old.save(operationBook{Version: 1, Entries: []*ingressOperation{{ID: "previous", Released: true}, {ID: "current", Epoch: "epoch", Start: actionRecord{Dispatch: "worker"}}}}); err != nil {
		t.Fatal(err)
	}
	cfg.ListenAddr = "0.0.0.0:18081"
	next := installedOperations(cfg)
	next.dir = old.dir
	if _, err := next.loadForTrial(ctx, cfg, v); err == nil {
		t.Fatal("accepted unreleased owner")
	}
	v.Released = true
	v.Phase = traefik.InstalledIngressReturned
	if err := next.rememberRelease(ctx, cfg, v); err != nil {
		t.Fatal(err)
	}
	cfg.ListenAddr = ":18082"
	fresh := installedOperations(cfg)
	fresh.dir = old.dir
	if b, err := fresh.load(); err != nil || len(b.Entries) != 2 || b.Entries[0].ID != "previous" || !b.current().Released {
		t.Fatalf("history not migrated: %v", err)
	}
}

func TestIngressUpdaterDropIn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "10-krill-update.conf")
	const exact = "[Unit]\nStartLimitIntervalSec=0\n"
	for _, data := range []string{exact + "[Service]\nExecStartPre=/usr/bin/true\n", "[Unit]\nStartLimitIntervalSec=1\n", exact} {
		if err := os.WriteFile(path, []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
		if validIngressDropIn(ingressUnit, path, dir) != (data == exact) {
			t.Fatal("unexpected drop-in acceptance")
		}
	}
	if validIngressDropIn(ingressRecoveryUnit, path, dir) || validIngressDropIn(ingressUnit, path+" "+path, dir) {
		t.Fatal("allowed other overrides")
	}
	if err := os.Chmod(path, 0666); err != nil {
		t.Fatal(err)
	}
	if validIngressDropIn(ingressUnit, path, dir) {
		t.Fatal("accepted writable file")
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".orig"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".orig", path); err != nil {
		t.Fatal(err)
	}
	if validIngressDropIn(ingressUnit, path, dir) {
		t.Fatal("accepted symlink")
	}
}

func TestIngressResumeCoversStop(t *testing.T) {
	for _, tc := range []struct {
		setting string
		ok      bool
	}{{"1min 30s", true}, {"90s", true}, {"2min", true}, {"infinity", false}, {"", false}, {"5min", false}} {
		if stopFitsResume(tc.setting) != tc.ok {
			t.Errorf("unexpected resume support for %q", tc.setting)
		}
	}
}

func TestIngressResumeRequiresCurrentClaim(t *testing.T) {
	op := &ingressOperation{ID: "op", Epoch: "epoch", Start: actionRecord{Dispatch: "start", State: "running"}}
	v := traefik.InstalledIngressView{Epoch: "epoch", Plan: traefik.InstalledIngressPlan{OperationID: "op", StartDispatch: "start"}, Phase: "armed"}
	if !op.canResumeService("start", v) {
		t.Fatal("lost start cannot restore management")
	}
	op.Returns = []actionRecord{{State: "submitted", Dispatch: "return"}}
	v.Draining = true
	if op.canResumeService("start", v) || op.canResumeService("return", v) {
		t.Fatal("superseded or unclaimed actor can start Krill")
	}
	op.Returns[0].State = "running"
	if !op.canResumeService("return", v) {
		t.Fatal("lost return cannot restore management")
	}
	v.Phase = traefik.InstalledIngressReturned
	v.Released = true
	if !op.canResumeService("return", v) {
		t.Fatal("cannot resume stock after release")
	}
	v.Epoch = "different"
	if op.canResumeService("return", v) {
		t.Fatal("stale actor can restart service")
	}
}

func TestIngressWorkerRechecksAuthority(t *testing.T) {
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	const email = "operator@example.test"
	if err := auth.NewService(q).SeedAdmin(ctx, email, "fixture-password"); err != nil {
		t.Fatal(err)
	}
	u, err := q.GetUserByEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	o, err := org.NewService(q).CreateOrg(ctx, u.ID, "Ingress")
	if err != nil {
		t.Fatal(err)
	}
	mintActor := func() actionRecord {
		t.Helper()
		_, prefix, hash, err := api.GenerateToken()
		if err != nil {
			t.Fatal(err)
		}
		token, err := q.CreateAPIToken(ctx, db.CreateAPITokenParams{UserID: u.ID, OrgID: o.ID, Level: "operator", Name: "fixture", TokenHash: hash, Prefix: prefix})
		if err != nil {
			t.Fatal(err)
		}
		return actionRecord{TokenID: token.ID, UserID: u.ID, OrgID: o.ID}
	}
	actor := mintActor()
	if !actor.authorized(ctx, pool) {
		t.Fatal("operator denied")
	}
	controller := &ingressController{pool: pool}
	guard := controller.commitAs(actor)
	if err := guard(ctx, func() error {
		for _, table := range []string{"users", "members", "api_tokens"} {
			var id int64
			var pgErr *pgconn.PgError
			err := pool.QueryRow(ctx, "SELECT 1 FROM "+table+" FOR UPDATE NOWAIT").Scan(&id)
			if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
				t.Errorf("expected lock_not_available for %s at persistence, got %v", table, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	deny := func() {
		t.Helper()
		if err := guard(ctx, func() error { t.Fatal("unauthorized admission mutation"); return nil }); !errors.Is(err, errIngressOperator) {
			t.Fatalf("expected rights denial: %v", err)
		}
	}
	allow := func() {
		t.Helper()
		if err := guard(ctx, func() error { return nil }); err != nil {
			t.Fatalf("expected operator authority: %v", err)
		}
	}
	for _, pair := range [][2]string{
		{"UPDATE api_tokens SET expires_at=clock_timestamp()", "UPDATE api_tokens SET expires_at=NULL"},
		{"UPDATE users SET is_admin=false", "UPDATE users SET is_admin=true"},
	} {
		allow()
		if _, err := pool.Exec(ctx, pair[0]); err != nil {
			t.Fatal(err)
		}
		deny()
		if _, err := pool.Exec(ctx, pair[1]); err != nil {
			t.Fatal(err)
		}
	}
	allow()
	if _, err := pool.Exec(ctx, "UPDATE members SET role='member' WHERE organization_id=$1 AND user_id=$2", o.ID, u.ID); err != nil {
		t.Fatal(err)
	}
	deny()
	if _, err := pool.Exec(ctx, "UPDATE members SET role='owner' WHERE organization_id=$1 AND user_id=$2", o.ID, u.ID); err != nil {
		t.Fatal(err)
	}
	deny()
	if actor.authorized(ctx, pool) {
		t.Fatal("restoring owner role revived the revoked token")
	}
	actor = mintActor()
	guard = controller.commitAs(actor)
	allow()
	if err := q.InitLinkSettings(ctx); err != nil {
		t.Fatal(err)
	}
	host := "link.example.test"
	if err := q.SetLinkRelay(ctx, db.SetLinkRelayParams{LinkHost: &host}); err != nil {
		t.Fatal(err)
	}
	peer, err := q.CreateLinkPeer(ctx, db.CreateLinkPeerParams{Name: "fixture", CertSha256: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	change := func(name string, reserve bool) error {
		_, err := hostshare.NewStore(pool).ChangeIngressHost(ctx, name, peer.Name, peer.ID, reserve, actor.authorized)
		return err
	}
	if err := change("app.example.test", true); err != nil {
		t.Fatal(err)
	}
	for _, admin := range []bool{false, true} {
		if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: u.ID, IsAdmin: admin}); err != nil {
			t.Fatal(err)
		}
		if !admin && !errors.Is(change("app.example.test", false), hostshare.ErrIngressOperator) {
			t.Fatal("demoted operator released host")
		}
		if actor.authorized(ctx, pool) != admin {
			t.Fatal("stale operator authority")
		}
	}
	if err := q.DeleteAPIToken(ctx, db.DeleteAPITokenParams{ID: actor.TokenID, UserID: u.ID}); err != nil {
		t.Fatal(err)
	}
	deny()
	if actor.authorized(ctx, pool) || !errors.Is(change("new.example.test", true), hostshare.ErrIngressOperator) {
		t.Fatal("deleted token authorized")
	}
	if rows, err := q.ListRelayIngressReservations(ctx); err != nil || len(rows) != 1 || rows[0].Host != "app.example.test" {
		t.Fatalf("unauthorized change: %v %v", rows, err)
	}
}

func TestIngressLocalReleaseBeforeTrialReplacement(t *testing.T) {
	secret.Init("fixture")
	defer secret.Init("")
	store := operationStore{dir: t.TempDir(), identity: "test"}
	old := &ingressOperation{ID: "op", Epoch: "epoch", Start: actionRecord{Dispatch: "start", State: "succeeded"}}
	if err := store.save(operationBook{Version: 1, Entries: []*ingressOperation{old}}); err != nil {
		t.Fatal(err)
	}
	v := traefik.InstalledIngressView{Epoch: "epoch", Plan: traefik.InstalledIngressPlan{OperationID: "op", StartDispatch: "start"}}
	if err := store.rememberRelease(t.Context(), config.Config{}, v); err == nil {
		t.Fatal("unreleased epoch accepted")
	}
	v.Released = true
	v.Phase = traefik.InstalledIngressReturned
	if err := store.rememberRelease(t.Context(), config.Config{}, v); err != nil {
		t.Fatal(err)
	}
	b, err := store.load()
	if err != nil || !b.current().Released || b.current().reconcile(traefik.InstalledIngressView{Epoch: "local"}) != nil {
		t.Fatalf("lost release: %v", err)
	}
}

type uncertainGateway struct {
	docker.Engine
	beforeWrite func() error
}

func (e uncertainGateway) ServiceDeploy(context.Context, docker.ServiceSpec) error {
	return e.beforeWrite()
}
func (e uncertainGateway) ServiceLabels(context.Context, string) (map[string]string, bool, error) {
	return nil, true, nil
}

func TestIngressStockUpdateOutlivesProcessLock(t *testing.T) {
	dir := t.TempDir()
	lock := filepath.Join(dir, "writer.lock")
	state := filepath.Join(dir, "ingress")
	ctx := t.Context()
	writer, err := gatewayWriterLock(ctx, lock, state)
	if err != nil {
		t.Fatal(err)
	}
	gateway := stockGatewayEngine{Engine: uncertainGateway{beforeWrite: func() error {
		if err := checkStockWrite(state); err == nil {
			t.Fatal("untracked update reached Docker")
		}
		return context.Canceled
	}}, dir: state}
	if err := gateway.ServiceDeploy(ctx, docker.ServiceSpec{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	writer.Close()
	if f, err := gatewayStartLock(ctx, lock, state); err == nil {
		f.Close()
		t.Fatal("prepared with unacknowledged Docker update")
	}
	if _, found, _ := gateway.ServiceLabels(ctx, traefik.ServiceName); found {
		t.Fatal("hash shortcut allowed despite delayed update")
	}
	gateway.Engine = uncertainGateway{beforeWrite: func() error { return nil }}
	if err := gateway.ServiceDeploy(ctx, docker.ServiceSpec{}); err != nil {
		t.Fatal(err)
	}
	f, err := gatewayStartLock(ctx, lock, state)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
}

func TestIngressBarrierDrainsStockAndRefusesQueuedReconcile(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(dir, "gateway.lock")
	stock, err := gatewayWriterLock(t.Context(), lock, dir)
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()
	if _, err := gatewayWriterLock(short, lock, dir); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, errGatewayWriterBusy) {
		t.Fatalf("passed active stock writer: %v", err)
	}
	stock.Close()
	actor, err := gatewayWriterLock(t.Context(), lock, dir)
	if err != nil {
		t.Fatal(err)
	}
	waiter := make(chan error, 1)
	go func() {
		f, err := gatewayWriterLock(t.Context(), lock, dir)
		if f != nil {
			f.Close()
		}
		waiter <- err
	}()
	if err := os.WriteFile(filepath.Join(dir, "trial"), []byte("unknown hold"), 0600); err != nil {
		t.Fatal(err)
	}
	actor.Close()
	if err := <-waiter; err == nil || errors.Is(err, errGatewayWriterBusy) {
		t.Fatal("delayed reconcile ignored or retried the new hold")
	}
}

func TestIngressReceiptReplayAndReturnVeto(t *testing.T) {
	secret.Init("fixture")
	defer secret.Init("")
	store := operationStore{dir: t.TempDir(), identity: "fixture"}
	id := newIngressID()
	book := operationBook{Version: 1, Entries: []*ingressOperation{{ID: id, Epoch: "epoch", Start: actionRecord{State: "submitted", Dispatch: "launch", Invocation: "unit", Expires: time.Now().Add(time.Minute)}}}}
	if err := store.save(book); err != nil {
		t.Fatal(err)
	}
	got, err := store.load()
	if err != nil {
		t.Fatal(err)
	}
	op := got.current()
	if op.ID != id || !op.Start.claimable("launch", "unit") || op.Start.claimable("other", "unit") || op.Start.claimable("launch", "other") {
		t.Fatal("lost dispatch identity")
	}
	op.Start.State = "running"
	if op.Start.claimable("launch", "unit") {
		t.Fatal("can claim twice")
	}
	if store.returnHeld(id, "epoch") {
		t.Fatal("unexpected hold")
	}
	op.Returns = []actionRecord{{State: "submitted", Dispatch: "return"}}
	if err := store.save(got); err != nil {
		t.Fatal(err)
	}
	if !store.returnHeld(id, "epoch") {
		t.Fatal("restart lost return intent")
	}
	if err := os.WriteFile(filepath.Join(store.dir, "operations"), []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if !store.returnHeld(id, "epoch") {
		t.Fatal("corruption reopened admission")
	}
}
