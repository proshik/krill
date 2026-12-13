package link

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/secret"
	guard "github.com/proshik/krill/internal/traefik/ingressguard"
)

func requireHelperOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func helperTestGateway(t *testing.T) (KeyPair, tls.Certificate) {
	return helperTestGatewayAt(t, time.Now())
}

func helperTestGatewayAt(t *testing.T, now time.Time) (KeyPair, tls.Certificate) {
	t.Helper()
	ca, err := NewCA(now)
	requireHelperOK(t, err)
	key, csr, err := NewCSR()
	requireHelperOK(t, err)
	req, err := parseCSR(csr)
	requireHelperOK(t, err)
	cert, _, err := issuePeer(ca, req, "fixture gateway", now)
	requireHelperOK(t, err)
	pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
	requireHelperOK(t, err)
	return KeyPair{CertPEM: cert, KeyPEM: key}, pair
}

func TestIngressHelperClosesBothLegs(t *testing.T) {
	for _, expire := range []bool{false, true} {
		name := "revoke"
		if expire {
			name = "deadline"
		}
		t.Run(name, func(t *testing.T) {
			secret.Init("synthetic ingress test key")
			t.Cleanup(func() { secret.Init("") })
			gateway, gatewayPair := helperTestGateway(t)
			authority, err := NewIngressHelperAuthority(gateway.CertPEM)
			requireHelperOK(t, err)
			epoch := newHelperEpoch()
			key, csr, err := NewCSR()
			requireHelperOK(t, err)
			leaf, err := authority.issue(epoch, csr, time.Now())
			requireHelperOK(t, err)
			tlsConfig, err := helperServerTLS(epoch, key, leaf, gateway.CertPEM)
			requireHelperOK(t, err)
			roots := x509.NewCertPool()
			if !roots.AppendCertsFromPEM([]byte(authority.RootCA())) {
				t.Fatal("missing helper CA")
			}
			backend, err := net.Listen("tcp4", "127.0.0.1:0")
			requireHelperOK(t, err)
			t.Cleanup(func() { _ = backend.Close() })
			peers := make(chan net.Conn, 4)
			go func() {
				for {
					conn, err := backend.Accept()
					if err != nil {
						return
					}
					_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
					b := []byte{0}
					if _, err := io.ReadFull(conn, b); err != nil {
						_ = conn.Close()
						continue
					}
					_, _ = conn.Write(b)
					peers <- conn
				}
			}()
			var now atomic.Int64
			gate := newHelperGate(t.Context(), func() (time.Duration, error) { return time.Duration(now.Load()), nil },
				"127.0.0.1:0", backend.Addr().String(), tlsConfig)
			t.Cleanup(gate.retire)
			if gate.address() != "" {
				t.Fatal("ungranted helper started a listener")
			}
			ticket, err := gate.challenge()
			requireHelperOK(t, err)
			if err := gate.grant("wrong challenge", nil); err == nil {
				t.Fatal("wrong challenge opened the helper")
			}
			requireHelperOK(t, gate.grant(ticket, nil))
			if err := gate.grant(ticket, nil); err == nil {
				t.Fatal("duplicate grant renewed the helper")
			}
			clientTLS := &tls.Config{RootCAs: roots, ServerName: helperServerName(epoch), MinVersion: tls.VersionTLS13}
			open := func(config *tls.Config) net.Conn {
				t.Helper()
				conn, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp4", gate.address(), config)
				if err != nil {
					return nil
				}
				t.Cleanup(func() { _ = conn.Close() })
				requireHelperOK(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
				return conn
			}
			if conn := open(clientTLS); conn != nil {
				_, _ = conn.Write([]byte{'x'})
				if _, err := conn.Read(make([]byte, 1)); err == nil {
					t.Fatal("a client without the gateway key reached the app")
				}
			}
			clientTLS.Certificates = []tls.Certificate{gatewayPair}
			var connections []net.Conn
			for i := range 2 {
				conn := open(clientTLS)
				if conn == nil {
					t.Fatal("verified gateway could not connect")
				}
				_, err := conn.Write([]byte{byte(i + 1)})
				requireHelperOK(t, err)
				b := []byte{0}
				_, err = io.ReadFull(conn, b)
				requireHelperOK(t, err)
				if b[0] != byte(i+1) {
					t.Fatal("wrong loopback response")
				}
				select {
				case peer := <-peers:
					connections = append(connections, conn, peer)
				case <-time.After(time.Second):
					t.Fatal("app did not receive authenticated traffic")
				}
			}
			late, err := gate.challenge()
			requireHelperOK(t, err)
			if expire {
				go gate.watch()
				now.Store(int64(ingressHelperLease))
			} else {
				gate.retire()
			}
			select {
			case <-gate.done:
			case <-time.After(time.Second):
				t.Fatal("helper did not quiesce without another request")
			}
			for i, c := range connections {
				_, err := c.Read(make([]byte, 1))
				if err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("peer %d was not actively closed: %v", i, err)
				}
				_ = c.Close()
			}
			if err := gate.grant(late, nil); err == nil || gate.address() != "" {
				t.Fatal("late grant reopened a terminal helper")
			}
		})
	}
}

