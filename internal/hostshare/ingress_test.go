package hostshare

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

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
