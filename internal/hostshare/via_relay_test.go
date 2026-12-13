package hostshare

import (
	"context"
	"errors"
	"slices"
	"testing"

	db "github.com/proshik/krill/internal/database/gen"
)

func TestDomainDefaultsToDirectIngress(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	app := f.app(t, f.envID, "web")
	// This insert names the same columns as the previous release. It must
	// remain valid, and neither an exposed nor a TLS host opts in implicitly.
	var id int64
	if err := f.store.pool.QueryRow(ctx,
		"INSERT INTO domains (application_id, host, tls, is_primary, exposed, paths) VALUES ($1, $2, true, false, true, '') RETURNING id",
		app, "hooks.example.test",
	).Scan(&id); err != nil {
		t.Fatal(err)
	}
	d, err := f.q.GetDomain(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if d.ViaRelay {
		t.Fatal("a domain written by a client that does not specify via_relay must remain direct")
	}
}

func TestSetViaRelaySwitchesTheWholeHost(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	web, api, metrics := f.app(t, f.envID, "web"), f.app(t, f.envID, "api"), f.app(t, f.envID, "metrics")
	const host = "hooks.example.test"
	add := func(id int64, path string) db.Domain {
		t.Helper()
		d, err := f.store.Add(ctx, AddParams{AppID: id, Host: host, Exposed: true, TLS: true, Paths: []string{path}})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	d1, d2 := add(web, "/hooks"), add(api, "/api")
	check := func(on bool, domains ...db.Domain) {
		t.Helper()
		for _, d := range domains {
			saved, err := f.q.GetDomain(ctx, d.ID)
			if err != nil || saved.ViaRelay != on || saved.Exposed != d.Exposed || saved.Tls != d.Tls {
				t.Fatalf("domain %d: got via_relay=%v tls=%v exposed=%v, err=%v", d.ID, saved.ViaRelay, saved.Tls, saved.Exposed, err)
			}
		}
	}
	refs, err := f.store.SetViaRelay(ctx, d1.ID, true)
	if err != nil || !slices.Equal(refs, []AppRef{{ID: web, Port: 80}, {ID: api, Port: 80}}) {
		t.Fatalf("enable: got app refs %v, err=%v", refs, err)
	}
	check(true, d1, d2)
	d3 := add(metrics, "/metrics")
	check(true, d3)
	refs, err = f.store.SetViaRelay(ctx, d2.ID, false)
	if err != nil || !slices.Equal(refs, []AppRef{{ID: web, Port: 80}, {ID: api, Port: 80}, {ID: metrics, Port: 80}}) {
		t.Fatalf("disable: got app refs %v, err=%v", refs, err)
	}
	check(false, d1, d2, d3)
}

func TestSetViaRelayRequiresAnExposedTLSRoute(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	app := f.app(t, f.envID, "web")
	for _, p := range []AddParams{
		{AppID: app, Host: "internal.example.test", TLS: true},
		{AppID: app, Host: "plain.example.test", Exposed: true},
	} {
		d, err := f.store.Add(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.SetViaRelay(ctx, d.ID, true); !errors.Is(err, ErrViaRelayUnavailable) {
			t.Fatalf("%s: want unavailable, got %v", p.Host, err)
		}
		saved, err := f.q.GetDomain(ctx, d.ID)
		if err != nil || saved.ViaRelay {
			t.Fatalf("%s: refused enable changed persisted flag: %v, %v", p.Host, saved.ViaRelay, err)
		}
	}
}
