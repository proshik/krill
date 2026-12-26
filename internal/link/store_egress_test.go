package link

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/oplock"
	"github.com/proshik/krill/internal/testutil"
)

// The relay's list stops at MaxDestinations, so the whole list always fits
// one control line; re-adding one already there is not refused.
func TestDestinationListBound(t *testing.T) {
	st := NewStore(testutil.NewTestDB(t))
	ctx := context.Background()
	if err := st.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, "UPDATE link_settings SET role='relay'"); err != nil {
		t.Fatal(err)
	}
	var longest []Destination
	for i := 0; i < MaxDestinations; i++ {
		// The longest names DNS allows, as the worst case for the line.
		host := fmt.Sprintf("%02d%s.example.com", i, string(make([]byte, 0)))
		for len(host) < 250 {
			host = "a" + host
		}
		host = host[:63] + "." + host[64:127] + "." + host[128:191] + "." + host[192:]
		d, err := ParseDestination(host, "65535")
		if err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		longest = append(longest, d)
		if _, err := st.addDestination(ctx, d); err != nil {
			t.Fatalf("add %d: %v", i, err)
		}
	}
	if _, err := st.addDestination(ctx, Destination{"one-more.example.com", 443}); !errors.Is(err, ErrTooManyDestinations) {
		t.Fatalf("past the bound: %v", err)
	}
	if added, err := st.addDestination(ctx, longest[0]); err != nil || added {
		t.Fatalf("re-adding one already there: %v %v", added, err)
	}
	ds, err := st.Destinations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []message{{Type: "lists", Destinations: ds}, {Type: "hello", Proto: ProtoVersion, KrillVersion: "v99.99.99-rc.1+build.1234567890", Egress: true, Destinations: ds}} {
		if n, _ := jsonLen(m); n >= maxMessage {
			t.Fatalf("%s with a full list is %d bytes, over the %d-byte control line", m.Type, n, maxMessage)
		}
	}
}

// Two replacements of one app's selection, starting empty, never merge into a
// set neither of them saved.
func TestSetAppDestinationsSerialized(t *testing.T) {
	pool := testutil.NewTestDB(t)
	st := NewStore(pool)
	ctx := context.Background()
	appID := testEgressApp(t, pool, "save-race")
	orgID := seedAppLinkGrant(t, st, appID)
	a, b := []Destination{tg}, []Destination{oai}
	for round := 0; round < 20; round++ {
		if _, err := st.setAppDestinations(ctx, orgID, appID, nil, nil); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for _, set := range [][]Destination{a, b} {
			wg.Add(1)
			go func(set []Destination) {
				defer wg.Done()
				if _, err := st.setAppDestinations(ctx, orgID, appID, set, nil); err != nil {
					t.Error(err)
				}
			}(set)
		}
		wg.Wait()
		got, err := st.AppDestinations(ctx, appID)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, a) && !reflect.DeepEqual(got, b) {
			t.Fatalf("round %d: saved %v, want one of the two sets", round, got)
		}
	}
}

