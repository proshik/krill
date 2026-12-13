package link

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/orgnet"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/testutil"
	"github.com/proshik/krill/internal/traefik"
)

func TestIngressRevisionSurvivesOwnerRestart(t *testing.T) {
	const host = "app.example.test"
	const image = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const key = "disposable ingress revision key"
	secret.Init(key)
	t.Cleanup(func() { secret.Init("") })
	newOwner := func(host, cluster, manager string) *IngressReplicaOwner {
		t.Helper()
		publisher, err := traefik.NewIngressSnapshotPublisher(host)
		if err != nil {
			t.Fatal(err)
		}
		prep, err := NewIngressReplicaPreparation(new(Store), host, cluster, manager)
		if err != nil {
			t.Fatal(err)
		}
		o, err := NewIngressReplicaOwner(prep, &docker.IngressWorker{}, &IngressHelperAuthority{}, publisher, image)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	first := newOwner(host, "fixture-cluster", "fixture-manager")
	applied := docker.IngressTask{OrgID: 2, AppID: 3, Port: 8191, Image: image, Revision: first.prep.revision(2, 3, 4, 8191, image)}
	secret.Init("")
	if _, err := NewIngressReplicaPreparation(new(Store), host, "fixture-cluster", "fixture-manager"); err == nil {
		t.Fatal("unkeyed preparation was accepted")
	}
	secret.Init(key)
	restarted := newOwner(host, "fixture-cluster", "fixture-manager")
	if !restarted.prep.OwnsRevision(applied) {
		t.Fatal("restarted owner rejected the previously signed task revision")
	}
	if newOwner("other.example.test", "fixture-cluster", "fixture-manager").prep.OwnsRevision(applied) ||
		newOwner(host, "other-cluster", "fixture-manager").prep.OwnsRevision(applied) ||
		newOwner(host, "fixture-cluster", "other-manager").prep.OwnsRevision(applied) {
		t.Fatal("different host, cluster or manager accepted the signed task revision")
	}
	changed := applied
	changed.Port++
	if restarted.prep.OwnsRevision(changed) {
		t.Fatal("changed applied port accepted the signed task revision")
	}
	secret.Init("replacement fixture key")
	if newOwner(host, "fixture-cluster", "fixture-manager").prep.OwnsRevision(applied) {
		t.Fatal("rotated key accepted the previous signed task revision")
	}
}

func TestIngressPreparationDoesNotGrantAdmission(t *testing.T) {
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	store := NewStore(pool)
	app := testEgressApp(t, pool, "ingress-prepare")
	sibling := testEgressApp(t, pool, "ingress-sibling")
	org := seedAppLinkGrant(t, store, app)
	network := orgnet.Name(org)
	const host = "app.example.test"
	secret.Init("disposable preparation secret")
	t.Cleanup(func() { secret.Init("") })
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE organizations SET network_name=$1, network_migrated_at=now() WHERE id=$2`, network, org)
	exec(`INSERT INTO domains (application_id, host, exposed, tls) VALUES ($1, $2, TRUE, TRUE)`, app, host)
	p, err := NewIngressReplicaPreparation(store, host, "fixture-cluster", "fixture-manager")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Prepare(ctx); err == nil {
		t.Fatal("unpaired client passed preparation")
	}
	exec(`UPDATE link_settings SET paired_at=now()`)
	apply, err := p.Prepare(ctx)
	if err != nil {
		t.Fatal(err)
	}
	spec := docker.ServiceSpec{Network: network, Image: "fixture:one"}
	labels, err := apply(ctx, org, app, 1, 8191, spec)
	if err != nil || labels["krill.ingress.port"] != "8191" || labels["krill.ingress.revision"] == "" {
		t.Fatalf("preparation did not sign the applied port: %v, %v", labels, err)
	}
	if labels, err := apply(ctx, org, sibling, 2, 8191, spec); err != nil || len(labels) != 0 {
		t.Fatalf("unrelated app affected by preparation: %v, %v", labels, err)
	}
	if allowed, err := store.clientIngressAllowed(ctx, host); err != nil || allowed {
		t.Fatalf("preparation changed Link authorization: %t, %v", allowed, err)
	}
	t.Run("one connection within ingress deploy transaction", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		cfg := pool.Config()
		cfg.MaxConns = 1
		bounded, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer bounded.Close()
		prep, err := NewIngressReplicaPreparation(NewStore(bounded), host, "fixture-cluster", "fixture-manager")
		if err != nil {
			t.Fatal(err)
		}
		if err := pgx.BeginTxFunc(ctx, bounded, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
			apply, err := prep.PrepareInTransaction(ctx, tx)
			if err != nil {
				return err
			}
			for _, image := range []string{"fixture:new", "fixture:restored"} {
				_, err := apply(ctx, org, app, 2, 8191, docker.ServiceSpec{Network: network, Image: image})
				if err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	exec(`DELETE FROM link_org_grants WHERE org_id=$1`, org)
	if _, err := apply(ctx, org, app, 2, 8191, spec); err == nil {
		t.Fatal("preparation did not recheck the grant before apply")
	}
}
