package link

import (
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// When the session ends, splice closes both sides even though neither side
// closed: a stream of an ended session reads as EOF, and the destination may
// keep its half open and silent for ever.
func TestSpliceEndsWithTheSession(t *testing.T) {
	a, a2 := net.Pipe()
	b, b2 := net.Pipe()
	defer a2.Close()
	defer b2.Close()
	done := make(chan struct{})
	ended := make(chan struct{})
	var up, down atomic.Int64
	go func() { splice(a, b, &up, &down, done); close(ended) }()
	select {
	case <-ended:
		t.Fatal("splice ended before anything closed")
	case <-time.After(100 * time.Millisecond):
	}
	close(done)
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("splice outlived its session")
	}
}

func TestTrafficSnapshotSeparatesDetailAndOverflow(t *testing.T) {
	const dest = "api.example.com:443"
	metrics := newTraffic()
	metrics.cell(trafficKey{Peer: 1, Service: 0, Dest: dest})
	metrics.cell(trafficKey{Peer: 1, Service: 1, Dest: dest}).up.Add(7)
	metrics.cell(trafficKey{Peer: 1, Service: 1, Dest: "other.example.com:443"}).up.Add(2)
	for i := int64(2); i < 255; i++ {
		metrics.cell(trafficKey{Peer: 1, Service: i, Dest: dest}).down.Add(1)
	}
	metrics.cell(trafficKey{Peer: 1, Service: 255, Dest: dest}).up.Add(11)
	metrics.refuse(1)
	for peer := int64(2); peer <= 17; peer++ {
		for service := int64(0); service < 256; service++ {
			metrics.cell(trafficKey{Peer: peer, Service: service, Dest: dest}).down.Add(1)
		}
	}
	out := metrics.snapshot(1, nil, "")
	if len(out.Series) != 256 || out.Series[0].ServiceID != 0 || out.Series[0].BytesToDestination != 0 {
		t.Fatalf("detail is not bounded, sorted, or preserving zeros: rows=%d", len(out.Series))
	}
	if out.PeerOverflow == nil || out.PeerOverflow.BytesToDestination != 11 || out.GlobalOverflow == nil || out.GlobalOverflow.BytesFromDestination != 258 || out.PeerRefused == nil || *out.PeerRefused != 1 {
		t.Fatalf("wrong overflow or peer refusals: peer=%+v global=%+v", out.PeerOverflow, out.GlobalOverflow)
	}
	service := int64(1)
	filtered := metrics.snapshot(1, &service, dest)
	if len(filtered.Series) != 1 || filtered.Series[0].BytesToDestination != 7 || filtered.Series[0].Destination != dest {
		t.Fatalf("filter mixed neighboring detail: %+v", filtered.Series)
	}
	service = 255
	missing := metrics.snapshot(1, &service, dest)
	if len(missing.Series) != 0 || missing.PeerOverflow == nil || missing.PeerOverflow.BytesToDestination != 11 {
		t.Fatalf("overflow became an exact series or was hidden: %+v", missing)
	}
	reset := newTraffic().snapshot(1, nil, "")
	if out.CounterSetID == "" || reset.CounterSetID == "" || filtered.CounterSetID != out.CounterSetID || reset.CounterSetID == out.CounterSetID ||
		len(reset.Series) != 0 || reset.GlobalOverflow != nil || reset.PeerOverflow != nil {
		t.Fatalf("counter reset not visible: old=%q new=%+v", out.CounterSetID, reset)
	}
}

func TestTrafficOnePeerCannotConsumeDetailBudget(t *testing.T) {
	metrics := newTraffic()
	for i := range maxTrafficKeys {
		metrics.cell(trafficKey{Peer: 1, Service: int64(i), Dest: "api.example.com:443"}).up.Add(1)
	}
	metrics.cell(trafficKey{Peer: 2, Service: 3, Dest: "api.example.com:443"}).up.Add(2)
	rows := metrics.of(2)
	if len(rows) != 1 || rows[0].Service != 3 || rows[0].Up != 2 {
		t.Fatalf("another peer lost its detailed counter: %v", rows)
	}
	if len(metrics.m) > maxTrafficKeys {
		t.Fatalf("detail budget exceeded: %d", len(metrics.m))
	}
}
