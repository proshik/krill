//go:build integration

package link

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/jackc/pgx/v5"

	"github.com/proshik/krill/internal/netguard"
	"github.com/proshik/krill/internal/testutil"
)

const testDest = "api.example.com"

// tlsEcho is a TLS server for one host that answers "pong" to "ping".
type tlsEcho struct {
	ln   net.Listener
	pool *x509.CertPool
}

func startTLSEcho(t *testing.T, host string) *tlsEcho {
	t.Helper()
	kp, err := NewSelfSigned(host, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tlsCert(kp)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 4)
				if _, err := io.ReadFull(c, buf); err == nil && string(buf) == "ping" {
					_, _ = c.Write([]byte("pong"))
				}
			}(c)
		}
	}()
	pool := x509.NewCertPool()
	leaf, _ := ParseCert(kp.CertPEM)
	pool.AddCert(leaf)
	return &tlsEcho{ln: ln, pool: pool}
}

// relayDialsTo makes the relay reach every destination at addr, recording
// what it dialed.
func relayDialsTo(relay install, addr string) func() []string {
	var mu sync.Mutex
	var dialed []string
	relay.svc.relay.dial = func(ctx context.Context, network, dest string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, dest)
		mu.Unlock()
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(dialed)
	}
}

// roundTrip opens an egress stream for d and speaks TLS through it to sni.
func roundTrip(t *testing.T, client install, d Destination, sni string, roots *x509.CertPool) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, _, err := client.svc.client.OpenEgress(ctx, d, 7)
	if err != nil {
		return err
	}
	defer st.Close()
	tc := tls.Client(st, &tls.Config{ServerName: sni, RootCAs: roots, MinVersion: tls.VersionTLS12})
	_ = tc.SetDeadline(time.Now().Add(10 * time.Second))
	if err := tc.HandshakeContext(ctx); err != nil {
		return err
	}
	if _, err := tc.Write([]byte("ping")); err != nil {
		return err
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(tc, buf); err != nil {
		return err
	}
	if string(buf) != "pong" {
		return errors.New("unexpected answer " + string(buf))
	}
	return nil
}

// An egress stream through two in-process link endpoints reaches a TLS
// server end to end; the relay refuses a destination off its list and a
// ClientHello naming another host than the declared one, before it dials
// anything.
func TestEgressStreamThroughTheLink(t *testing.T) {
	relay, client, _ := pairedPair(t)
	ctx := context.Background()
	srv := startTLSEcho(t, testDest)
	dialed := relayDialsTo(relay, srv.ln.Addr().String())
	d := Destination{Host: testDest, Port: 443}

	// Not on the relay's list yet.
	if err := roundTrip(t, client, d, testDest, srv.pool); err == nil {
		t.Fatal("a destination off the relay's list went through")
	}
	if got := dialed(); len(got) != 0 {
		t.Fatalf("the relay dialed %v for a refused destination", got)
	}

	if err := relay.svc.AddDestination(ctx, d); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the client to get the list", 10*time.Second, func() bool {
		ds, ok := client.svc.client.RelayDestinations()
		return ok && slices.Contains(ds, d)
	})
	if err := roundTrip(t, client, d, testDest, srv.pool); err != nil {
		t.Fatalf("egress round trip: %v", err)
	}
	if got := dialed(); !slices.Equal(got, []string{"api.example.com:443"}) {
		t.Fatalf("dialed %v", got)
	}

	// The ClientHello names another host behind the allowed one.
	if err := roundTrip(t, client, d, "other.example.com", nil); err == nil {
		t.Fatal("a ClientHello for another host went through")
	}
	if got := dialed(); len(got) != 1 {
		t.Fatalf("the relay dialed for a mismatched SNI: %v", got)
	}

	// Counted on the relay, by the service the stream named.
	peers, _ := relay.svc.Peers(ctx)
	tr := relay.svc.relay.PeerTraffic(peers[0].Peer.ID)
	if len(tr) != 2 || tr[0].Dest != "refused" || tr[0].Refused != 2 ||
		tr[1].Service != 7 || tr[1].Conns != 1 || tr[1].Up == 0 || tr[1].Down == 0 || tr[1].Refused != 0 {
		t.Fatalf("relay traffic = %+v, want aggregate refusals and one admitted pair", tr)
	}

	// Removed from the list: new streams are refused at once.
	if err := relay.svc.RemoveDestination(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := roundTrip(t, client, d, testDest, srv.pool); err == nil {
		t.Fatal("a removed destination went through")
	}
	eventually(t, "the client to drop the destination", 10*time.Second, func() bool {
		ds, _ := client.svc.client.RelayDestinations()
		return !slices.Contains(ds, d)
	})
}

