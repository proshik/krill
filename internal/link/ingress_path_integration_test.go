//go:build integration

package link

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/proshik/krill/internal/hostshare"
	"github.com/proshik/krill/internal/testutil"
)

const (
	pathLinkHost = "link.ingress.example.test"
	pathHookHost = "hook.ingress.example.test"
	pathOther    = "other.ingress.example.test"
	pathUnknown  = "unknown.ingress.example.test"
	pathPeer     = "fixture-client"
	pathService  = "fixture-ingress-client"
	pathDirect   = "127.0.0.1:443"
	pathGen      = "X-Fixture-Generation"
)

type pathConfig = map[string]any

func TestIngressPathThroughPairedLink(t *testing.T) {
	if os.Getenv("KRILL_INGRESS_FIXTURE") != "isolated-dind" {
		t.Skip("run with internal/traefik/testdata/ingressgate/run-link-path.sh")
	}
	if _, err := os.Stat("/.dockerenv"); err != nil || os.Getenv("DOCKER_HOST") != "unix:///var/run/docker.sock" {
		t.Fatal("fixture requires its nested Docker daemon")
	}
	ctx, stop := context.WithTimeout(t.Context(), 105*time.Second)
	defer stop()
	fixtureIP := os.Getenv("KRILL_FIXTURE_IP")
	if net.ParseIP(fixtureIP) == nil {
		t.Fatal("missing namespace-private fixture address")
	}
	relayPool := testutil.NewTestDB(t)
	relay := startInstall(t, relayPool, freePort(t))
	pathMust(t, relay.svc.SetRelay(ctx, pathLinkHost))
	local, err := relay.svc.store.Local(ctx)
	pathMust(t, err)
	clientStore := NewStore(testutil.NewTestDB(t))
	pathMust(t, clientStore.Init(ctx))
	pathMust(t, clientStore.q.SetLinkRoleClient(ctx))
	client := newClient(clientStore, "v0.0.0-test")

	now := time.Now()
	ca, err := NewCA(now)
	pathMust(t, err)
	leaf, err := IssueServer(ca, pathHookHost, now)
	pathMust(t, err)
	otherLeaf, err := IssueServer(ca, pathOther, now)
	pathMust(t, err)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(ca.CertPEM)) {
		t.Fatal("cannot load fixture CA")
	}
	leafCert, err := ParseCert(leaf.CertPEM)
	pathMust(t, err)

	var hookHits, otherHits atomic.Int64
	backend := func(marker string, hits *atomic.Int64) string {
		return pathHTTP(t, fixtureIP, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/fixture-proof" {
				hits.Add(1)
			}
			_, _ = io.WriteString(w, marker)
		}))
	}
	backends := map[string]string{"hook": backend("fixture hook backend", &hookHits), "other": backend("fixture other backend", &otherHits)}
	ingress := pathListen(t, fixtureIP)
	relayCfg := GatewayConfig(pathLinkHost, net.JoinHostPort(fixtureIP, strconv.Itoa(relay.port)), local)
	relayCfg["routers"].(map[string]any)["fixture-hook"] = pathConfig{
		"rule": "HostSNI(`" + pathHookHost + "`)", "entryPoints": []string{"websecure"}, "service": "fixture-ingress",
		"tls": pathConfig{"passthrough": true},
	}
	relayCfg["services"].(map[string]any)["fixture-ingress"] = pathConfig{"loadBalancer": pathConfig{
		"servers": []pathConfig{{"address": ingress.Addr().String()}},
	}}
	var published atomic.Pointer[[]byte]
	publish := func(gen string) {
		cfg, err := json.Marshal(pathClientConfig(backends, gen, leaf, otherLeaf))
		pathMust(t, err)
		published.Store(&cfg)
	}
	publish("generation-one")
	relayJSON, err := json.Marshal(pathConfig{"tcp": relayCfg, "tls": pathConfig{
		"options": pathConfig{"default": pathConfig{"sniStrict": true}},
	}})
	pathMust(t, err)
	provider := pathHTTP(t, fixtureIP, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/relay":
			_, _ = w.Write(relayJSON)
		case "/client":
			_, _ = w.Write(*published.Load())
		default:
			http.NotFound(w, r)
		}
	}))

	pathDocker(t, ctx, "network", "create", "--driver", "overlay", "fixture-ingress-overlay")
	service := pathDocker(t, ctx, "service", "create", "--quiet", "--detach=true", "--no-resolve-image",
		"--name", pathService, "--replicas", "1", "--constraint", "node.role==manager", "--network", "fixture-ingress-overlay",
		"--publish", "mode=host,target=443,published=443", "--update-order", "stop-first", "--update-failure-action", "pause",
		"--mount", "type=bind,src=/lab/plugins-local,dst=/plugins-local,readonly", "traefik:v3.6.1",
		"--entrypoints.websecure.address=:443", "--providers.http.endpoint=http://"+provider+"/client",
		"--providers.http.pollInterval=500ms", "--experimental.localPlugins.krillguard.moduleName=krillgate")
	relayBox := pathDocker(t, ctx, "run", "-d", "--pull=never", "--name", "fixture-ingress-relay", "traefik:v3.6.1",
		"--entrypoints.websecure.address=:443", "--providers.http.endpoint=http://"+provider+"/relay",
		"--providers.http.pollInterval=500ms")
	relayIP := pathDocker(t, ctx, "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", relayBox)
	relayAddr := net.JoinHostPort(relayIP, "443")
	t.Logf("isolation: candidate service %s host-mode 443 in DinD, relay %s private 443; HTTP-only client publisher, no Docker socket", service, relayBox)

	var mat RelayMaterial
	mat, err = relay.svc.store.Relay(ctx)
	pathMust(t, err)
	caPin, err := CertFingerprint(mat.CA.CertPEM)
	pathMust(t, err)
	eventually(t, "pinned Link handshake through relay Traefik", 20*time.Second, func() bool {
		c, err := client.connect(ctx, relayAddr, pinnedTLS(pathLinkHost, caPin, nil))
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	})
	code, err := relay.svc.CreatePairingCode(ctx, pathPeer, relayAddr)
	pathMust(t, err)
	pathMust(t, client.Pair(ctx, code, false))
	clientMat, err := client.store.Client(ctx)
	pathMust(t, err)
	id, err := tlsCert(clientMat.Identity)
	pathMust(t, err)
	mux, err := client.connect(ctx, clientMat.Addr, pinnedTLS(clientMat.SNI, clientMat.CASHA256, &id))
	pathMust(t, err)
	t.Cleanup(func() { _ = mux.Close() })
	reply, err := hello(t, mux)
	pathMust(t, err)
	if reply.Type != "hello" || reply.Proto != ProtoVersion {
		t.Fatalf("relay did not admit the paired mTLS session: %s proto=%d", reply.Type, reply.Proto)
	}
	peers, err := relay.svc.Peers(ctx)
	pathMust(t, err)
	if len(peers) != 1 || !peers[0].Connected || peers[0].Peer.Name != pathPeer {
		t.Fatal("no unique authenticated peer after Link hello")
	}
	peerID := peers[0].Peer.ID
	peerSession, ok := relay.svc.relay.reg.live(peerID).(*relaySession)
	if !ok || !peerSession.src.IsValid() || peerSession.src.Addr().IsLoopback() || peerSession.mux == mux {
		t.Fatal("relay has no distinct registered peer with a gateway-provided source")
	}
	t.Logf("real Link: database pairing, pinned TLS through relay, gateway mTLS/PROXY source %s, authenticated peer %d with yamux hello", peerSession.src, peerID)

	reservations := hostshare.NewStore(relayPool)
	reserve := func() {
		pathMust(t, reservations.ReplaceIngressHosts(ctx, []hostshare.IngressHost{{Host: pathHookHost, Peer: pathPeer}}))
	}
	reserve()
	gate := &pathGate{ctx: ctx, t: t, svc: service, roots: roots, active: map[net.Conn]struct{}{},
		reserved: func() bool {
			var found int64
			err := relayPool.QueryRow(ctx, "SELECT peer_id FROM link_ingress_hosts WHERE host=$1", pathHookHost).Scan(&found)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				t.Errorf("read ingress reservation: %v", err)
			}
			return err == nil && found == peerID && relay.svc.relay.reg.registered(peerID, peerSession)
		},
	}
	opened, received := make(chan uint32, 16), make(chan uint32, 16)
	var ingressHits atomic.Int64
	pathAccept(t, ingress, func(c net.Conn) {
		ingressHits.Add(1)
		raw, sni, err := pathHello(c)
		if err != nil || sni != pathHookHost || !gate.add(c) {
			return
		}
		defer gate.remove(c)
		stream, err := peerSession.mux.OpenStream()
		if err != nil {
			return
		}
		defer stream.Close()
		opened <- stream.StreamID()
		if WriteHeader(stream, StreamIngress, pathIngress{Host: sni}) == nil {
			pathSplice(c, stream, raw)
		}
	})
	muxDone := make(chan struct{})
	go func() {
		defer close(muxDone)
		var workers sync.WaitGroup
		defer workers.Wait()
		for {
			stream, err := mux.AcceptStream()
			if err != nil {
				return
			}
			workers.Go(func() {
				defer stream.Close()
				typ, body, err := readHeaderWithin(stream, HeaderTimeout)
				var h pathIngress
				if err != nil || typ != StreamIngress || json.Unmarshal(body, &h) != nil || h.Host != pathHookHost {
					return
				}
				raw, sni, err := pathHello(stream)
				if err != nil || sni != h.Host {
					return
				}
				gateway, err := (&net.Dialer{}).DialContext(ctx, "tcp", pathDirect)
				if err != nil {
					return
				}
				defer gateway.Close()
				received <- stream.StreamID()
				pathSplice(stream, gateway, raw)
			})
		}
	}()
	t.Cleanup(func() { _ = mux.Close(); <-muxDone })

	assertReply := func(addr, host, gen, marker string) pathReply {
		t.Helper()
		r, err := pathGet(ctx, roots, addr, host)
		pathMust(t, err)
		if r.status != http.StatusOK || r.gen != gen || r.body != marker {
			t.Fatalf("%s via %s: status=%d generation=%q body=%q", host, addr, r.status, r.gen, r.body)
		}
		return r
	}
	denied := func(host string) {
		t.Helper()
		beforeHook, beforeOther := hookHits.Load(), otherHits.Load()
		r, err := pathGet(ctx, roots, relayAddr, host)
		if (err == nil && r.status < 400) || pathTimedOut(err) || hookHits.Load() != beforeHook || otherHits.Load() != beforeOther {
			t.Fatalf("expected prompt refusal and no backend hit for %s: status=%d err=%v", host, r.status, err)
		}
		select {
		case stream := <-opened:
			t.Fatalf("refused request opened stream %d", stream)
		default:
		}
	}
	publishProof := func(gen string) pathProof {
		t.Helper()
		var proof pathProof
		eventually(t, "serving task and generation "+gen, 25*time.Second, func() bool {
			proof = gate.observe()
			return proof.task != "" && proof.gen == gen
		})
		return proof
	}
	confirm := func(want pathProof) {
		t.Helper()
		gate.mu.Lock()
		defer gate.mu.Unlock()
		if !gate.reserved() || gate.observe() != want {
			t.Fatal("no matching live serving proof at confirmation")
		}
		gate.pin = want
		t.Logf("confirmed live gateway task=%s serving generation=%s", want.task, want.gen)
	}
	matchStream := func() {
		t.Helper()
		select {
		case out := <-opened:
			select {
			case in := <-received:
				if in != out {
					t.Fatalf("relay opened stream %d, client received %d", out, in)
				}
				t.Logf("same actual yamux stream at relay and client: %d", in)
			case <-ctx.Done():
				t.Fatal("no Link client stream")
			}
		case <-ctx.Done():
			t.Fatal("no Link relay stream")
		}
	}
	open := func(gen string) (*tls.Conn, *bufio.Reader) {
		t.Helper()
		c, err := pathDial(ctx, roots, relayAddr, pathHookHost)
		pathMust(t, err)
		t.Cleanup(func() { _ = c.Close() })
		br := bufio.NewReader(c)
		r, err := pathRequest(c, br, pathHookHost)
		pathMust(t, err)
		if r.status != 200 || r.gen != gen || r.body != "fixture hook backend" || !bytes.Equal(r.leaf, leafCert.Raw) {
			t.Fatalf("unexpected allowed HTTPS response: status=%d generation=%q body=%q", r.status, r.gen, r.body)
		}
		matchStream()
		return c, br
	}
	closed := func(c *tls.Conn, br *bufio.Reader) {
		t.Helper()
		pathMust(t, c.SetReadDeadline(time.Now().Add(3*time.Second)))
		if _, err := br.ReadByte(); err == nil || pathTimedOut(err) {
			t.Fatalf("the existing TLS connection did not close promptly: %v", err)
		}
	}

	one := publishProof("generation-one")
	direct := assertReply(pathDirect, pathHookHost, one.gen, "fixture hook backend")
	if !bytes.Equal(direct.leaf, leafCert.Raw) {
		t.Fatal("direct candidate did not serve the exact fixture leaf")
	}
	hits := ingressHits.Load()
	denied(pathHookHost)
	if ingressHits.Load() != hits+1 {
		t.Fatal("relay request did not reach the Link ingress listener before confirmation")
	}
	confirm(one)
	held, br := open(one.gen)
	t.Log("PASS A: exact candidate TLS leaf and generation, expected backend; before admission the same relay route reached the Link listener but never hit the backend")

	assertReply(pathDirect, pathOther, one.gen, "fixture other backend")
	otherBefore := otherHits.Load()
	refused, err := pathRequest(held, br, pathOther)
	pathMust(t, err)
	if refused.status != http.StatusMisdirectedRequest || otherHits.Load() != otherBefore {
		t.Fatalf("shared candidate guard did not refuse the other domain: status=%d", refused.status)
	}
	denied(pathOther)
	denied(pathUnknown)
	t.Log("PASS B: the already guarded stream returned 421 for the other domain without hitting it; the other domain worked directly; unreserved and unknown SNI did not open streams")

	keep, err := pathRequest(held, br, pathHookHost)
	pathMust(t, err)
	if keep.status != 200 || keep.gen != one.gen {
		t.Fatal("original HTTPS connection was not still open before revocation")
	}
	pathMust(t, reservations.ReplaceIngressHosts(ctx, nil))
	denied(pathHookHost)
	closed(held, br)
	assertReply(pathDirect, pathHookHost, one.gen, "fixture hook backend")
	assertReply(pathDirect, pathOther, one.gen, "fixture other backend")
	t.Log("PASS D: after persisted host removal, direct HTTPS still served both backends while Link refused the host")
	reserve()
	denied(pathHookHost)
	confirm(one)
	held, br = open(one.gen)
	publish("generation-two")
	two := publishProof("generation-two")
	if two.task != one.task {
		t.Fatal("the generation control unexpectedly replaced the gateway task")
	}
	denied(pathHookHost)
	closed(held, br)
	confirm(two)
	held, br = open(two.gen)
	pathDocker(t, ctx, "service", "update", "--detach=true", "--force", service)
	var replacement pathProof
	eventually(t, "different serving task with the same generation", 25*time.Second, func() bool {
		replacement = gate.observe()
		return replacement.task != "" && replacement.task != two.task && replacement.gen == two.gen
	})
	denied(pathHookHost)
	closed(held, br)
	assertReply(pathDirect, pathHookHost, replacement.gen, "fixture hook backend")
	confirm(replacement)
	final, _ := open(replacement.gen)
	pathMust(t, final.Close())
	if mux.IsClosed() || !relay.svc.relay.reg.registered(peerID, peerSession) {
		t.Fatal("the admitted peer session did not survive per-host/serving-proof changes")
	}
	t.Log("PASS C: unconfirmed, revoked, changed generation on the same task, and changed task at the same generation all refused new streams; existing TLS connections closed, later confirmation restored ingress without re-pairing")
}

