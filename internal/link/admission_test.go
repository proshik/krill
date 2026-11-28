package link

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/testutil"
)

func waitForAdmissionQuery(t *testing.T, pool *pgxpool.Pool, comment string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		var blocked bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE $1)`, "-- name: "+comment+" %").Scan(&blocked)
		if err == nil && blocked {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("PostgreSQL did not observe a blocked %s", comment)
}

func lockAdmissionTable(t *testing.T, pool *pgxpool.Pool, statement string) pgx.Tx {
	t.Helper()
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(t.Context(), statement); err != nil {
		t.Fatal(err)
	}
	return tx
}

func TestRelayAdmissionEndsWhenItsOwnerCloses(t *testing.T) {
	for _, which := range []string{"stream", "session", "service", "deadline"} {
		t.Run(which, func(t *testing.T) {
			pool := testutil.NewTestDB(t)
			lockAdmissionTable(t, pool, "LOCK TABLE link_destinations IN ACCESS EXCLUSIVE MODE")
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			r := newRelay(ctx, NewStore(pool), "test")
			a, b := net.Pipe()
			relay, err := yamux.Server(a, muxConfig())
			if err != nil {
				t.Fatal(err)
			}
			client, err := yamux.Client(b, muxConfig())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = relay.Close(); _ = client.Close() })
			out, err := client.OpenStream()
			if err != nil {
				t.Fatal(err)
			}
			in, err := relay.AcceptStream()
			if err != nil {
				t.Fatal(err)
			}
			hdr, _ := json.Marshal(egressHeader{Host: tg.Host, Port: tg.Port, Service: 1})
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer in.Close()
				r.serveEgress(ctx, in, hdr, &relaySession{mux: relay, peerID: 1})
			}()
			// The DB call is definitely in flight before the close (not just absent).
			waitForAdmissionQuery(t, pool, "LinkDestinationAllowed")
			limit := time.Second
			switch which {
			case "stream":
				_ = out.Close()
			case "session":
				_ = client.Close()
			case "service":
				cancel()
			case "deadline":
				limit = 7 * time.Second
			}
			select {
			case <-done:
			case <-time.After(limit):
				cancel()
				<-done
				t.Fatalf("admission outlived %s by more than %v", which, limit)
			}
		})
	}
}

func TestEgressServeConnBoundsAdmission(t *testing.T) {
	pool := testutil.NewTestDB(t)
	tx := lockAdmissionTable(t, pool, "LOCK TABLE app_link_destinations IN ACCESS EXCLUSIVE MODE")
	e := egressWithNets(&fakeNets{nets: []docker.PrefixNetwork{
		appNet(1, nil, docker.NetworkTask{Service: SidecarService, IP: "10.0.7.2"},
			docker.NetworkTask{Service: "krill-1", IP: "10.0.7.5"}),
	}})
	e.svc = NewService(pool, nil, Config{})
	t.Cleanup(e.svc.Close)
	e.store = e.svc.store
	e.streams = map[int64]int{}
	old := maxAppStreams
	maxAppStreams = 1
	t.Cleanup(func() { maxAppStreams = old })
	hdr := ProxyHeader{Src: netip.MustParseAddrPort("10.0.7.5:34567"), Dst: netip.MustParseAddrPort("10.0.7.2:443")}
	hello := clientHello(t, tg.Host)
	connect := func() <-chan struct{} {
		t.Helper()
		c, s := net.Pipe()
		t.Cleanup(func() { _ = c.Close(); _ = s.Close() })
		done := make(chan struct{})
		go func() { defer close(done); e.serveConn(s, hdr, func() {}) }()
		_ = c.SetWriteDeadline(time.Now().Add(time.Second))
		if _, err := c.Write(hello); err != nil {
			t.Fatal(err)
		}
		return done
	}
	admitted := connect()
	waitForAdmissionQuery(t, pool, "LinkEgressDecision")
	select {
	case <-connect():
	case <-time.After(time.Second):
		t.Fatal("connection over the bound waited for the blocked database query")
	}
	select {
	case <-admitted:
	case <-time.After(7 * time.Second):
		t.Fatal("admitted connection's database deadline did not release the handler")
	}
	e.mu.Lock()
	inUse := e.total
	e.mu.Unlock()
	if inUse != 0 {
		t.Fatalf("stream slots not released after timeout: %d", inUse)
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-connect():
	case <-time.After(time.Second):
		t.Fatal("the next connection did not finish its admission")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.total != 0 || len(e.streams) != 0 {
		t.Fatalf("stream slots not released on completion: total %d, apps %v", e.total, e.streams)
	}
}
