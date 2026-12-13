package link

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/proshik/krill/internal/docker"
	guard "github.com/proshik/krill/internal/traefik/ingressguard"
)

const (
	ingressHelperLease           = 10 * time.Second
	IngressGatewayHandshakeLimit = 3 * time.Second
)

var errHelperDenied = errors.New("ingress helper admission denied")

type helperMessage struct {
	Type, Boot, Epoch, Ticket, CSR, Leaf, Gateway string
	IP                                            netip.Addr
	Port                                          uint16
	Rotation                                      string `json:",omitempty"`
	Until                                         int64  `json:",omitempty"`
}

func helperScanner(r io.Reader) *bufio.Scanner {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 4096), 32*1024)
	return s
}

func readHelperMessage(s *bufio.Scanner) (helperMessage, error) {
	var m helperMessage
	if !s.Scan() {
		if s.Err() != nil {
			return m, errors.New("read ingress helper control stream")
		}
		return m, io.EOF
	}
	if json.Unmarshal(s.Bytes(), &m) != nil {
		return m, errors.New("invalid ingress helper control message")
	}
	return m, nil
}

func newHelperEpoch() string { return strings.ToLower(rand.Text()) }

func helperServerName(epoch string) string { return "helper-" + epoch + ".ingress.invalid" }

func validHelperEpoch(epoch string) bool {
	return len(epoch) >= 26 && len(epoch) <= 48 && strings.Trim(epoch, "abcdefghijklmnopqrstuvwxyz234567") == ""
}

func helperServerTLS(epoch, key, cert, gateway string) (*tls.Config, error) {
	pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
	if err != nil || len(pair.Leaf.DNSNames) != 1 || pair.Leaf.DNSNames[0] != helperServerName(epoch) {
		return nil, errors.New("invalid ingress helper leaf")
	}
	client, err := ParseCert(gateway)
	if err != nil || client.IsCA {
		return nil, errors.New("invalid ingress gateway leaf")
	}
	clients := x509.NewCertPool()
	clients.AddCert(client)
	return &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}, NextProtos: []string{guard.BackendProbeALPN, "http/1.1"},
		SessionTicketsDisabled: true, ClientAuth: tls.RequireAnyClientCert,
		VerifyConnection: func(cs tls.ConnectionState) error {
			leaf := cs.PeerCertificates[0]
			if !bytes.Equal(leaf.Raw, client.Raw) {
				return errHelperDenied
			}
			_, err := leaf.Verify(x509.VerifyOptions{Roots: clients, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
			return err
		},
	}, nil
}

// RunIngressHelper serves only the immutable loopback binding supplied over the
// owning Docker attach. The TLS private key never leaves this process.
func RunIngressHelper(ctx context.Context, input io.ReadCloser, output io.Writer) error {
	if _, err := ingressBootElapsed(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = input.Close() })
	defer stop()
	boot := newHelperEpoch()
	key, csr, err := NewCSR()
	if err != nil {
		return err
	}
	scan, send := helperScanner(input), json.NewEncoder(output).Encode
	if err := send(helperMessage{Type: "hello", Boot: boot, CSR: csr}); err != nil {
		return err
	}
	init, err := readHelperMessage(scan)
	if err != nil {
		return err
	}
	if init.Type != "init" || init.Boot != boot || !validHelperEpoch(init.Epoch) || !init.IP.Is4() || !init.IP.IsPrivate() || init.Port == 0 || init.Port == docker.IngressHelperPort {
		return errHelperDenied
	}
	tlsConfig, err := helperServerTLS(init.Epoch, key, init.Leaf, init.Gateway)
	if err != nil {
		return err
	}
	gate := newHelperGate(ctx, ingressBootElapsed, netip.AddrPortFrom(init.IP, docker.IngressHelperPort).String(),
		net.JoinHostPort("127.0.0.1", strconv.Itoa(int(init.Port))), tlsConfig)
	gate.gateway, _ = ParseCert(init.Gateway)
	tlsConfig.VerifyConnection = gate.verifyGateway
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		defer input.Close()
		gate.watch()
	}()
	defer func() { gate.retire(); <-watched }()
	for {
		m, err := readHelperMessage(scan)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		reply, err := gate.control(init, key, m)
		if err != nil {
			return err
		}
		if err := send(reply); err != nil {
			return err
		}
	}
}

func (g *helperGate) control(init helperMessage, key string, m helperMessage) (helperMessage, error) {
	reply := helperMessage{Type: "denied", Boot: init.Boot, Epoch: init.Epoch}
	if m.Boot != init.Boot || m.Epoch != init.Epoch {
		return reply, nil
	}
	switch m.Type {
	case "status":
		if g.ready() {
			reply.Type = "ready"
		}
	case "challenge":
		if ticket, err := g.challenge(); err == nil {
			reply.Type, reply.Ticket = "challenge", ticket
		}
	case "grant":
		var replacement *tls.Config
		if m.Leaf != "" {
			var err error
			replacement, err = helperServerTLS(init.Epoch, key, m.Leaf, init.Gateway)
			if err != nil {
				return reply, err
			}
			replacement.VerifyConnection = g.verifyGateway
		}
		if g.grantWithGateway(m.Ticket, replacement, m) == nil {
			reply.Type, reply.Ticket = "ready", m.Ticket
		}
	case "revoke":
		g.retire()
		reply.Type = "retired"
	}
	return reply, nil
}