type pathIngress struct{ Host string }

type pathProof struct{ task, gen string }

type pathGate struct {
	ctx      context.Context
	t        *testing.T
	svc      string
	roots    *x509.CertPool
	reserved func() bool
	mu       sync.Mutex
	pin      pathProof
	active   map[net.Conn]struct{}
}

func (g *pathGate) observe() pathProof {
	before := pathTask(g.ctx, g.svc)
	if before == "" {
		return pathProof{}
	}
	r, err := pathProbe(g.ctx, g.roots, pathDirect, pathHookHost, "/fixture-proof")
	if err != nil || r.status != 200 || r.gen == "" || r.body != "fixture hook backend" || pathTask(g.ctx, g.svc) != before {
		return pathProof{}
	}
	return pathProof{task: before, gen: r.gen}
}

func (g *pathGate) add(c net.Conn) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pin.task == "" {
		return false
	}
	if !g.reserved() || g.observe() != g.pin {
		g.t.Logf("retired admission task=%s generation=%s", g.pin.task, g.pin.gen)
		g.pin = pathProof{}
		for conn := range g.active {
			_ = conn.Close()
		}
		return false
	}
	g.active[c] = struct{}{}
	return true
}

func (g *pathGate) remove(c net.Conn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.active, c)
}

func pathClientConfig(backends map[string]string, gen string, leaf, other KeyPair) pathConfig {
	routers, services := pathConfig{}, pathConfig{}
	for name, host := range map[string]string{"hook": pathHookHost, "other": pathOther} {
		routers[name] = pathConfig{"rule": "Host(`" + host + "`)", "entryPoints": []string{"websecure"},
			"tls": pathConfig{}, "service": name, "middlewares": []string{"fixture-guard", "fixture-generation"}}
		services[name] = pathConfig{"loadBalancer": pathConfig{"servers": []pathConfig{{"url": "http://" + backends[name]}}}}
	}
	return pathConfig{
		"http": pathConfig{"routers": routers, "services": services, "middlewares": pathConfig{
			"fixture-guard":      pathConfig{"plugin": pathConfig{"krillguard": pathConfig{"pinned": []string{pathHookHost}}}},
			"fixture-generation": pathConfig{"headers": pathConfig{"customResponseHeaders": map[string]string{pathGen: gen}}},
		}},
		"tls": pathConfig{"certificates": []pathConfig{{"certFile": leaf.CertPEM, "keyFile": leaf.KeyPEM}, {"certFile": other.CertPEM, "keyFile": other.KeyPEM}}},
	}
}

func pathMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func pathDocker(t *testing.T, ctx context.Context, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("nested Docker %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func pathTask(ctx context.Context, svc string) string {
	out, err := exec.CommandContext(ctx, "docker", "service", "ps", "--filter", "desired-state=running", "--no-trunc", "-q", svc).Output()
	ids := strings.Fields(string(out))
	if err != nil || len(ids) != 1 {
		return ""
	}
	state, err := exec.CommandContext(ctx, "docker", "inspect", "--type", "task", "--format", "{{.Status.State}} {{.ServiceID}}", ids[0]).Output()
	if err != nil || strings.TrimSpace(string(state)) != "running "+svc {
		return ""
	}
	return ids[0]
}

func pathListen(t *testing.T, ip string) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	pathMust(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

func pathHTTP(t *testing.T, ip string, h http.Handler) string {
	t.Helper()
	ln := pathListen(t, ip)
	s := &http.Server{Handler: h, ReadHeaderTimeout: 3 * time.Second}
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(func() { _ = s.Close() })
	return ln.Addr().String()
}

func pathAccept(t *testing.T, ln net.Listener, handle func(net.Conn)) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		var workers sync.WaitGroup
		defer workers.Wait()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			workers.Go(func() {
				defer c.Close()
				handle(c)
			})
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); <-done })
}