func (g *helperGate) address() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.terminal || g.ln == nil {
		return ""
	}
	return g.ln.Addr().String()
}

type helperTestAttach struct{ net.Conn }

func (a helperTestAttach) ID() string                          { return "fixture" }
func (a helperTestAttach) Recheck(ctx context.Context) error   { return ctx.Err() }
func (a helperTestAttach) Remove(context.Context) error        { return a.Close() }
func (a helperTestAttach) StopAndRemove(context.Context) error { return a.Close() }

func TestIngressHelperRenewsTLSWithoutReplacingTheListener(t *testing.T) {
	secret.Init("synthetic ingress test key")
	t.Cleanup(func() { secret.Init("") })
	gateway, gatewayPair := helperTestGateway(t)
	authority, err := NewIngressHelperAuthority(gateway.CertPEM)
	requireHelperOK(t, err)
	epoch := newHelperEpoch()
	key, csr, err := NewCSR()
	requireHelperOK(t, err)
	now := time.Now()
	makeLeaf := func(at time.Time) *tls.Config {
		t.Helper()
		leaf, err := authority.issue(epoch, csr, at)
		requireHelperOK(t, err)
		cfg, err := helperServerTLS(epoch, key, leaf, gateway.CertPEM)
		requireHelperOK(t, err)
		return cfg
	}
	issued := now.Add(-20 * time.Hour)
	initial := makeLeaf(issued)
	backend, err := net.Listen("tcp4", "127.0.0.1:0")
	requireHelperOK(t, err)
	defer backend.Close()
	go func() {
		for {
			c, err := backend.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	g := newHelperGate(t.Context(), func() (time.Duration, error) { return time.Second, nil }, "127.0.0.1:0", backend.Addr().String(), initial)
	defer g.retire()
	ticket, err := g.challenge()
	requireHelperOK(t, err)
	requireHelperOK(t, g.grant(ticket, nil))
	addr := g.address()
	root := x509.NewCertPool()
	if !root.AppendCertsFromPEM([]byte(authority.RootCA())) {
		t.Fatal("missing helper CA")
	}
	handshake := func(at time.Time) (*x509.Certificate, error) {
		c, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp4", addr, &tls.Config{RootCAs: root,
			Certificates: []tls.Certificate{gatewayPair}, ServerName: helperServerName(epoch), Time: func() time.Time { return at }})
		if err != nil {
			return nil, err
		}
		defer c.Close()
		return c.ConnectionState().PeerCertificates[0], nil
	}
	_, err = handshake(now)
	requireHelperOK(t, err)
	if _, err := handshake(now.Add(5 * time.Hour)); err == nil {
		t.Fatal("expired leaf still accepted")
	}
	controller, helper := net.Pipe()
	defer controller.Close()
	defer helper.Close()
	boot := newHelperEpoch()
	result := make(chan error, 1)
	go func() {
		scan, send := helperScanner(helper), json.NewEncoder(helper).Encode
		for range 2 {
			m, err := readHelperMessage(scan)
			if err == nil {
				var reply helperMessage
				reply, err = g.control(helperMessage{Boot: boot, Epoch: epoch, Gateway: gateway.CertPEM}, key, m)
				if err == nil {
					err = send(reply)
				}
			}
			if err != nil {
				result <- err
				return
			}
		}
		result <- nil
	}()
	h := &IngressHelper{authority: authority, authorize: func(context.Context, docker.IngressTask) error { return nil },
		attach: helperTestAttach{controller}, scan: helperScanner(controller), boot: boot, epoch: epoch, csr: csr,
		issued: issued, deadline: now.Add(ingressHelperLease)}
	requireHelperOK(t, h.Renew(t.Context()))
	requireHelperOK(t, <-result)
	leaf, err := handshake(now.Add(5 * time.Hour))
	requireHelperOK(t, err)
	if g.address() != addr || leaf.Equal(initial.Certificates[0].Leaf) || !leaf.NotAfter.After(initial.Certificates[0].Leaf.NotAfter) {
		t.Fatal("rotation did not serve the new leaf at the same listener")
	}
}