type helperGate struct {
	ctx      context.Context
	cancel   context.CancelFunc
	clock    func() (time.Duration, error)
	bind     string
	upstream string
	tls      *tls.Config
	done     chan struct{}

	mu                       sync.Mutex
	terminal                 bool
	pending                  string
	issued                   time.Duration
	deadline                 time.Duration
	ln                       net.Listener
	sockets                  map[net.Conn]struct{}
	handshakes, apps, probes int
	work                     sync.WaitGroup
	gateway, nextGateway     *x509.Certificate
	overlapUntil             time.Duration
	rotationDeadline         int64
}

func newHelperGate(ctx context.Context, clock func() (time.Duration, error), bind, upstream string, cfg *tls.Config) *helperGate {
	ctx, cancel := context.WithCancel(ctx)
	return &helperGate{ctx: ctx, cancel: cancel, clock: clock, bind: bind, upstream: upstream, tls: cfg,
		sockets: make(map[net.Conn]struct{}), done: make(chan struct{})}
}

func (g *helperGate) validLocked(now time.Duration) bool {
	return !g.terminal && g.ctx.Err() == nil && (g.ln == nil || now < g.deadline)
}

func (g *helperGate) challenge() (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now, err := g.clock()
	if err != nil || !g.validLocked(now) {
		return "", errHelperDenied
	}
	g.pending, g.issued = rand.Text(), now
	return g.pending, nil
}

const IngressGatewayOverlap = 30 * time.Second

func (g *helperGate) acceptGatewayLocked(leaf *x509.Certificate, now time.Duration) bool {
	if leaf == nil || g.nextGateway != nil && (now >= g.overlapUntil || time.Now().UnixNano() >= g.rotationDeadline) {
		return false
	}
	for _, pin := range []*x509.Certificate{g.gateway, g.nextGateway} {
		if pin == nil || !bytes.Equal(pin.Raw, leaf.Raw) {
			continue
		}
		roots := x509.NewCertPool()
		roots.AddCert(pin)
		_, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
		return err == nil
	}
	return false
}

func (g *helperGate) verifyGateway(cs tls.ConnectionState) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	now, err := g.clock()
	if err != nil || len(cs.PeerCertificates) == 0 || !g.acceptGatewayLocked(cs.PeerCertificates[0], now) {
		return errHelperDenied
	}
	return nil
}

func (g *helperGate) changeGatewayLocked(m helperMessage, now time.Duration) error {
	if m.Rotation == "" && m.Gateway == "" && m.Until == 0 {
		return nil
	}
	leaf, err := ParseCert(m.Gateway)
	remaining := time.Until(time.Unix(0, m.Until))
	if err != nil || leaf.IsCA || g.gateway == nil || remaining <= 0 || remaining > IngressGatewayOverlap {
		return errHelperDenied
	}
	switch m.Rotation {
	case "stage":
		if g.nextGateway != nil {
			if bytes.Equal(g.nextGateway.Raw, leaf.Raw) && g.rotationDeadline == m.Until && now < g.overlapUntil {
				return nil
			}
			return errHelperDenied
		}
		if bytes.Equal(g.gateway.Raw, leaf.Raw) || m.Until <= g.rotationDeadline {
			return errHelperDenied
		}
		roots := x509.NewCertPool()
		roots.AddCert(leaf)
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
			return errHelperDenied
		}
		g.nextGateway, g.overlapUntil, g.rotationDeadline = leaf, now+remaining, m.Until
	case "finalize":
		if g.nextGateway == nil && bytes.Equal(g.gateway.Raw, leaf.Raw) && g.rotationDeadline == m.Until {
			return nil
		}
		if g.nextGateway == nil || !bytes.Equal(g.nextGateway.Raw, leaf.Raw) || g.rotationDeadline != m.Until || now >= g.overlapUntil {
			return errHelperDenied
		}
		g.gateway, g.nextGateway = g.nextGateway, nil
	default:
		return errHelperDenied
	}
	return nil
}

func (g *helperGate) grant(ticket string, replacement *tls.Config) error {
	return g.grantWithGateway(ticket, replacement, helperMessage{})
}

