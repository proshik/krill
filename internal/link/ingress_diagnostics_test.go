package link

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

func TestIngressAdmissionSnapshotDoesNotObserveOrExtendProof(t *testing.T) {
	s := NewService(nil, nil, Config{AdvertiseAddr: "127.0.0.1", IngressClient: &IngressClientConfig{
		Host: "app.example.test", Observe: func(context.Context, string, string) (string, string, error) {
			t.Fatal("diagnostics triggered a probe")
			return "", "", nil
		},
	}})
	t.Cleanup(s.Close)
	s.role.Store(RoleClient)
	a, b := net.Pipe()
	t.Cleanup(func() { _ = b.Close() })
	mux, err := yamux.Client(a, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mux.Close() })
	s.client.cur = mux
	g := s.client.ingress
	g.pin = ingressPin{mux: mux, task: "task", generation: "generation"}
	g.provenAt = time.Now()
	first := s.IngressAdmissionSnapshot()
	second := s.IngressAdmissionSnapshot()
	if first.State != "open" || first.ObservedAt.IsZero() || first != second {
		t.Fatalf("fresh proof changed during a read: %+v vs %+v", first, second)
	}
	other, remote := net.Pipe()
	t.Cleanup(func() { _ = remote.Close() })
	replacement, err := yamux.Client(other, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = replacement.Close() })
	s.client.cur, g.pin.mux = replacement, replacement
	replaced := s.IngressAdmissionSnapshot()
	if replaced.State != "open" || !second.SameOpenAdmission(first) || second.SameOpenAdmission(replaced) {
		t.Fatalf("open proof did not distinguish two sessions for the same target: %+v vs %+v", second, replaced)
	}
	g.provenAt = time.Now().Add(-time.Minute)
	if got := s.IngressAdmissionSnapshot(); got.State != "unknown" || got.Reason != "proof_stale" {
		t.Fatalf("expired proof reported as %+v", got)
	}
	g.provenAt = time.Now()
	g.draining = true
	if got := s.IngressAdmissionSnapshot(); got.State != "closed" || got.Reason != "draining" {
		t.Fatalf("drain reported as %+v", got)
	}
	g.draining = false
	s.client.cur = nil
	if got := s.IngressAdmissionSnapshot(); got.State != "closed" || got.Reason != "session_disconnected" {
		t.Fatalf("disconnected proof reported as %+v", got)
	}
}