// Re-selecting a name, including Prepare of a running deployment, advances
// its floor. A deployment that predates that re-selection must never retire
// the name later.
func TestRecordServedAdvancesFloor(t *testing.T) {
	pool := testutil.NewTestDB(t)
	st := NewStore(pool)
	ctx := context.Background()
	appID := testEgressApp(t, pool, "floor")
	deployment := func(status string) int64 {
		t.Helper()
		var id int64
		if err := pool.QueryRow(ctx, `INSERT INTO deployments (application_id, status, trigger, image_tag)
			VALUES ($1, $2, 'manual', 'alpine:3') RETURNING id`, appID, status).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := deployment("done")
	if err := st.recordServed(ctx, appID, []Destination{tg}, true); err != nil {
		t.Fatal(err)
	}
	var floor int64
	if err := pool.QueryRow(ctx, `SELECT deploy_floor FROM link_egress_served
		WHERE application_id = $1 AND host = $2 AND port = $3`, appID, tg.Host, tg.Port).Scan(&floor); err != nil {
		t.Fatal(err)
	}
	if floor != first {
		t.Fatalf("initial floor = %d, want %d", floor, first)
	}

	preparing := deployment("running")
	if err := st.recordServed(ctx, appID, []Destination{tg}, true); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT deploy_floor FROM link_egress_served
		WHERE application_id = $1 AND host = $2 AND port = $3`, appID, tg.Host, tg.Port).Scan(&floor); err != nil {
		t.Fatal(err)
	}
	if floor != preparing {
		t.Fatalf("floor after Prepare = %d, want running deployment %d", floor, preparing)
	}
}

// A deleted application can leave a Swarm service and task behind. Its
// current aliases remain safety state, but reconciliation must not attempt a
// served-row write through the now-gone application FK.
func TestReconcileDeletedApplicationKeepsAliasesWithoutServedWrite(t *testing.T) {
	pool := testutil.NewTestDB(t)
	st := NewStore(pool)
	ctx := context.Background()
	appID := testEgressApp(t, pool, "orphan")
	if _, err := pool.Exec(ctx, `DELETE FROM applications WHERE id = $1`, appID); err != nil {
		t.Fatal(err)
	}
	appService := defaultNames.appService(appID)
	net := docker.PrefixNetwork{
		Name:        defaultNames.network(appID),
		Services:    []string{appService, defaultNames.sidecar},
		ServiceID:   map[string]string{appService: "orphan-service", defaultNames.sidecar: "sidecar"},
		Aliases:     map[string][]string{defaultNames.sidecar: {tg.Host}},
		Labels:      map[string]map[string]string{appService: {egressLabel: tg.String()}},
		ForceUpdate: map[string]uint64{appService: 1},
		Tasks:       []docker.NetworkTask{{Service: appService, ServiceID: "orphan-service", State: "running", IP: "10.0.9.5"}},
	}
	want := errors.New("no upstream in this test")
	eng := &orphanReconcileEngine{nets: []docker.PrefixNetwork{net}}
	svc := NewService(pool, nil, Config{})
	t.Cleanup(svc.Close)
	e := &Egress{svc: svc, store: st, eng: eng, nets: eng, ctx: ctx, names: defaultNames,
		kick: make(chan struct{}, 1), preparing: map[int64]prepared{}, traffic: newTraffic(), streams: map[int64]int{}, upErr: want}
	if err := e.reconcile(ctx, nil); !errors.Is(err, want) {
		t.Fatalf("reconcile error = %v, want the post-plan upstream error (not an FK failure)", err)
	}
}

type orphanReconcileEngine struct {
	docker.Engine
	docker.SwarmObjects
	nets []docker.PrefixNetwork
}

func (e *orphanReconcileEngine) PrefixNetworks(context.Context, string) ([]docker.PrefixNetwork, error) {
	return e.nets, nil
}

func testEgressApp(t *testing.T, pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, suffix string) int64 {
	t.Helper()
	var appID int64
	err := pool.QueryRow(context.Background(), `WITH u AS (
		INSERT INTO users (email, password_hash) VALUES ($1, 'x') RETURNING id
	), o AS (
		INSERT INTO organizations (name, slug, owner_id) SELECT $2, $2, id FROM u RETURNING id
	), p AS (
		INSERT INTO projects (organization_id, name, slug) SELECT id, 'p', 'p' FROM o RETURNING id
	), e AS (
		INSERT INTO environments (project_id, name, slug) SELECT id, 'e', 'e' FROM p RETURNING id
	)
	INSERT INTO applications (environment_id, name, image, tag, domain, port, source_type, git_url, git_branch, dockerfile_path)
	SELECT id, 'app', 'alpine', '3', $3, 80, 'image', '', '', 'Dockerfile' FROM e RETURNING id`,
		"krl048-"+suffix+"@example.com", "krl048-"+suffix, "krl048-"+suffix+".example.com").Scan(&appID)
	if err != nil {
		t.Fatal(err)
	}
	return appID
}

func seedAppLinkGrant(t *testing.T, st *Store, appID int64) int64 {
	t.Helper()
	ctx := t.Context()
	if err := st.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.q.SetLinkRoleClient(ctx); err != nil {
		t.Fatal(err)
	}
	app, err := st.q.GetLinkEgressAppPath(ctx, appID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.setGrant(ctx, app.OrgID, true); err != nil {
		t.Fatal(err)
	}
	return app.OrgID
}

func TestReselectionAdvancesFloorWithoutReconcile(t *testing.T) {
	pool := testutil.NewTestDB(t)
	st := NewStore(pool)
	ctx := t.Context()
	app := testEgressApp(t, pool, "reselect")
	orgID := seedAppLinkGrant(t, st, app)
	if err := st.recordServed(ctx, app, []Destination{tg}, false); err != nil {
		t.Fatal(err)
	}
	var dep int64
	if err := pool.QueryRow(ctx, `INSERT INTO deployments (application_id, status, trigger, image_tag)
		VALUES ($1, 'running', 'manual', 'alpine:3') RETURNING id`, app).Scan(&dep); err != nil {
		t.Fatal(err)
	}
	for _, ds := range [][]Destination{{tg}, nil} {
		if _, err := st.setAppDestinations(ctx, orgID, app, ds, nil); err != nil {
			t.Fatal(err)
		}
	}
	// The same late change must invalidate the sidecar plan before it
	// updates DNS, not just reject an attempt to delete the served row.
	old := servedRec{dest: tg, floor: 0}
	plan := sidecarPlan{Keep: map[string][]Destination{EgressNetwork(app): {oai}}, Retire: map[int64][]servedRec{app: {old}}}
	e := &Egress{store: st, names: defaultNames}
	unlock, err := e.lockRetirements(ctx, &plan)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if len(plan.Retire[app]) != 0 || !slices.Contains(plan.Keep[EgressNetwork(app)], tg) {
		t.Fatalf("stale floor would still remove the alias: %+v", plan)
	}

	if err := st.retireServed(ctx, app, []servedRec{{dest: tg, floor: 0}}); err != nil {
		t.Fatal(err)
	}
	got, err := st.served(ctx)
	if err != nil || len(got[app]) != 1 || got[app][0].floor != dep {
		t.Fatalf("served = %v, %v; want re-selection floor %d", got, err, dep)
	}
}

// A stale retirement plan may have read its floors just before a save
// acquires AppRouting. It must not commit an alias removal across that save.
func TestReconcileRetirementDefersWhileAppRoutingIsHeld(t *testing.T) {
	pool := testutil.NewTestDB(t)
	st := NewStore(pool)
	ctx := t.Context()
	app := testEgressApp(t, pool, "retirement-lock")
	if err := st.recordServed(ctx, app, []Destination{tg}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO deployments (application_id, status, trigger, image_tag, applied_config)
		VALUES ($1, 'done', 'manual', 'alpine:3', '{"sections":{"link":"digest"},"egress":["api.openai.com:443"]}')`, app); err != nil {
		t.Fatal(err)
	}
	svc, net := defaultNames.appService(app), defaultNames.network(app)
	n := docker.PrefixNetwork{Name: net, Services: []string{svc, defaultNames.sidecar},
		ServiceID: map[string]string{svc: "service"}, ForceUpdate: map[string]uint64{svc: 1},
		Aliases: map[string][]string{defaultNames.sidecar: {tg.Host, oai.Host}}}
	eng := &retirementEngine{orphanReconcileEngine: orphanReconcileEngine{nets: []docker.PrefixNetwork{n}}}
	s := NewService(pool, nil, Config{})
	t.Cleanup(s.Close)
	e := &Egress{svc: s, store: st, eng: eng, names: defaultNames}
	key := oplock.AppRouting(app)
	if err := oplock.Acquire(ctx, key); err != nil {
		t.Fatal(err)
	}
	err := e.reconcile(ctx, nil)
	oplock.Release(key)
	if !errors.Is(err, errStopRetirementTest) {
		t.Fatalf("reconcile did not reach sidecar deploy: %v", err)
	}
	if !slices.Contains(eng.aliases[net], tg.Host) {
		t.Fatalf("sidecar would drop a served alias during the app's routing operation: %v", eng.aliases[net])
	}
	if err := e.reconcile(ctx, nil); !errors.Is(err, errStopRetirementTest) {
		t.Fatalf("reconcile after the routing operation did not reach sidecar deploy: %v", err)
	}
	if slices.Contains(eng.aliases[net], tg.Host) {
		t.Fatalf("a proven retirement kept the alias after routing released the lock: %v", eng.aliases[net])
	}
}

