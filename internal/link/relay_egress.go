package link

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/proshik/krill/internal/netguard"
)

// Limits of one egress stream on the relay.
const (
	// egressHelloTimeout bounds how long the client may take to send the
	// app's ClientHello after the stream header.
	egressHelloTimeout = 10 * time.Second
	// egressDialTimeout bounds connecting to the destination.
	egressDialTimeout = 10 * time.Second
)

// Bounds of a manifest the relay keeps: it is shown, never trusted.
const (
	maxManifestServices = 256
	maxManifestDests    = 64
	maxManifestPath     = 200
)

// serveEgress serves one egress stream of a session: the destination must be
// on the relay's list, the ClientHello inside must name exactly that host, and
// the relay resolves and dials the host itself, refusing private addresses.
// TLS stays end to end: the relay sees the host, the port and the sizes, never
// the content.
func (r *Relay) serveEgress(ctx context.Context, st *yamux.Stream, body []byte, s *relaySession) {
	refuse := func() { r.traffic.refuse(s.peerID) }
	var h egressHeader
	if err := json.Unmarshal(body, &h); err != nil {
		refuse()
		slog.Warn("link: egress refused, malformed header", "peer", s.peer)
		return
	}
	d, err := ParseDestination(h.Host, strconv.Itoa(h.Port))
	if err != nil || d.Host != h.Host {
		refuse()
		slog.Warn("link: egress refused, not an exact host and port", "peer", s.peer, "host_len", len(h.Host))
		return
	}
	dest := d.String()
	conn, allowed, err := r.admitDestination(ctx, st, d)
	if err != nil {
		refuse()
		if !errors.Is(err, context.Canceled) {
			slog.Error("link: egress: read the destination list failed", "peer", s.peer, "err", err)
		}
		return
	}
	if !allowed {
		refuse()
		slog.Warn("link: egress refused, destination not on the relay's list", "peer", s.peer, "service", h.Service, "dest", dest)
		return
	}
	// The relay's own check of the name the app asks for: without it a
	// compromised client could reach another virtual host behind an allowed
	// name's shared TLS front end.
	_ = st.SetReadDeadline(time.Now().Add(egressHelloTimeout))
	hello, sni, err := ReadClientHello(conn)
	if err != nil || sni != d.Host {
		refuse()
		slog.Warn("link: egress refused, no TLS ClientHello for the requested host", "peer", s.peer, "service", h.Service, "dest", dest)
		return
	}
	_ = st.SetReadDeadline(time.Time{})
	cell := r.traffic.cell(trafficKey{Peer: s.peerID, Service: h.Service, Dest: dest})
	dctx, cancel := context.WithTimeout(ctx, egressDialTimeout)
	up, err := r.dial(dctx, "tcp", dest)
	cancel()
	if err != nil {
		cell.refused.Add(1)
		slog.Warn("link: egress: destination unreachable", "peer", s.peer, "service", h.Service, "dest", dest, "category", dialCategory(err))
		return
	}
	defer up.Close()
	cell.conns.Add(1)
	// Write the consumed ClientHello through splice, whose shutdown watcher
	// also owns a blocked first write to the destination.
	conn.reader = io.MultiReader(bytes.NewReader(hello), conn.reader)
	splice(conn, up, &cell.up, &cell.down, s.mux.CloseChan())
}

// replayConn hands buffered bytes back before reading from the stream again.
type replayConn struct {
	net.Conn
	reader io.Reader
}

func (c *replayConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

// Yamux exposes a session close channel but no stream close notification.
// While PostgreSQL admits the stream, a bounded reader observes FIN/reset.
// The handler owns and joins it before reading or forwarding any more bytes.
func (r *Relay) admitDestination(ctx context.Context, st *yamux.Stream, d Destination) (*replayConn, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, decisionTimeout)
	defer cancel()
	stop, done := make(chan struct{}), make(chan struct{})
	var early bytes.Buffer
	go func() {
		defer close(done)
		// Enough for a full ClientHello (including record headers) with
		// bounded room for early data. Larger unadmitted streams are refused.
		_, err := early.ReadFrom(io.LimitReader(st, 2*maxClientHello))
		select {
		case <-stop:
			if errors.Is(err, yamux.ErrTimeout) {
				return // local deadline used only to end this reader
			}
		default:
		}
		cancel()
	}()
	allowed, err := r.store.destinationAllowed(ctx, d)
	close(stop)
	_ = st.SetReadDeadline(time.Now())
	<-done
	if err == nil {
		err = ctx.Err()
	}
	_ = st.SetReadDeadline(time.Time{})
	return &replayConn{Conn: st, reader: io.MultiReader(&early, st)}, allowed, err
}