// The client's manifest reaches the relay on connect and on change.
func TestManifestReachesTheRelay(t *testing.T) {
	relay, client, _ := pairedPair(t)
	client.svc.client.SetManifest([]ManifestService{{ID: 3, Path: "bots/prod/notifier", Destinations: []string{"api.telegram.org:443"}}})
	peers, _ := relay.svc.Peers(context.Background())
	id := peers[0].Peer.ID
	eventually(t, "the manifest", 10*time.Second, func() bool {
		s, ok := relay.svc.relay.Session(id)
		return ok && len(s.Services) == 1 && s.Services[0].Path == "bots/prod/notifier"
	})
}

// The relay dials destinations through netguard with private egress
// refused: a name that resolves to a loopback or private address is not
// reached.
func TestRelayDialRefusesPrivate(t *testing.T) {
	r := newRelay(context.Background(), nil, "test")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, addr := range []string{"127.0.0.1:443", "10.1.2.3:443", "169.254.169.254:443"} {
		_, err := r.dial(ctx, "tcp", addr)
		if !errors.Is(err, netguard.ErrBlocked) || dialCategory(err) != "blocked" {
			t.Fatalf("dial %s: %v", addr, err)
		}
	}
}

// A client that did not say it speaks egress (the link core release) gets no
// destination list in the relay's hello, nor lists later: its control line
// stays what that release reads.
func TestRelayHelloWithoutEgress(t *testing.T) {
	relay, client, _ := pairedPair(t)
	ctx := context.Background()
	if err := relay.svc.AddDestination(ctx, Destination{testDest, 443}); err != nil {
		t.Fatal(err)
	}
	// The client's own session holds the peer: forget it so the raw one is
	// admitted.
	client.svc.Close()
	eventually(t, "the session to end", 10*time.Second, func() bool { return connectedPeers(t, relay) == 0 })
	mux := clientMux(t, client)
	ctl, err := mux.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteHeader(ctl, StreamControl, helloHeader{Proto: ProtoVersion}); err != nil {
		t.Fatal(err)
	}
	br := newMessageReader(ctl)
	_ = ctl.SetReadDeadline(time.Now().Add(10 * time.Second))
	m, err := readMessage(br)
	if err != nil || m.Type != "hello" || len(m.Destinations) != 0 {
		t.Fatalf("hello %+v %v, want no destinations", m, err)
	}
	// A change of the list later sends it nothing either.
	if err := relay.svc.AddDestination(ctx, Destination{"other.example.com", 443}); err != nil {
		t.Fatal(err)
	}
	_ = ctl.SetReadDeadline(time.Now().Add(2 * time.Second))
	if m, err := readMessage(br); !errors.Is(err, yamux.ErrTimeout) {
		t.Fatalf("a client without egress should time out reading, got %+v: %v", m, err)
	}
	if !pingWithin(mux, time.Second) {
		t.Fatal("a destination update ended the old client's session")
	}
}