var errStopRetirementTest = errors.New("stop at sidecar apply")

type retirementEngine struct {
	orphanReconcileEngine
	aliases map[string][]string
}

func (*retirementEngine) SecretEnsure(context.Context, string, []byte, map[string]string) error {
	return nil
}

func (*retirementEngine) ServiceProgress(context.Context, string, []string) (docker.ServiceProgress, error) {
	return docker.ServiceProgress{}, nil
}

func (e *retirementEngine) ServiceDeploy(_ context.Context, spec docker.ServiceSpec) error {
	e.aliases = spec.NetworkAliases
	return errStopRetirementTest
}

// Constraint triggers run at COMMIT, after the replacement has written rows.
// A failed commit must not change the list or wake the relay/sidecar, while
// real changes notify exactly once and a canonical repeat does not notify.
func TestInstanceLinkListNotificationRequiresCommit(t *testing.T) {
	pool := testutil.NewTestDB(t)
	ctx := t.Context()
	svc := NewService(pool, nil, Config{}) // no worker consuming the notifications
	t.Cleanup(svc.Close)
	if err := svc.store.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
CREATE FUNCTION reject_link_save() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'fixture rejects commit'; END; $$;
CREATE CONSTRAINT TRIGGER reject_dest_save AFTER INSERT ON link_destinations
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.host = 'fail.example.test')
EXECUTE FUNCTION reject_link_save();
CREATE CONSTRAINT TRIGGER reject_grant_save AFTER INSERT ON link_org_grants
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.org_id = 2)
EXECUTE FUNCTION reject_link_save();
INSERT INTO users(id,email,password_hash) VALUES (1,'owner@example.test','unused');
INSERT INTO organizations(id,name,slug,owner_id) VALUES (1,'First','first',1),(2,'Second','second',1);`); err != nil {
		t.Fatal(err)
	}
	checkWake := func(ch <-chan struct{}, want bool) {
		t.Helper()
		select {
		case <-ch:
			if !want {
				t.Error("unexpected notification")
			}
		default:
			if want {
				t.Error("committed change did not notify")
			}
		}
	}
	if _, err := pool.Exec(ctx, "UPDATE link_settings SET role='relay'"); err != nil {
		t.Fatal(err)
	}
	svc.role.Store(RoleRelay)
	a := Destination{"ok.example.test", 443}
	if err := svc.SetDestinations(ctx, []Destination{a}); err != nil {
		t.Fatal(err)
	}
	checkWake(svc.relay.listWake, true)
	if err := svc.SetDestinations(ctx, []Destination{{"OK.example.test", 443}, a}); err != nil {
		t.Fatal(err)
	}
	checkWake(svc.relay.listWake, false)
	if err := svc.SetDestinations(ctx, []Destination{{"fail.example.test", 443}}); err == nil {
		t.Fatal("fixture did not reject commit")
	}
	checkWake(svc.relay.listWake, false)
	if got, err := svc.Destinations(ctx); err != nil || !slices.Equal(got, []Destination{a}) {
		t.Fatalf("failed commit changed destinations: %v (%v)", got, err)
	}

	if err := svc.store.q.SetLinkRoleClient(ctx); err != nil {
		t.Fatal(err)
	}
	svc.role.Store(RoleClient)
	svc.egress = &Egress{svc: svc, store: svc.store, kick: make(chan struct{}, 1)}
	allow := func(context.Context) error { return nil }
	if err := svc.SetOrgGrants(ctx, []int64{1}, allow); err != nil {
		t.Fatal(err)
	}
	checkWake(svc.egress.kick, true)
	busy := errors.New("installed ingress busy")
	svc.SetIngressGrantGuard(func() error { return busy })
	if err := svc.SetGrant(ctx, 1, false); !errors.Is(err, busy) {
		t.Fatalf("UI revoke during start: %v", err)
	}
	if err := svc.SetOrgGrants(ctx, nil, nil); !errors.Is(err, busy) {
		t.Fatalf("API revoke during start: %v", err)
	}
	checkWake(svc.egress.kick, false)
	svc.SetIngressGrantGuard(nil)
	if err := svc.SetOrgGrants(ctx, []int64{1, 1}, func(context.Context) error { t.Error("no-op checked enablement"); return nil }); err != nil {
		t.Fatal(err)
	}
	checkWake(svc.egress.kick, false)
	if err := svc.SetOrgGrants(ctx, []int64{2}, allow); err == nil {
		t.Fatal("fixture did not reject grant commit")
	}
	checkWake(svc.egress.kick, false)
	if got, err := svc.Grants(ctx); err != nil || len(got) != 1 || !got[1] {
		t.Fatalf("failed commit changed grants: %v (%v)", got, err)
	}
}

func TestInstanceLinkUIAndAPIListEditsShareSettingsLock(t *testing.T) {
	pool := testutil.NewTestDB(t)
	svc := NewService(pool, nil, Config{})
	t.Cleanup(svc.Close)
	ctx := t.Context()
	if err := svc.store.Init(ctx); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if _, err := tx.Exec(ctx, `SELECT id FROM link_settings WHERE id FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	d := Destination{"api.example.test", 443}
	for _, tc := range []struct {
		name, role string
		change     func(context.Context) error
	}{
		{"UI add", RoleRelay, func(ctx context.Context) error { return svc.AddDestination(ctx, d) }},
		{"UI remove", RoleRelay, func(ctx context.Context) error { return svc.RemoveDestination(ctx, d) }},
		{"API destinations", RoleRelay, func(ctx context.Context) error { return svc.SetDestinations(ctx, []Destination{d}) }},
		{"UI revoke", RoleClient, func(ctx context.Context) error { return svc.SetGrant(ctx, 1, false) }},
		{"API grants", RoleClient, func(ctx context.Context) error { return svc.SetOrgGrants(ctx, []int64{}, nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc.role.Store(tc.role)
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			if err := tc.change(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("mutation did not wait for settings lock: %v", err)
			}
		})
	}
}