// dialCategory classifies a failed dial for the log, without the resolver's
// or the peer's own words.
func dialCategory(err error) string {
	var dns *net.DNSError
	switch {
	case errors.Is(err, netguard.ErrBlocked):
		return "blocked"
	case errors.As(err, &dns):
		return CatDNS
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	return CatTCP
}

// boundManifest keeps a manifest to what the relay shows.
func boundManifest(in []ManifestService) []ManifestService {
	if len(in) > maxManifestServices {
		in = in[:maxManifestServices]
	}
	out := make([]ManifestService, 0, len(in))
	for _, m := range in {
		if len(m.Path) > maxManifestPath {
			m.Path = m.Path[:maxManifestPath]
		}
		if len(m.Destinations) > maxManifestDests {
			m.Destinations = m.Destinations[:maxManifestDests]
		}
		ds := make([]string, 0, len(m.Destinations))
		for _, d := range m.Destinations {
			if p, err := ParseDestinationString(d); err == nil {
				ds = append(ds, p.String())
			}
		}
		m.Destinations = ds
		out = append(out, m)
	}
	return out
}

// listsChanged coalesces saves into a token for the service-owned worker.
func (r *Relay) listsChanged() {
	select {
	case r.listWake <- struct{}{}:
	default:
	}
}

const (
	listReadTimeout = 2 * time.Second
	listRetryMin    = 250 * time.Millisecond
	listRetryMax    = 5 * time.Second
)

func (r *Relay) startLists() {
	r.listOnce.Do(func() { r.listWG.Go(r.runLists) })
}

func (r *Relay) runLists() {
	for r.ctx.Err() == nil {
		select {
		case <-r.ctx.Done():
			return
		case <-r.listWake:
		}
		for delay := listRetryMin; r.ctx.Err() == nil && r.pushLists(); delay = min(2*delay, listRetryMax) {
			timer := time.NewTimer(delay)
			select {
			case <-r.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}

// pushLists sends the current list, retrying later if any live session's
// database read fails. Every pass re-reads the registry; closed sessions do
// not retain retry work. A later save coalesces into the next pass.
func (r *Relay) pushLists() (retry bool) {
	for _, sc := range r.reg.all() {
		s, ok := sc.(*relaySession)
		if !ok || !s.egress || s.ctx.Err() != nil {
			continue
		}
		err := s.sendLists(r.store)
		if s.ctx.Err() != nil {
			continue
		}
		switch {
		case errors.Is(err, errListRead):
			slog.Warn("link: read the destination list failed; will retry", "peer", s.peer, "err", err)
			retry = true
		case err != nil:
			slog.Info("link: lists not delivered; the session ends", "peer", s.peer, "err", err)
			_ = s.mux.Close()
		}
	}
	return retry
}

// sendLists writes the current list to a session that has had its hello.
func (s *relaySession) sendLists(store *Store) error {
	s.ctlMu.Lock()
	defer s.ctlMu.Unlock()
	if !s.ready || s.ctx.Err() != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(s.ctx, listReadTimeout)
	defer cancel()
	dests, err := store.confirmedDestinations(ctx)
	if err != nil {
		return fmt.Errorf("%w: %v", errListRead, err)
	}
	if slices.Equal(s.lastDests, dests) {
		return nil
	}
	if err := writeMessage(s.ctl, message{Type: "lists", Destinations: dests}); err != nil {
		return err
	}
	s.lastDests = dests
	return nil
}

// errListRead is a destination list the relay could not read.
var errListRead = errors.New("read the destination list")

// sendHello answers the client's hello: first on the control stream, with
// the destination list for a client that speaks egress, read under the
// session's write lock so no lists can precede or outdate it.
func (s *relaySession) sendHello(ctx context.Context, store *Store, version string) error {
	s.ctlMu.Lock()
	defer s.ctlMu.Unlock()
	m := message{Type: "hello", Proto: ProtoVersion, KrillVersion: version, Egress: true}
	if s.egress {
		dctx, cancel := context.WithTimeout(ctx, listReadTimeout)
		dests, err := store.confirmedDestinations(dctx)
		cancel()
		if err != nil {
			// An empty list would read as "nothing allowed" until the next
			// change: end the attempt, the client reconnects.
			return fmt.Errorf("%w: %v", errListRead, err)
		}
		m.Destinations = dests
	}
	if err := writeMessage(s.ctl, m); err != nil {
		return err
	}
	s.lastDests = m.Destinations
	s.ready = true
	return nil
}
