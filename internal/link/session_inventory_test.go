package link

import (
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/proshik/krill/internal/testutil"
)

func TestSessionInventoryKeepsRoleRequirements(t *testing.T) {
	ctx := t.Context()
	s := NewService(testutil.NewTestDB(t), nil, Config{LinkListenAddr: ":22"})
	if err := s.store.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.store.q.SetLinkRoleClient(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	before, err := s.SessionInventory(ctx, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOff(ctx); err != nil {
		t.Fatal(err)
	}
	if before.Role != RoleClient || s.ListenError() != nil || !before.Requirements.ListenerFailed || before.Requirements.Client != "port_taken" {
		t.Fatal("client snapshot lost its listener error on role change")
	}
}

func TestSessionInventoryIncompletePeer(t *testing.T) {
	s := NewService(nil, nil, Config{})
	t.Cleanup(s.Close)
	a, b := net.Pipe()
	t.Cleanup(func() { _ = b.Close() })
	mux, err := yamux.Server(a, muxConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mux.Close() })
	live := &relaySession{mux: mux, since: time.Now(), egress: true, version: "v1.0.0+private.example.test"}
	if err := s.relay.reg.admit(1, live, func() error { return nil }, nil); err != nil {
		t.Fatal(err)
	}
	read := func() PeerInventory {
		p := PeerInventory{PeerID: 1, State: "disconnected"}
		s.relay.observePeer(&p, nil)
		return p
	}
	if p := read(); p.Session != nil || p.State != StateConnecting {
		t.Fatal("registration alone is not an established session")
	}
	metrics := newSessionMetrics()
	live.metrics.Store(metrics)
	first := read()
	if first.Session == nil || first.Session.RemoteVersion != "" || first.Session.LatencyNS != nil || first.Services != nil {
		t.Fatal("untrusted version, missing ping or missing manifest reported as data")
	}
	zero := time.Duration(0)
	metrics.rtt.Store(&zero)
	manifest := boundManifest([]ManifestService{{ID: 99, Path: "private", Destinations: []string{"api.example.test:443", "127.0.0.1:80"}}})
	live.services.Store(&manifest)
	second := read()
	data, err := json.Marshal(second)
	if err != nil || strings.Contains(string(data), "private") || strings.Contains(string(data), "127.0.0.1") || !strings.Contains(string(data), `"latency_ns":0`) {
		t.Fatal("unsafe or missing metadata")
	}
	if second.Session.ID != first.Session.ID || first.Session.LatencyNS != nil || len(second.Services) != 1 || len(second.Services[0].Destinations) != 1 || second.Services[0].Destinations[0].Allowed != nil {
		t.Fatal("a new ping changed the earlier snapshot or unknown policy became a decision")
	}
	if err := mux.Close(); err != nil {
		t.Fatal(err)
	}
	if p := read(); p.State != "disconnected" || p.Session != nil || p.Services != nil {
		t.Fatal("closed session still visible before unregistering")
	}
}