func TestLinkWritesRequirePersistedRole(t *testing.T) {
	pool := testutil.NewTestDB(t)
	ctx := t.Context()
	svc := NewService(pool, nil, Config{})
	t.Cleanup(svc.Close)
	if err := svc.store.Init(ctx); err != nil {
		t.Fatal(err)
	}
	// Persisted off, with either former role still running after a failed apply.
	svc.role.Store(RoleRelay)
	if err := svc.SetDestinations(ctx, []Destination{{"api.example.test", 443}}); !errors.Is(err, ErrWrongRole) {
		t.Error("destination write did not refuse the persisted role")
	}
	svc.role.Store(RoleClient)
	if err := svc.SetOrgGrants(ctx, nil, nil); !errors.Is(err, ErrWrongRole) {
		t.Error("grant replacement did not refuse the persisted role")
	}
	if err := svc.PairIfUnpaired(ctx, "not-a-credential"); !errors.Is(err, ErrWrongRole) {
		t.Error("pairing did not check the persisted role before parsing")
	}
	for _, replace := range []bool{false, true} {
		if err := svc.store.SavePaired(ctx, PairingCode{}, KeyPair{}, replace); !errors.Is(err, ErrWrongRole) {
			t.Error("saving a pair did not enforce the persisted role")
		}
	}
	row, err := svc.store.Row(ctx)
	if err != nil || row.Role != RoleOff || row.PairedAt.Valid {
		t.Fatal("refused writes changed settings")
	}
}

func TestAppSelectionSerializesWithGrantRevocation(t *testing.T) {
	pool := testutil.NewTestDB(t)
	ctx := t.Context()
	svc := NewService(pool, nil, Config{})
	t.Cleanup(svc.Close)
	app := testEgressApp(t, pool, "grant-order")
	org := seedAppLinkGrant(t, svc.store, app)
	svc.role.Store(RoleClient)
	selected := []Destination{{"offered.example.test", 443}}
	svc.client.setDests(selected)
	if err := svc.SetAppDestinations(ctx, org, app, selected); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if _, err := tx.Exec(ctx, `SELECT id FROM link_settings WHERE id FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM link_org_grants WHERE org_id=$1`, org); err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	if err := svc.SetAppDestinations(wait, org, app, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("save did not wait for the grant writer: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, ds := range [][]Destination{selected, nil} {
		if err := svc.SetAppDestinations(ctx, org, app, ds); !errors.Is(err, ErrNotGranted) {
			t.Error("save, including a no-op, did not honor revocation")
		}
	}
	if got, err := svc.AppDestinations(ctx, app); err != nil || !slices.Equal(got, selected) {
		t.Fatal("refused save changed the selection")
	}
}
