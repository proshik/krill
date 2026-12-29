package server_test

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/hostshare"
	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/server"
)

func inventoryLoopback(t *testing.T, relay bool) func(*server.Server, *linkEnv) {
	t.Helper()
	return func(s *server.Server, e *linkEnv) {
		// Stock setup refuses a loopback relay for a real container gateway.
		// Boot from saved relay settings for the in-process gateway instead.
		if relay {
			host := "private-relay.example.test"
			ca, err := link.NewCA(time.Now())
			if err != nil {
				t.Fatal(err)
			}
			cert, err := link.IssueServer(ca, host, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			caKey, serverKey := secret.Enc(ca.KeyPEM), secret.Enc(cert.KeyPEM)
			if err := e.q.SetLinkRelay(t.Context(), db.SetLinkRelayParams{LinkHost: &host, CaKey: &caKey, CaCert: &ca.CertPEM, ServerKey: &serverKey, ServerCert: &cert.CertPEM}); err != nil {
				t.Fatal("seed relay settings")
			}
		}
		e.link = link.NewService(e.pool, hostshare.NewStore(e.pool), link.Config{
			ListenAddr: ":8080", LinkListenAddr: "127.0.0.1" + freeLinkPort(t), AdvertiseAddr: "192.0.2.10", Version: "v0.0.0-test",
		})
		t.Cleanup(e.link.Close)
		if err := e.link.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		s.SetLink(e.link)
	}
}

func TestLinkInventorySessionAndGrant(t *testing.T) {
	ctx := t.Context()
	run := buildCLI(t, t.TempDir())
	relay := newLinkServer(t, "192.0.2.10", inventoryLoopback(t, true), withLinkAPI)
	rtoken, _ := linkOperatorToken(t, relay, "relay@example.test")
	addr := localLinkAPIGateway(t, relay)
	client := newLinkServer(t, "192.0.2.11", inventoryLoopback(t, false), withEgress(t), withRollback(gateOlder), withLinkAPI)
	const email = "client@example.test"
	base, cookie, org, app := egressOrg(t, client, email)
	user, err := client.q.GetUserByEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	ctoken := issueAPIToken(t, client.q, user.ID, org, api.LevelOperator)
	provision := issueAPIToken(t, client.q, user.ID, org, api.LevelProvision)
	_, _, other := nodesOrg(t, client.q, client.orgSvc, "other@example.test", "Foreign")
	otherApp := seedMCPApp(t, client.q, client.orgSvc, other)
	if err := client.q.AddAppLinkDestination(ctx, db.AddAppLinkDestinationParams{ApplicationID: otherApp, Host: "foreign.example.test", Port: 443}); err != nil {
		t.Fatal(err)
	}
	if err := client.link.SetGrant(ctx, other, true); err != nil {
		t.Fatal(err)
	}
	dest := link.Destination{Host: "api.example.test", Port: 443}
	if err := relay.link.AddDestination(ctx, dest); err != nil {
		t.Fatal(err)
	}
	code, err := relay.link.CreatePairingCode(ctx, "client-a", addr)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.link.Pair(ctx, code); err != nil {
		t.Fatal("pair loopback client")
	}
	wait := func(what string, ready func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !ready() {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
			time.Sleep(15 * time.Millisecond)
		}
	}
	connected := func() bool {
		peers, err := relay.link.Peers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(peers) == 1 && peers[0].Connected && peers[0].Session.Latency > 0 && client.link.ClientStatus().Latency > 0
	}
	wait("initial handshake and pings", connected)
	if err := client.link.SetGrant(ctx, org, true); err != nil {
		t.Fatal(err)
	}
	if err := client.link.SetAppDestinations(ctx, org, app, []link.Destination{dest}); err != nil {
		t.Fatal(err)
	}
	manifest := func(count int) bool {
		peers, err := relay.link.Peers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(peers) == 1 && peers[0].Connected && len(peers[0].Session.Services) == count
	}
	wait("both granted services", func() bool { return manifest(2) })
	if w := linkREST(client, provision, "GET", inventoryRoute, ""); w.Code != 403 {
		t.Fatal("provision read an active session")
	}
	latency := regexp.MustCompile(`"latency_ns":[0-9]+`)
	observation := func(e *linkEnv, token string) func() api.LinkInventory {
		ts := httptest.NewServer(e.h)
		t.Cleanup(ts.Close)
		call := linkMCP(t, e, token)
		return func() api.LinkInventory {
			t.Helper()
			w := linkREST(e, token, "GET", inventoryRoute, "")
			text, failed := call(inventoryTool, `{}`)
			cli := run(t, ts.URL, token, "", 0, "link", "inventory")
			if w.Code != 200 || failed {
				t.Fatalf("inventory HTTP %d, tool failed: %t", w.Code, failed)
			}
			var got api.LinkInventory
			var stable []byte
			for _, raw := range [][]byte{w.Body.Bytes(), []byte(text), cli} {
				var compact bytes.Buffer
				if json.Compact(&compact, raw) != nil {
					t.Fatal("invalid inventory JSON")
				}
				// Keep presence and numeric type, but allow a ping between reads.
				wire := latency.ReplaceAll(compact.Bytes(), []byte(`"latency_ns":0`))
				if stable != nil && !bytes.Equal(stable, wire) {
					t.Fatal("inventory JSON differs across transports")
				}
				stable = wire
			}
			for _, forbidden := range []string{code, addr, "127.0.0.1", "private-relay", "192.0.2.", "PRIVATE KEY", "CERTIFICATE", "bots/", "Proj/", "@example.test", "bytes_", "counter_set_id", "sha256", "token"} {
				if bytes.Contains(stable, []byte(forbidden)) {
					t.Fatal("inventory leaked non-public data or traffic counters")
				}
			}
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			return got
		}
	}
	readClient, readRelay := observation(client, ctoken), observation(relay, rtoken)
	c, r := readClient(), readRelay()
	if c.Client == nil || c.Client.State != "connected" || c.Client.Session == nil ||
		c.Requirements.Egress != "link_loopback" || c.Requirements.Rollback != "older" ||
		!slices.Equal(c.Client.GrantCandidates, []int64{org}) || !slices.Equal(c.Client.OrgGrants, []int64{org, other}) ||
		!slices.Equal(c.Client.Offered, []string{dest.String()}) {
		t.Fatal("client session, requirements or grant selection missing")
	}
	if r.Relay == nil || len(r.Relay.Peers) != 1 || !slices.Equal(r.Relay.Offered, c.Client.Offered) {
		t.Fatal("relay offers or peers missing")
	}
	peer := r.Relay.Peers[0]
	if peer.PeerID <= 0 || peer.Name != "client-a" || peer.State != "connected" || peer.Session == nil || len(peer.Services) != 2 || len(c.Client.Services) != 1 || !reflect.DeepEqual(peer.Services[:1], c.Client.Services) {
		t.Fatal("wrong peer manifest or cross-tenant client inventory")
	}
	for _, session := range []*link.SessionMetadata{peer.Session, c.Client.Session} {
		if session.ID == "" || session.Since.IsZero() || session.LatencyNS == nil || session.RemoteVersion != "v0.0.0-test" || !session.Egress {
			t.Fatal("incomplete established session")
		}
	}
	checkService := func(svcs []link.InventoryService, allowed bool) {
		t.Helper()
		if len(svcs) == 0 || svcs[0].ServiceID != app || len(svcs[0].Destinations) != 1 {
			t.Fatal("missing service")
		}
		d := svcs[0].Destinations[0]
		if d.Destination != dest.String() || d.Allowed == nil || *d.Allowed != allowed {
			t.Fatal("wrong effective destination")
		}
	}
	checkService(c.Client.Services, true)
	page := getWithCookie(t, client.h, base+"/link", cookie)
	for _, want := range []string{c.Client.Session.RemoteVersion, c.Client.Session.Since.Local().Format("2006-01-02 15:04"), dest.String(), "bots/prod/notifier"} {
		if page.Code != 200 || !strings.Contains(page.Body.String(), want) {
			t.Fatalf("Link panel missing %s", want)
		}
	}
	if err := relay.link.RemoveDestination(ctx, dest); err != nil {
		t.Fatal(err)
	}
	wait("relay list withdrawal", func() bool { ds, ok := client.link.ClientRelayDestinations(); return ok && len(ds) == 0 })
	checkService(readClient().Client.Services, false)
	checkService(readRelay().Relay.Peers[0].Services, false)
	if err := client.link.SetGrant(ctx, org, false); err != nil {
		t.Fatal(err)
	}
	wait("grant withdrawal", func() bool { return manifest(1) })
	if v := readClient().Client; len(v.Services) != 0 || !slices.Equal(v.OrgGrants, []int64{other}) || !slices.Equal(v.GrantCandidates, []int64{org}) || v.Session.ID != c.Client.Session.ID {
		t.Fatal("revoked service visible, grant candidate lost or session changed")
	}
	if err := client.link.SetOff(ctx); err != nil {
		t.Fatal(err)
	}
	wait("relay disconnect", func() bool {
		peers, err := relay.link.Peers(ctx)
		return err == nil && len(peers) == 1 && !peers[0].Connected
	})
	if p := readRelay().Relay.Peers[0]; p.State != "disconnected" || p.Session != nil || p.Services != nil {
		t.Fatal("disconnected peer retained live data")
	}
	if err := client.link.SetClient(ctx); err != nil {
		t.Fatal(err)
	}
	wait("reconnect and fresh manifest", func() bool { return connected() && manifest(1) })
	next := readRelay().Relay.Peers[0]
	if next.PeerID != peer.PeerID || next.Session.ID == peer.Session.ID || next.Services[0].ServiceID != otherApp || readClient().Client.Session.ID == c.Client.Session.ID {
		t.Fatal("reconnect reused the previous observation")
	}
	if err := client.link.SetGrant(ctx, org, true); err != nil {
		t.Fatal(err)
	}
	if err := client.link.ForgetRelay(ctx); err != nil {
		t.Fatal(err)
	}
	wait("client unpaired", func() bool { return client.link.ClientStatus().State == link.StateUnpaired })
	if v := readClient().Client; v.State != "unpaired" || v.Session != nil || v.Offered != nil || len(v.Services) != 1 || v.Services[0].Destinations[0].Allowed != nil {
		t.Fatal("cached offer became policy without a session")
	}
}