func TestIngressHelperProbeSurvivesFullApplicationQuota(t *testing.T) {
	secret.Init("disposable quota fixture")
	t.Cleanup(func() { secret.Init("") })
	gateway, client := helperTestGateway(t)
	authority, err := NewIngressHelperAuthority(gateway.CertPEM)
	requireHelperOK(t, err)
	key, csr, err := NewCSR()
	requireHelperOK(t, err)
	epoch := newHelperEpoch()
	leaf, err := authority.issue(epoch, csr, time.Now())
	requireHelperOK(t, err)
	cfg, err := helperServerTLS(epoch, key, leaf, gateway.CertPEM)
	requireHelperOK(t, err)
	app, err := net.Listen("tcp", "127.0.0.1:0")
	requireHelperOK(t, err)
	defer app.Close()
	go func() {
		for {
			c, err := app.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	g := newHelperGate(t.Context(), func() (time.Duration, error) { return time.Second, nil }, "127.0.0.1:0", app.Addr().String(), cfg)
	defer g.retire()
	ticket, err := g.challenge()
	requireHelperOK(t, err)
	requireHelperOK(t, g.grant(ticket, nil))
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(authority.RootCA())) {
		t.Fatal("missing helper CA")
	}
	dial := func(protocol string) *tls.Conn {
		t.Helper()
		c, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", g.address(), &tls.Config{RootCAs: roots,
			ServerName: helperServerName(epoch), Certificates: []tls.Certificate{client}, NextProtos: []string{protocol}})
		requireHelperOK(t, err)
		requireHelperOK(t, c.SetDeadline(time.Now().Add(time.Second)))
		return c
	}
	echo := func(c net.Conn) error {
		if _, err := c.Write([]byte("a")); err != nil {
			return err
		}
		var response [1]byte
		_, err := io.ReadFull(c, response[:])
		if err == nil && response[0] != 'a' {
			return errors.New("unexpected backend response")
		}
		return err
	}
	held := dial("http/1.1")
	defer held.Close()
	requireHelperOK(t, echo(held))
	g.mu.Lock()
	g.apps = 256
	g.mu.Unlock()
	refused := dial("http/1.1")
	defer refused.Close()
	if err := echo(refused); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("normal quota did not promptly refuse new application traffic: %v", err)
	}
	probe := dial(guard.BackendProbeALPN)
	defer probe.Close()
	requireHelperOK(t, echo(probe))
	requireHelperOK(t, echo(held))
}