// The row lock holds a real connection after it joins the registry and
// before the server records the connection and writes its hello.
func TestRelayHelloPrecedesListsDuringRegistration(t *testing.T) {
	relay, client, _ := pairedPair(t)
	ctx := t.Context()
	pool := relay.svc.store.pool
	client.svc.Close()
	eventually(t, "the first session to end", 5*time.Second, func() bool { return connectedPeers(t, relay) == 0 })
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(ctx, "SELECT id FROM link_peers FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	mux := clientMux(t, client)
	ctl, err := mux.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteHeader(ctl, StreamControl, helloHeader{Proto: ProtoVersion, Egress: true}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the new session to register", 5*time.Second, func() bool { return connectedPeers(t, relay) == 1 })
	d := Destination{testDest, 443}
	if err := relay.svc.AddDestination(ctx, d); err != nil {
		t.Fatal(err)
	}
	br := newMessageReader(ctl)
	_ = ctl.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if got, err := readMessage(br); !errors.Is(err, yamux.ErrTimeout) {
		t.Fatalf("control message before hello: %+v, %v", got, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	_ = ctl.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := readMessage(br)
	if err != nil || got.Type != "hello" || !slices.Equal(got.Destinations, []Destination{d}) {
		t.Fatalf("first message = %+v, %v; want hello with latest destinations", got, err)
	}
}

func TestRelayListDeliveryRecoversAfterDatabaseReadTimeout(t *testing.T) {
	relay, client, _ := pairedPair(t)
	ctx := t.Context()
	pool := relay.svc.store.pool
	d := Destination{testDest, 443}
	if _, err := relay.svc.store.addDestination(ctx, d); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(ctx, "LOCK TABLE link_destinations IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	relay.svc.relay.listsChanged()
	waitForAdmissionQuery(t, pool, "ListLinkDestinations")
	// Wait for the blocked read itself to disappear. Releasing the lock
	// earlier would merely let the first attempt succeed.
	eventually(t, "the blocked destination-list read to time out", 8*time.Second, func() bool {
		var blocked bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '-- name: ListLinkDestinations %')`).Scan(&blocked)
		return err == nil && !blocked
	})
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	client.svc.client.mu.Lock()
	original := client.svc.client.cur
	client.svc.client.mu.Unlock()
	eventually(t, "the same session to receive the latest list without another change", 10*time.Second, func() bool {
		ds, ok := client.svc.client.RelayDestinations()
		client.svc.client.mu.Lock()
		same := client.svc.client.cur == original
		client.svc.client.mu.Unlock()
		return same && ok && slices.Equal(ds, []Destination{d})
	})
}

// Only the transaction result is controlled. The list and the client session
// are real, and no transport interruption is simulated.
func TestRelayReconcilesUncertainDestinationCommit(t *testing.T) {
	type fixtureKey struct{}
	type result struct {
		commit bool
		cancel context.CancelFunc
	}
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	relay := startInstall(t, pool, freePort(t), func(s *Service) {
		s.store.beginTx = func(ctx context.Context) (pgx.Tx, error) {
			tx, err := pool.Begin(ctx)
			if r, ok := ctx.Value(fixtureKey{}).(result); ok && err == nil {
				return uncertainListTx{Tx: tx, committed: r.commit, cancel: r.cancel}, nil
			}
			return tx, err
		}
	})
	if err := relay.svc.SetRelay(ctx, testLinkHost); err != nil {
		t.Fatal(err)
	}
	old := Destination{"old.example.test", 443}
	if err := relay.svc.SetDestinations(ctx, []Destination{old}); err != nil {
		t.Fatal(err)
	}
	gw := startGateway(t, relay)
	client := newInstall(t, freePort(t))
	if err := client.svc.SetClient(ctx); err != nil {
		t.Fatal(err)
	}
	code, err := relay.svc.CreatePairingCode(ctx, "fixture-client", gw.ln.Addr().String())
	if err != nil {
		t.Fatal("could not issue fixture code")
	}
	if err := client.svc.Pair(ctx, code); err != nil {
		t.Fatal("fixture pairing failed")
	}
	client.svc.Close()
	eventually(t, "the first session to end", 5*time.Second, func() bool { return connectedPeers(t, relay) == 0 })
	mux := clientMux(t, client)
	ctl, err := mux.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteHeader(ctl, StreamControl, helloHeader{Proto: ProtoVersion, Egress: true}); err != nil {
		t.Fatal(err)
	}
	br := newMessageReader(ctl)
	readList := func(kind string, want Destination) {
		t.Helper()
		_ = ctl.SetReadDeadline(time.Now().Add(5 * time.Second))
		m, err := readMessage(br)
		if err != nil || m.Type != kind || !slices.Equal(m.Destinations, []Destination{want}) {
			t.Fatalf("want %s with the confirmed list, got type %q, error %v", kind, m.Type, err)
		}
	}
	readList("hello", old)
	next := Destination{"next.example.test", 443}
	uncertainEdit := func(commit bool) {
		t.Helper()
		request, cancel := context.WithCancel(ctx)
		defer cancel()
		request = context.WithValue(request, fixtureKey{}, result{commit, cancel})
		if err := relay.svc.SetDestinations(request, []Destination{next}); !errors.Is(err, context.Canceled) {
			t.Fatalf("uncertain commit must still return the database failure: %v", err)
		}
	}
	uncertainEdit(false)
	_ = ctl.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	if _, err := readMessage(br); !errors.Is(err, yamux.ErrTimeout) {
		t.Fatalf("an actual rollback published a list or ended the session: %v", err)
	}
	uncertainEdit(true)
	readList("lists", next)
	if err := relay.svc.SetDestinations(ctx, []Destination{next}); err != nil {
		t.Fatal(err)
	}
	_ = ctl.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	if _, err := readMessage(br); !errors.Is(err, yamux.ErrTimeout) {
		t.Fatalf("a no-op published a list or ended the session: %v", err)
	}
}

type uncertainListTx struct {
	pgx.Tx
	committed bool
	cancel    context.CancelFunc
}

func (tx uncertainListTx) Commit(ctx context.Context) error {
	var err error
	if tx.committed {
		err = tx.Tx.Commit(ctx)
	} else {
		err = tx.Tx.Rollback(ctx)
	}
	if err != nil {
		return err
	}
	tx.cancel()
	return ctx.Err()
}