func pathHello(c net.Conn) ([]byte, string, error) {
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	raw, host, _, err := readIngressClientHello(c)
	_ = c.SetReadDeadline(time.Time{})
	return raw, host, err
}

func pathSplice(a, b net.Conn, hello []byte) {
	_ = b.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, err := b.Write(hello); err != nil {
		return
	}
	_ = b.SetWriteDeadline(time.Time{})
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(a, b); done <- struct{}{} }()
	go func() { _, _ = io.Copy(b, a); done <- struct{}{} }()
	<-done
	_ = a.Close()
	_ = b.Close()
	<-done
}

type pathReply struct {
	status    int
	gen, body string
	leaf      []byte
}

func pathTimedOut(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}

func pathDial(ctx context.Context, roots *x509.CertPool, addr, host string) (*tls.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	tc := tls.Client(c, &tls.Config{RootCAs: roots, ServerName: host, MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}})
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = c.Close()
		return nil, err
	}
	return tc, nil
}

func pathRequest(c *tls.Conn, br *bufio.Reader, host string) (pathReply, error) {
	return pathRequestAt(c, br, host, "/")
}

func pathRequestAt(c *tls.Conn, br *bufio.Reader, host, route string) (pathReply, error) {
	_ = c.SetDeadline(time.Now().Add(4 * time.Second))
	defer c.SetDeadline(time.Time{})
	req, err := http.NewRequest(http.MethodGet, "https://"+host+route, nil)
	if err != nil {
		return pathReply{}, err
	}
	if err := req.Write(c); err != nil {
		return pathReply{}, err
	}
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return pathReply{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return pathReply{resp.StatusCode, resp.Header.Get(pathGen), string(body), c.ConnectionState().PeerCertificates[0].Raw}, err
}

func pathGet(ctx context.Context, roots *x509.CertPool, addr, host string) (pathReply, error) {
	return pathProbe(ctx, roots, addr, host, "/")
}

func pathProbe(ctx context.Context, roots *x509.CertPool, addr, host, route string) (pathReply, error) {
	c, err := pathDial(ctx, roots, addr, host)
	if err != nil {
		return pathReply{}, err
	}
	defer c.Close()
	return pathRequestAt(c, bufio.NewReader(c), host, route)
}
