package hostshare

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	db "github.com/proshik/krill/internal/database/gen"
)

func ingressPeer(t *testing.T, f fixture, name string) db.LinkPeer {
	t.Helper()
	p, err := f.q.CreateLinkPeer(context.Background(), db.CreateLinkPeerParams{Name: name, CertSha256: name + "-fingerprint"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func allowIngressOperator(context.Context, db.DBTX) bool { return true }

func TestFixedIngressSelectionRequiresGrant(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	app := f.app(t, f.envID, "fixed")
	d, err := f.store.Add(ctx, AddParams{AppID: app, Host: "fixed.example.test", TLS: true, Exposed: true})
	if err != nil {
		t.Fatal(err)
	}
	path, err := f.q.GetLinkEgressAppPath(ctx, app)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.q.InitLinkSettings(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.q.SetLinkRoleClient(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE link_settings SET paired_at=now()`); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetFixedIngress(ctx, d.Host, d.ID, app, path.OrgID, true); !errors.Is(err, ErrViaRelayUnavailable) {
		t.Fatal("selected application without an organization grant")
	}
	if got, err := f.q.GetDomain(ctx, d.ID); err != nil || got.ViaRelay {
		t.Fatalf("ungranted route changed: %v", err)
	}
	if _, err := f.q.GrantLinkOrg(ctx, path.OrgID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetFixedIngress(ctx, d.Host, d.ID, app, path.OrgID, true); err != nil {
		t.Fatalf("valid selection refused: %v", err)
	}
	if _, err := f.q.RevokeLinkOrg(ctx, path.OrgID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetFixedIngress(ctx, d.Host, d.ID, app, path.OrgID, false); err != nil {
		t.Fatalf("local return requires grant: %v", err)
	}
}

func TestChangeIngressHost(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	f.relayOn(t, "link.example.test")
	p, other := ingressPeer(t, f, "client"), ingressPeer(t, f, "other")
	const host, neighbor = "hooks.example.test", "next.example.test"
	if err := f.store.ReplaceIngressHosts(ctx, []IngressHost{{Host: neighbor, Peer: other.Name, AllowedIPs: []string{"192.0.2.0/24"}}}); err != nil {
		t.Fatal(err)
	}
	change := func(h string, owner db.LinkPeer, reserve, wantChange, wantErr bool) {
		t.Helper()
		changed, err := f.store.ChangeIngressHost(ctx, h, owner.Name, owner.ID, reserve, allowIngressOperator)
		if changed != wantChange || (err != nil) != wantErr {
			t.Fatalf("%s: changed=%v err=%v", h, changed, err)
		}
	}
	change("Link.Example.Test.", p, true, false, true)
	change(neighbor, other, true, false, false)
	change("Hooks.example.test.", p, true, true, false)
	change(host, other, true, false, true)
	change(host, other, false, false, true)
	change(host, p, false, true, false)
	change(host, p, false, false, false)
	if _, err := f.q.DeleteLinkPeer(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	fresh := ingressPeer(t, f, p.Name)
	change(host, p, true, false, true)
	change(host, fresh, true, true, false)
	change(host, p, false, false, true)
	rows, err := f.q.ListRelayIngressReservations(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("reservations: %v %v", rows, err)
	}
	for _, r := range rows {
		if r.Host == neighbor && (r.AllowedIps != "192.0.2.0/24" || r.PeerID != other.ID) || r.Host == host && r.PeerID != fresh.ID {
			t.Fatalf("unexpected change: %+v", r)
		}
	}
	start := make(chan struct{})
	won := make(chan bool, 2)
	for _, owner := range []db.LinkPeer{other, fresh} {
		go func() {
			<-start
			changed, err := f.store.ChangeIngressHost(ctx, "race.example.test", owner.Name, owner.ID, true, allowIngressOperator)
			won <- changed && err == nil
		}()
	}
	close(start)
	first, second := <-won, <-won
	if first == second {
		t.Fatal("expected one reservation winner")
	}
}

func TestReplaceIngressHostsPersistsCanonicalPeerReservation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.relayOn(t, "link.example.test")
	f.panelOn(t, "panel.example.test")
	peer := ingressPeer(t, f, "fixture-peer")
	const host = "hooks.example.test"
	want := []IngressHost{{Host: " Hooks.Example.Test. ", Peer: peer.Name,
		AllowedIPs: []string{"192.0.2.44/24", "192.0.2.0/24", " 2001:db8::1 ", "::ffff:198.51.100.3"}}}
	if err := f.store.ReplaceIngressHosts(ctx, want); err != nil {
		t.Fatal(err)
	}
	var gotHost, ips string
	var peerID int64
	if err := f.store.pool.QueryRow(ctx, `SELECT host, peer_id, allowed_ips FROM link_ingress_hosts`).Scan(&gotHost, &peerID, &ips); err != nil {
		t.Fatal(err)
	}
	if gotHost != host || peerID != peer.ID || ips != "192.0.2.0/24\n2001:db8::1/128\n198.51.100.3/32" {
		t.Fatalf("stored host %q, peer %d, IPs %q", gotHost, peerID, ips)
	}
	wantConflict(t, f.store.SetPanelDomain(ctx, host), KeyReservedLink)
	wantConflict(t, f.store.ReserveLinkHost(ctx, host, func(*db.Queries) error { return nil }), KeyReservedLink)
	_, err := f.store.Add(ctx, AddParams{AppID: f.app(t, f.envID, "web"), Host: host})
	wantConflict(t, err, KeyReservedLink)
	if err := f.store.ReplaceIngressHosts(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetPanelDomain(ctx, host); err != nil {
		t.Fatalf("removed ingress host is still reserved: %v", err)
	}
}

func TestReplaceIngressHostsRefusesInvalidBatchAtomically(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.relayOn(t, "link.example.test")
	f.panelOn(t, "panel.example.test")
	if _, err := f.store.Add(ctx, AddParams{AppID: f.app(t, f.envID, "web"), Host: "app.example.test"}); err != nil {
		t.Fatal(err)
	}
	peer := ingressPeer(t, f, "fixture-peer")
	old := IngressHost{Host: "old.example.test", Peer: peer.Name}
	if err := f.store.ReplaceIngressHosts(ctx, []IngressHost{old}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		bad  IngressHost
		key  string
		want error
	}{
		{"panel", IngressHost{Host: "panel.example.test", Peer: peer.Name}, KeyReservedPanel, nil},
		{"app", IngressHost{Host: "app.example.test", Peer: peer.Name}, KeyHostTaken, nil},
		{"link", IngressHost{Host: "link.example.test", Peer: peer.Name}, KeyReservedLink, nil},
		{"unknown peer", IngressHost{Host: "host.example.test", Peer: "absent"}, "", ErrIngressPeer},
		{"duplicate", IngressHost{Host: " New.Example.Test. ", Peer: peer.Name}, "", ErrIngressDuplicate},
		{"invalid IP", IngressHost{Host: "host.example.test", Peer: peer.Name, AllowedIPs: []string{"192.0.2.1/64"}}, "", ErrIngressAllowlist},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := f.store.ReplaceIngressHosts(ctx, []IngressHost{{Host: "new.example.test", Peer: peer.Name}, tc.bad})
			if tc.key != "" {
				wantConflict(t, err, tc.key)
			} else if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			hosts, err := f.q.ListLinkIngressHosts(ctx)
			if err != nil || len(hosts) != 1 || hosts[0] != old.Host {
				t.Fatalf("refused edit changed the list: %v, %v", hosts, err)
			}
		})
	}
	if err := f.q.SetLinkRoleClient(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.store.ReplaceIngressHosts(ctx, nil); !errors.Is(err, ErrIngressRelayOnly) {
		t.Fatalf("client role was able to write a relay reservation: %v", err)
	}
}

func TestChangeIngressHostRacesApplicationReservation(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	f.relayOn(t, "link.example.test")
	peer := ingressPeer(t, f, "fixture-peer")
	app := f.app(t, f.envID, "web")
	const host = "hooks.example.test"
	// Hold Add between its reservation check and INSERT. Only the shared
	// hostname lock (not the ingress list lock) can keep reserve out now.
	block, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer block.Rollback(t.Context())
	if _, err := block.Exec(ctx, "LOCK TABLE domains IN SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	waitLock := func(filter string) {
		t.Helper()
		for {
			var waiting bool
			if err := block.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE NOT granted AND `+filter+`)`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	added, reserved := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := f.store.Add(ctx, AddParams{AppID: app, Host: host})
		added <- err
	}()
	waitLock(`relation='domains'::regclass AND mode='RowExclusiveLock'`)
	go func() {
		_, err := f.store.ChangeIngressHost(ctx, "Hooks.example.test.", peer.Name, peer.ID, true, allowIngressOperator)
		reserved <- err
	}()
	waitLock(`locktype='advisory'`)
	if err := block.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-added; err != nil {
		t.Fatal(err)
	}
	wantConflict(t, <-reserved, KeyHostTaken)
	var domains, reservations int
	if err := f.store.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM domains WHERE host=$1),(SELECT count(*) FROM link_ingress_hosts WHERE host=$1)`, host).Scan(&domains, &reservations); err != nil || domains != 1 || reservations != 0 {
		t.Fatalf("domain=%d reservation=%d err=%v", domains, reservations, err)
	}
}

func TestReplaceIngressHostsRacesApplicationReservation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.relayOn(t, "link.example.test")
	peer := ingressPeer(t, f, "fixture-peer")
	app := f.app(t, f.envID, "web")
	for i := 0; i < 6; i++ {
		host := fmt.Sprintf("hooks-%d.example.test", i)
		start := make(chan struct{})
		var wg sync.WaitGroup
		var ingressErr, appErr error
		wg.Go(func() {
			<-start
			ingressErr = f.store.ReplaceIngressHosts(ctx, []IngressHost{{Host: host, Peer: peer.Name}})
		})
		wg.Go(func() {
			<-start
			_, appErr = f.store.Add(ctx, AddParams{AppID: app, Host: host})
		})
		close(start)
		wg.Wait()
		switch {
		case ingressErr == nil:
			wantConflict(t, appErr, KeyReservedLink)
		case appErr == nil:
			wantConflict(t, ingressErr, KeyHostTaken)
		default:
			t.Fatalf("both writes refused: ingress %v, app %v", ingressErr, appErr)
		}
	}
}