func (g *helperGate) grantWithGateway(ticket string, replacement *tls.Config, m helperMessage) error {
	g.mu.Lock()
	now, err := g.clock()
	deadline := g.issued + ingressHelperLease
	if err != nil || !g.validLocked(now) || ticket == "" || ticket != g.pending || now >= deadline {
		g.mu.Unlock()
		return errHelperDenied
	}
	g.pending = ""
	g.work.Add(1)
	g.mu.Unlock()
	defer g.work.Done()

	probe, err := (&net.Dialer{Timeout: 500 * time.Millisecond}).DialContext(g.ctx, "tcp4", g.upstream)
	if err != nil {
		return errHelperDenied
	}
	_ = probe.Close()
	g.mu.Lock()
	defer g.mu.Unlock()
	now, err = g.clock()
	if err != nil || !g.validLocked(now) || now >= deadline {
		return errHelperDenied
	}
	if g.ln == nil {
		ln, err := net.Listen("tcp4", g.bind)
		if err != nil {
			return errHelperDenied
		}
		g.ln = ln
		g.work.Add(1)
		go g.serve(ln)
	}
	if err := g.changeGatewayLocked(m, now); err != nil {
		return err
	}
	if replacement != nil {
		g.tls = replacement
	}
	g.deadline = deadline
	return nil
}

func (g *helperGate) ready() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	now, err := g.clock()
	return err == nil && g.ln != nil && g.validLocked(now)
}

func (g *helperGate) watch() {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-g.ctx.Done():
			g.retire()
			return
		case <-tick.C:
			g.mu.Lock()
			now, err := g.clock()
			expired := err != nil || !g.validLocked(now)
			g.mu.Unlock()
			if expired {
				g.retire()
				return
			}
		}
	}
}

func (g *helperGate) retire() {
	g.mu.Lock()
	if g.terminal {
		g.mu.Unlock()
		<-g.done
		return
	}
	g.terminal = true
	g.cancel()
	if g.ln != nil {
		_ = g.ln.Close()
	}
	for conn := range g.sockets {
		_ = conn.Close()
	}
	g.mu.Unlock()
	g.work.Wait()
	close(g.done)
}

func (g *helperGate) serve(ln net.Listener) {
	defer g.work.Done()
	for {
		c, err := ln.Accept()
		if err != nil {
			if g.ctx.Err() == nil {
				go g.retire()
			}
			return
		}
		g.mu.Lock()
		now, err := g.clock()
		if err != nil || !g.validLocked(now) || g.handshakes >= 32 {
			g.mu.Unlock()
			_ = c.Close()
			continue
		}
		g.handshakes++
		g.sockets[c] = struct{}{}
		g.work.Add(1)
		g.mu.Unlock()
		go g.serveConn(c)
	}
}

func (g *helperGate) forget(c net.Conn) {
	_ = c.Close()
	g.mu.Lock()
	delete(g.sockets, c)
	g.mu.Unlock()
}

func (g *helperGate) serveConn(raw net.Conn) {
	defer g.work.Done()
	defer g.forget(raw)
	g.mu.Lock()
	config := g.tls
	g.mu.Unlock()
	front := tls.Server(&helperWire{Conn: raw, gate: g}, config)
	ctx, cancel := context.WithTimeout(g.ctx, IngressGatewayHandshakeLimit)
	err := front.HandshakeContext(ctx)
	cancel()
	g.mu.Lock()
	g.handshakes--
	used, limit := &g.apps, 256
	if front.ConnectionState().NegotiatedProtocol == guard.BackendProbeALPN {
		used, limit = &g.probes, 8
	}
	now, clockErr := g.clock()
	if err != nil || clockErr != nil || g.ln == nil || !g.validLocked(now) || *used >= limit {
		g.mu.Unlock()
		return
	}
	peers := front.ConnectionState().PeerCertificates
	if g.gateway != nil && (len(peers) == 0 || !g.acceptGatewayLocked(peers[0], now)) {
		g.mu.Unlock()
		return
	}
	*used++
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		*used--
		g.mu.Unlock()
	}()
	back, err := (&net.Dialer{Timeout: time.Second}).DialContext(g.ctx, "tcp4", g.upstream)
	if err != nil {
		return
	}
	g.mu.Lock()
	now, err = g.clock()
	if err != nil || !g.validLocked(now) {
		g.mu.Unlock()
		_ = back.Close()
		return
	}
	g.sockets[back] = struct{}{}
	g.mu.Unlock()
	defer g.forget(back)
	local := &helperWire{Conn: back, gate: g}
	done := make(chan struct{})
	copyLeg := func(dst, src net.Conn) {
		if _, err := io.Copy(dst, src); err != nil {
			_ = raw.Close()
			_ = back.Close()
		} else {
			halfClose(dst)
		}
	}
	go func() { defer close(done); copyLeg(local, front) }()
	copyLeg(front, local)
	<-done
}

type helperWire struct {
	net.Conn
	gate *helperGate
}

func (c *helperWire) Read(b []byte) (int, error) {
	if !c.gate.ready() {
		return 0, net.ErrClosed
	}
	return c.Conn.Read(b)
}

func (c *helperWire) Write(b []byte) (int, error) {
	if !c.gate.ready() {
		return 0, net.ErrClosed
	}
	return c.Conn.Write(b)
}

func (c *helperWire) CloseWrite() error { return c.Conn.(*net.TCPConn).CloseWrite() }