func TestIngressHelperGatewayCredentialPinChangeRejectsOldAndExpired(t *testing.T) {
	secret.Init("disposable gateway credential fixture")
	t.Cleanup(func() { secret.Init("") })
	old, oldPair := helperTestGateway(t)
	next, nextPair := helperTestGateway(t)
	expired, expiredPair := helperTestGatewayAt(t, time.Now().AddDate(-3, 0, 0))
	authority, err := NewIngressHelperAuthority(next.CertPEM)
	requireHelperOK(t, err)
	epoch := newHelperEpoch()
	key, csr, err := NewCSR()
	requireHelperOK(t, err)
	leaf, err := authority.issue(epoch, csr, time.Now())
	requireHelperOK(t, err)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(authority.RootCA())) {
		t.Fatal("missing helper CA")
	}
	for _, tt := range []struct {
		name, pinned string
		sent         tls.Certificate
		want         bool
	}{
		{"previous epoch", old.CertPEM, oldPair, true},
		{"replacement epoch", next.CertPEM, nextPair, true},
		{"previous credential rejected after change", next.CertPEM, oldPair, false},
		{"expired credential rejected even when pinned", expired.CertPEM, expiredPair, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := helperServerTLS(epoch, key, leaf, tt.pinned)
			requireHelperOK(t, err)
			a, b := net.Pipe()
			defer a.Close()
			defer b.Close()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- tls.Server(a, cfg).HandshakeContext(ctx) }()
			clientErr := tls.Client(b, &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots,
				ServerName: helperServerName(epoch), Certificates: []tls.Certificate{tt.sent}}).HandshakeContext(ctx)
			serverErr := <-done
			if (serverErr == nil && clientErr == nil) != tt.want || (!tt.want && serverErr == nil) {
				t.Fatalf("gateway authorization: client=%v server=%v want=%t", clientErr, serverErr, tt.want)
			}
		})
	}
}

func TestIngressHelperGatewayOverlapDoesNotExtend(t *testing.T) {
	old, _ := helperTestGateway(t)
	next, _ := helperTestGateway(t)
	other, _ := helperTestGateway(t)
	first, err := ParseCert(old.CertPEM)
	requireHelperOK(t, err)
	second, err := ParseCert(next.CertPEM)
	requireHelperOK(t, err)
	third, err := ParseCert(other.CertPEM)
	requireHelperOK(t, err)
	g := &helperGate{gateway: first}
	deadline := time.Now().Add(20 * time.Second).UnixNano()
	stage := helperMessage{Rotation: "stage", Gateway: next.CertPEM, Until: deadline}
	requireHelperOK(t, g.changeGatewayLocked(stage, time.Second))
	until := g.overlapUntil
	requireHelperOK(t, g.changeGatewayLocked(stage, 2*time.Second))
	if g.overlapUntil != until || !g.acceptGatewayLocked(first, 2*time.Second) || !g.acceptGatewayLocked(second, 2*time.Second) || g.acceptGatewayLocked(third, 2*time.Second) {
		t.Fatal("overlap was extended or did not enforce the two exact pins")
	}
	if g.acceptGatewayLocked(first, until) || g.acceptGatewayLocked(second, until) {
		t.Fatal("incomplete overlap did not fail closed at deadline")
	}
	requireHelperOK(t, g.changeGatewayLocked(helperMessage{Rotation: "finalize", Gateway: next.CertPEM, Until: deadline}, 2*time.Second))
	if g.acceptGatewayLocked(first, 2*time.Second) || !g.acceptGatewayLocked(second, 2*time.Second) {
		t.Fatal("old pin not revoked after finalize")
	}
}

func TestIngressHelperGrantIsAnchoredToChallenge(t *testing.T) {
	var now atomic.Int64
	gate := newHelperGate(t.Context(), func() (time.Duration, error) { return time.Duration(now.Load()), nil }, "127.0.0.1:0", "127.0.0.1:1", nil)
	t.Cleanup(gate.retire)
	ticket, err := gate.challenge()
	requireHelperOK(t, err)
	now.Store(int64(ingressHelperLease))
	if err := gate.grant(ticket, nil); err == nil || gate.address() != "" {
		t.Fatal("late first reply created a new lease from its arrival")
	}
}
