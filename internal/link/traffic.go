package link

import (
	"context"
	"crypto/rand"
	"io"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// trafficKey is what egress traffic is counted by: on the relay a peer's
// service and destination, on a client an app's destination (peer 0).
type trafficKey struct {
	Peer    int64
	Service int64
	Dest    string
}

// trafficCell counts one key since the process started; nothing is stored.
type trafficCell struct {
	up, down atomic.Int64 // bytes towards the destination, and back
	conns    atomic.Int64 // connections let through
	refused  atomic.Int64 // connections refused or failed
}

// Traffic is one key's counters.
type Traffic struct {
	Service int64
	Dest    string
	Up      int64
	Down    int64
	Conns   int64
	Refused int64
}

// traffic holds the counters of one side.
type traffic struct {
	mu        sync.Mutex
	m         map[trafficKey]*trafficCell
	perPeer   map[int64]int
	other     trafficCell
	otherUsed bool
	setID     string
}

func newTraffic() *traffic {
	return &traffic{m: map[trafficKey]*trafficCell{}, perPeer: map[int64]int{}, setID: rand.Text()}
}

// The global cap includes overflow cells. On the relay, each peer also has a
// smaller detail budget so one peer cannot consume the global table.
const (
	maxTrafficKeys     = 4096
	maxPeerTrafficKeys = 256
)

func (t *traffic) refuse(peer int64) {
	t.cell(trafficKey{Peer: peer, Service: -1, Dest: "refused"}).refused.Add(1)
}

func (t *traffic) cell(k trafficKey) *trafficCell {
	t.mu.Lock()
	defer t.mu.Unlock()
	if c := t.m[k]; c != nil {
		return c
	}
	detailed := k.Service != -1 || k.Dest != "refused"
	if detailed && k.Peer != 0 && t.perPeer[k.Peer] >= maxPeerTrafficKeys {
		k = trafficKey{Peer: k.Peer, Service: -1, Dest: "other"}
		detailed = false
		if c := t.m[k]; c != nil {
			return c
		}
	}
	if len(t.m) >= maxTrafficKeys {
		t.otherUsed = true
		return &t.other
	}
	if detailed && k.Peer != 0 {
		t.perPeer[k.Peer]++
	}
	c := &trafficCell{}
	t.m[k] = c
	return c
}

// of returns the counters of one peer (0 on a client), by service then
// destination.
func (t *traffic) of(peer int64) []Traffic {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ofLocked(peer)
}

func (t *traffic) ofLocked(peer int64) []Traffic {
	var out []Traffic
	for k, c := range t.m {
		if k.Peer != peer {
			continue
		}
		out = append(out, c.read(k))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Service != out[j].Service {
			return out[i].Service < out[j].Service
		}
		return out[i].Dest < out[j].Dest
	})
	return out
}

func (c *trafficCell) read(k trafficKey) Traffic {
	return Traffic{Service: k.Service, Dest: k.Dest, Up: c.up.Load(), Down: c.down.Load(),
		Conns: c.conns.Load(), Refused: c.refused.Load()}
}

type TrafficCounts struct {
	BytesToDestination   int64 `json:"bytes_to_destination"`
	BytesFromDestination int64 `json:"bytes_from_destination"`
	Connections          int64 `json:"connections"`
	Refused              int64 `json:"refused"`
}

type TrafficSeries struct {
	ServiceID   int64  `json:"service_id"`
	Destination string `json:"destination"`
	TrafficCounts
}

type TrafficSnapshot struct {
	CounterSetID   string          `json:"counter_set_id"`
	SampledAt      time.Time       `json:"sampled_at"`
	Series         []TrafficSeries `json:"series"`
	PeerOverflow   *TrafficCounts  `json:"peer_overflow,omitempty"`
	GlobalOverflow *TrafficCounts  `json:"global_overflow,omitempty"`
	PeerRefused    *int64          `json:"peer_refused,omitempty"`
}

func (tr Traffic) counts() TrafficCounts {
	return TrafficCounts{BytesToDestination: tr.Up, BytesFromDestination: tr.Down, Connections: tr.Conns, Refused: tr.Refused}
}

func (t *traffic) snapshot(peer int64, serviceID *int64, destination string) TrafficSnapshot {
	t.mu.Lock()
	out := TrafficSnapshot{CounterSetID: t.setID, SampledAt: time.Now().UTC(), Series: []TrafficSeries{}}
	rows := t.ofLocked(peer)
	if t.otherUsed {
		counts := t.other.read(trafficKey{}).counts()
		out.GlobalOverflow = &counts
	}
	t.mu.Unlock()
	for _, row := range rows {
		switch {
		case row.Service == -1 && row.Dest == "refused":
			out.PeerRefused = &row.Refused
		case row.Service == -1 && row.Dest == "other":
			counts := row.counts()
			out.PeerOverflow = &counts
		case (serviceID == nil || *serviceID == row.Service) && (destination == "" || destination == row.Dest):
			out.Series = append(out.Series, TrafficSeries{ServiceID: row.Service, Destination: row.Dest, TrafficCounts: row.counts()})
		}
	}
	return out
}

func (s *Service) RelayTraffic(ctx context.Context, peer string, serviceID *int64, destination string) (int64, TrafficSnapshot, error) {
	var peerID int64
	if err := s.store.pool.QueryRow(ctx, "SELECT id FROM link_peers WHERE name = $1", peer).Scan(&peerID); err != nil {
		return 0, TrafficSnapshot{}, err
	}
	return peerID, s.relay.traffic.snapshot(peerID, serviceID, destination), nil
}

// countingWriter adds what it writes to n.
type countingWriter struct {
	w io.Writer
	n *atomic.Int64
}

func (c countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n.Add(int64(n))
	return n, err
}

// halfClose ends c's sending side: CloseWrite where the connection has one
// (TCP, TLS), Close otherwise (a yamux stream's Close is a half close: it
// keeps reading until the other side closes too).
func halfClose(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

// splice copies a→b and b→a until both directions end, half-closing each
// destination when its source ends, and counts the bytes: a→b into up, b→a
// into down. It closes both connections when it returns, and as soon as
// sessionDone closes: a stream of an ended session reads as a plain EOF,
// and the other side might never close its half.
func splice(a, b net.Conn, up, down *atomic.Int64, sessionDone <-chan struct{}) {
	var wg sync.WaitGroup
	finished := make(chan struct{})
	defer close(finished)
	go func() {
		select {
		case <-sessionDone:
			_ = a.Close()
			_ = b.Close()
		case <-finished:
		}
	}()
	wg.Add(2)
	cp := func(dst, src net.Conn, n *atomic.Int64) {
		defer wg.Done()
		_, err := io.Copy(countingWriter{w: dst, n: n}, src)
		if err != nil {
			// A broken direction ends the other one too.
			_ = a.Close()
			_ = b.Close()
			return
		}
		halfClose(dst)
	}
	go cp(b, a, up)
	go cp(a, b, down)
	wg.Wait()
	_ = a.Close()
	_ = b.Close()
}
