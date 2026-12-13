//go:build integration

package link

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/docker/client"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/acme"

	"github.com/proshik/krill/internal/hostshare"
	"github.com/proshik/krill/internal/testutil"
	"github.com/proshik/krill/internal/traefik"
)

func TestProductIngressOnPairedServices(t *testing.T) {
	if os.Getenv("KRILL_INGRESS_FIXTURE") != "isolated-dind" {
		t.Skip("run with internal/traefik/testdata/ingressgate/run-link-path.sh")
	}
	if _, err := os.Stat("/.dockerenv"); err != nil || os.Getenv("DOCKER_HOST") != "unix:///var/run/docker.sock" {
		t.Fatal("fixture requires its nested Docker daemon")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 105*time.Second)
	defer cancel()
	ip := os.Getenv("KRILL_FIXTURE_IP")
	if net.ParseIP(ip) == nil {
		t.Fatal("missing namespace-private fixture IP")
	}
	rp, cp := testutil.NewTestDB(t), testutil.NewTestDB(t)
	pub, err := traefik.NewIngressPublisher(pathHookHost)
	pathMust(t, err)
	ca, err := NewCA(time.Now())
	pathMust(t, err)
	leaf, err := IssueServer(ca, pathHookHost, time.Now())
	pathMust(t, err)
	other, err := IssueServer(ca, pathOther, time.Now())
	pathMust(t, err)
	cert, err := ParseCert(leaf.CertPEM)
	pathMust(t, err)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(ca.CertPEM)) {
		t.Fatal("cannot load fixture CA")
	}
	var hookHits, otherHits atomic.Int64
	backend := func(marker string, hits *atomic.Int64) string {
		return pathHTTP(t, ip, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = io.WriteString(w, marker)
		}))
	}
	backends := map[string]string{"hook": backend("product hook", &hookHits), "other": backend("product other", &otherHits)}
	var published atomic.Pointer[[]byte]
	publish := func(gen string) string {
		cfg := pathClientConfig(backends, gen, leaf, other)
		httpCfg := cfg["http"].(pathConfig)
		delete(httpCfg["middlewares"].(pathConfig), "fixture-guard")
		for _, route := range httpCfg["routers"].(pathConfig) {
			route.(pathConfig)["middlewares"] = []string{"fixture-generation"}
		}
		generation, err := pub.Protect(cfg)
		pathMust(t, err)
		data, err := json.Marshal(cfg)
		pathMust(t, err)
		published.Store(&data)
		return generation
	}
	initialGeneration := publish("one")
	cpub := pathHTTP(t, ip, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(*published.Load())
	}))
	pathDocker(t, ctx, "network", "create", "--driver", "overlay", "fixture-ingress-overlay")
	endpoint := "http://" + cpub
	args := []string{"service", "create", "--quiet", "--detach=true", "--no-resolve-image",
		"--name", pathService, "--replicas", "1", "--constraint", "node.role==manager", "--network", "fixture-ingress-overlay",
		"--publish", "mode=host,target=443,published=443", "--update-order", "stop-first", "--update-failure-action", "pause",
		"--mount", "type=bind,src=/lab/product-plugins,dst=/plugins-local,readonly", "traefik:v3.6.1"}
	service := pathDocker(t, ctx, append(args, traefik.IngressCandidateArgs(endpoint)...)...)
	docker, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	pathMust(t, err)
	t.Cleanup(func() { _ = docker.Close() })
	observe := func(ctx context.Context, addr, host string) (string, string, error) {
		return pub.Observe(ctx, docker, service, addr, host, endpoint, roots)
	}
	r := productIngressInstall(t, ctx, rp, Config{AdvertiseAddr: ip, IngressRelay: true})
	c := productIngressInstall(t, ctx, cp, Config{AdvertiseAddr: "127.0.0.1", IngressClient: &IngressClientConfig{Host: pathHookHost, Observe: observe}})
	pathMust(t, r.svc.SetRelay(ctx, pathLinkHost))
	pathMust(t, c.svc.SetClient(ctx))
	app := testEgressApp(t, cp, "ingress")
	claim, err := hostshare.NewStore(cp).Add(ctx, hostshare.AddParams{AppID: app, Host: pathHookHost, Exposed: true, TLS: true})
	pathMust(t, err)
	_, err = hostshare.NewStore(cp).SetViaRelay(ctx, claim.ID, true)
	pathMust(t, err)
	chain, err := c.svc.store.q.GetApplicationChain(ctx, app)
	pathMust(t, err)
	grant := func() {
		pathMust(t, c.svc.SetOrgGrants(ctx, []int64{chain.OrgID}, func(context.Context) error { return nil }))
	}
	grant()
	provider := pathHTTP(t, ip, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		cfg, _, err := r.svc.GatewayTCP(req.Context())
		if err != nil {
			http.Error(w, "cannot publish relay", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(pathConfig{"tcp": cfg}); err != nil {
			t.Errorf("relay config write: %v", err)
		}
	}))
	box := pathDocker(t, ctx, "run", "-d", "--pull=never", "--name", "fixture-ingress-relay", "traefik:v3.6.1",
		"--entrypoints.websecure.address=:443", "--providers.http.endpoint=http://"+provider,
		"--providers.http.pollInterval=500ms", "--api.insecure=true")
	relayIP := pathDocker(t, ctx, "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", box)
	relayAddr := net.JoinHostPort(relayIP, "443")
	mat, err := r.svc.store.Relay(ctx)
	pathMust(t, err)
	caPin, err := CertFingerprint(mat.CA.CertPEM)
	pathMust(t, err)
	eventually(t, "Link over relay :443", 20*time.Second, func() bool {
		mux, err := c.svc.client.connect(ctx, relayAddr, pinnedTLS(pathLinkHost, caPin, nil))
		if err != nil {
			return false
		}
		_ = mux.Close()
		return true
	})
	code, err := r.svc.CreatePairingCode(ctx, pathPeer, relayAddr)
	pathMust(t, err)
	pathMust(t, c.svc.Pair(ctx, code))
	eventually(t, "real paired client loop", 15*time.Second, func() bool {
		return c.svc.ClientStatus().State == StateConnected && connectedPeers(t, r) == 1
	})
	fixtureSource := pathDocker(t, ctx, "network", "inspect", "--format", "{{(index .IPAM.Config 0).Gateway}}", "bridge")
	if !net.ParseIP(fixtureSource).IsPrivate() {
		t.Fatal("relay validation must use the private fixture bridge source")
	}
	reservations := hostshare.NewStore(rp)
	reserve := func() {
		pathMust(t, reservations.ReplaceIngressHosts(ctx, []hostshare.IngressHost{{
			Host: pathHookHost, Peer: pathPeer, AllowedIPs: []string{fixtureSource},
		}}))
	}
	reserve()
	t.Logf("relay host reservation uses the fixture bridge source %s/32", fixtureSource)
	cfg, _, err := r.svc.GatewayTCP(ctx)
	pathMust(t, err)
	if len(cfg["routers"].(map[string]any)) != 2 {
		t.Fatal("the product relay did not publish the reserved app host beside the Link route")
	}
	c.svc.client.mu.Lock()
	paired := c.svc.client.cur
	c.svc.client.mu.Unlock()
	waitProof := func(gen, exclude string) string {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		var err error
		for time.Now().Before(deadline) {
			var task, got string
			task, got, err = observe(ctx, pathDirect, pathHookHost)
			if err == nil && task != "" && task != exclude && got == gen {
				t.Logf("observed guarded generation %s on serving task %s", gen, task)
				return task
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("no serving proof for %s: %v", gen, err)
		return ""
	}
	direct := func(host, marker string) {
		t.Helper()
		r, err := pathGet(ctx, roots, pathDirect, host)
		pathMust(t, err)
		if r.status != 200 || r.body != marker {
			t.Fatalf("direct HTTPS for %s: status=%d marker=%q", host, r.status, r.body)
		}
	}
	deny := func(host string) {
		t.Helper()
		hooks, others := hookHits.Load(), otherHits.Load()
		r, err := pathGet(ctx, roots, relayAddr, host)
		if (err == nil && r.status < 400) || pathTimedOut(err) || hookHits.Load() != hooks || otherHits.Load() != others {
			t.Fatalf("relay did not refuse %s: status=%d err=%v", host, r.status, err)
		}
	}
	open := func(gen string) (*tls.Conn, *bufio.Reader) {
		t.Helper()
		var conn *tls.Conn
		var err error
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			conn, err = pathDial(ctx, roots, relayAddr, pathHookHost)
			if err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		pathMust(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		br := bufio.NewReader(conn)
		r, err := pathRequest(conn, br, pathHookHost)
		pathMust(t, err)
		if r.status != 200 || r.body != "product hook" || r.gen != gen || !bytes.Equal(r.leaf, cert.Raw) {
			t.Fatalf("ingress path returned status=%d generation=%q body=%q leafMatches=%v", r.status, r.gen, r.body, bytes.Equal(r.leaf, cert.Raw))
		}
		return conn, br
	}
	closed := func(what string, conn *tls.Conn, br *bufio.Reader) {
		t.Helper()
		pathMust(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		if _, err := br.ReadByte(); err == nil || pathTimedOut(err) {
			t.Fatalf("%s: already-open HTTPS did not close without a new request: %v", what, err)
		}
		t.Logf("%s closed the existing TLS connection without a new ingress request", what)
	}

	task := waitProof(initialGeneration, "")
	direct(pathHookHost, "product hook")
	eventually(t, "relay has loaded the product HostSNI route before confirmation", 8*time.Second, func() bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			"http://"+net.JoinHostPort(relayIP, "8080")+"/api/tcp/routers/krill-ingress-"+pathHookHost+"@http", nil)
		if err != nil {
			return false
		}
		httpProbe := http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
		resp, err := httpProbe.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		var item struct{ Status string }
		return resp.StatusCode == 200 && json.NewDecoder(resp.Body).Decode(&item) == nil && item.Status == "enabled"
	})
	deny(pathHookHost)
	t.Log("relay had loaded the ingress route before confirmation; request denied without a backend hit")
	pathMust(t, c.svc.ConfirmIngress(ctx))
	held, br := open("one")
	t.Log("PASS allowed HTTPS: reserved host, actual paired services, expected backend and exact client leaf")
	direct(pathOther, "product other")
	hits := otherHits.Load()
	mismatch, err := pathRequest(held, br, pathOther)
	pathMust(t, err)
	if mismatch.status != http.StatusMisdirectedRequest || otherHits.Load() != hits {
		t.Fatal("guard did not refuse the other domain on the existing connection")
	}
	deny(pathOther)
	deny(pathUnknown)
	t.Log("PASS default deny and host binding: unknown names refused; guarded HTTP/1.1 connection returned 421 without a backend hit")

	secondGeneration := publish("two")
	if waitProof(secondGeneration, "") != task {
		t.Fatal("generation edit also replaced the task")
	}
	closed("generation change", held, br)
	deny(pathHookHost)
	pathMust(t, c.svc.ConfirmIngress(ctx))
	held, br = open("two")
	pathDocker(t, ctx, "service", "update", "--detach=true", "--force", service)
	waitProof(secondGeneration, task)
	closed("task replacement", held, br)
	deny(pathHookHost)
	pathMust(t, c.svc.ConfirmIngress(ctx))
	held, br = open("two")

	directHeld, err := pathDial(ctx, roots, pathDirect, pathHookHost)
	pathMust(t, err)
	defer directHeld.Close()
	directReader := bufio.NewReader(directHeld)
	assertDirectHeld := func() {
		t.Helper()
		res, err := pathRequest(directHeld, directReader, pathHookHost)
		pathMust(t, err)
		if res.status != 200 || res.body != "product hook" {
			t.Fatal("open direct HTTPS connection did not survive ingress policy changes")
		}
	}
	assertDirectHeld()
	h2 := productIngressH2(t, ctx, roots, relayAddr)
	directH2 := productIngressH2(t, ctx, roots, pathDirect)
	assertH2Hook := func(conn *http.ClientConn) {
		t.Helper()
		res := productIngressH2Request(t, ctx, conn, pathHookHost)
		if res.status != http.StatusOK || res.body != "product hook" || res.gen != "two" || !bytes.Equal(res.leaf, cert.Raw) {
			t.Fatalf("HTTP/2 did not reach the expected client backend and certificate: status=%d", res.status)
		}
	}
	assertH2Hook(h2)
	assertH2Hook(directH2)
	hooks, others := hookHits.Load(), otherHits.Load()
	if res := productIngressH2Request(t, ctx, h2, pathOther); res.status != http.StatusMisdirectedRequest ||
		hookHits.Load() != hooks || otherHits.Load() != others {
		t.Fatalf("HTTP/2 authority check did not return 421 without either backend receiving a request: status=%d", res.status)
	}
	assertH2Hook(h2)
	t.Log("PASS negotiated h2 with the exact client leaf; another authority on the same connection returned 421 without a backend hit")

	hooks, others = hookHits.Load(), otherHits.Load()
	productIngressValidateALPN(t, ctx, relayIP)
	if hookHits.Load() != hooks || otherHits.Load() != others {
		t.Fatal("the ACME validation request reached an HTTP backend")
	}
	assertH2Hook(h2)
	if h2.InFlight() != 0 || h2.Err() != nil {
		t.Fatal("HTTP/2 connection must be idle and open before revocation")
	}
	pathMust(t, c.svc.SetOrgGrants(ctx, nil, nil))
	eventually(t, "idle HTTP/2 socket closed without a new request", 5*time.Second, func() bool { return h2.Err() != nil })
	assertH2Hook(directH2)
	t.Log("PASS real client grant revocation closed idle h2 without another request; the same direct h2 connection survived")
	closed("client grant revocation", held, br)
	assertDirectHeld()
	deny(pathHookHost)
	direct(pathHookHost, "product hook")
	direct(pathOther, "product other")
	grant()
	deny(pathHookHost)
	pathMust(t, c.svc.ConfirmIngress(ctx))
	held, br = open("two")
	pathMust(t, reservations.ReplaceIngressHosts(ctx, nil))
	closed("relay host revocation", held, br)
	assertDirectHeld()
	deny(pathHookHost)
	direct(pathHookHost, "product hook")
	direct(pathOther, "product other")
	reserve()
	c.svc.client.mu.Lock()
	same := c.svc.client.cur == paired
	c.svc.client.mu.Unlock()
	if paired == nil || paired.IsClosed() || !same {
		t.Fatal("per-host revocation unexpectedly ended the paired Link session")
	}
	t.Log("PASS autonomous revocation and direct HTTPS; per-host closure preserved the paired Link session")
}

func TestPrivatePebbleIssuesThroughPairedIngress(t *testing.T) {
	if os.Getenv("KRILL_INGRESS_FIXTURE") != "isolated-linux" {
		t.Skip("run in the offline Linux ingress fixture with KRILL_PEBBLE_DIR set")
	}
	const socket = "unix:///var/run/docker.sock"
	if os.Getenv("DOCKER_HOST") != socket || os.Getenv("DOCKER_CONTEXT") != "" {
		t.Fatal("fixture requires its explicit local Docker socket without a Docker context")
	}
	bin := os.Getenv("KRILL_PEBBLE_DIR")
	if !filepath.IsAbs(bin) {
		t.Fatal("KRILL_PEBBLE_DIR must be an absolute path to the staged Pebble binaries")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	rp, cp := testutil.NewTestDB(t), testutil.NewTestDB(t)
	relay := productIngressInstall(t, ctx, rp, Config{AdvertiseAddr: "127.0.0.1", IngressRelay: true})
	pathMust(t, relay.svc.SetRelay(ctx, pathLinkHost))
	relayGateway := startGateway(t, relay)
	_, relayPort, err := net.SplitHostPort(relayGateway.addr())
	pathMust(t, err)
	tlsPort, err := strconv.Atoi(relayPort)
	pathMust(t, err)
	dir := t.TempDir()
	directory, roots := startPrivatePebble(t, ctx, bin, dir, tlsPort)
	var backendHits atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendHits.Add(1)
		_, _ = io.WriteString(w, "issued through paired Link")
	}))
	t.Cleanup(backend.Close)
	var canIssue atomic.Bool
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tlsConfig := pathConfig{}
		if canIssue.Load() {
			tlsConfig["certResolver"] = "pebble"
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(pathConfig{"http": pathConfig{
			"routers":  pathConfig{"app": pathConfig{"rule": "Host(`" + pathHookHost + "`)", "entryPoints": []string{"websecure"}, "service": "app", "tls": tlsConfig}},
			"services": pathConfig{"app": pathConfig{"loadBalancer": pathConfig{"servers": []pathConfig{{"url": backend.URL}}}}},
		}}); err != nil {
			t.Errorf("failed to publish the fixture route: %v", err)
		}
	}))
	t.Cleanup(provider.Close)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(freePort(t)))
	gateway := pathDocker(t, ctx, "--host", socket, "run", "-d", "--pull=never", "--network=host",
		"--mount", "type=bind,src="+filepath.Join(dir, "pebble.crt")+",dst=/ca.crt,readonly",
		"traefik:"+traefik.TraefikVersion, "--entrypoints.websecure.address="+addr, "--log.level=INFO",
		"--providers.http.endpoint="+provider.URL, "--providers.http.pollinterval=500ms", "--certificatesresolvers.pebble.acme.email=fixture@example.test",
		"--certificatesresolvers.pebble.acme.caserver="+directory, "--certificatesresolvers.pebble.acme.cacertificates=/ca.crt",
		"--certificatesresolvers.pebble.acme.storage=/tmp/acme.json", "--certificatesresolvers.pebble.acme.tlschallenge=true")
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if t.Failed() {
			out, _ := exec.CommandContext(cleanup, "docker", "--host", socket, "logs", "--tail", "30", gateway).CombinedOutput()
			t.Logf("fixture Traefik logs: %s", out)
		}
		pathDocker(t, cleanup, "--host", socket, "rm", "-f", gateway)
	})
	api, err := client.NewClientWithOpts(client.WithHost(socket), client.WithAPIVersionNegotiation())
	pathMust(t, err)
	t.Cleanup(func() { _ = api.Close() })
	witness := func(ctx context.Context, candidate, host string) (string, error) {
		state, err := api.ContainerInspect(ctx, gateway)
		if err != nil || state.ContainerJSONBase == nil || state.ID != gateway || state.State == nil || !state.State.Running || candidate != addr || host != pathHookHost {
			return "", ErrIngressClosed
		}
		return gateway, nil
	}
	linkClient := productIngressInstall(t, ctx, cp, Config{AdvertiseAddr: "127.0.0.1", IngressClient: &IngressClientConfig{
		Host: pathHookHost, ValidateACME: witness,
		Observe: func(ctx context.Context, addr, host string) (string, string, error) {
			id, err := witness(ctx, addr, host)
			return id, "fixture-generation", err
		},
	}})
	linkClient.svc.client.ingress.addr = addr
	pathMust(t, linkClient.svc.SetClient(ctx))
	app := testEgressApp(t, cp, "private-pebble")
	store := hostshare.NewStore(cp)
	domain, err := store.Add(ctx, hostshare.AddParams{AppID: app, Host: pathHookHost, Exposed: true, TLS: true})
	pathMust(t, err)
	_, err = store.SetViaRelay(ctx, domain.ID, true)
	pathMust(t, err)
	chain, err := linkClient.svc.store.q.GetApplicationChain(ctx, app)
	pathMust(t, err)
	pathMust(t, linkClient.svc.SetOrgGrants(ctx, []int64{chain.OrgID}, func(context.Context) error { return nil }))
	code, err := relay.svc.CreatePairingCode(ctx, pathPeer, relayGateway.addr())
	pathMust(t, err)
	pathMust(t, linkClient.svc.Pair(ctx, code))
	reserve := func(allow string) {
		t.Helper()
		pathMust(t, hostshare.NewStore(rp).ReplaceIngressHosts(ctx, []hostshare.IngressHost{{Host: pathHookHost, Peer: pathPeer, AllowedIPs: []string{allow}}}))
	}
	reserve("192.0.2.10/32")
	eventually(t, "paired Link and client Traefik before opening the ACME order", 20*time.Second, func() bool {
		ready, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", addr)
		if err != nil {
			return false
		}
		_ = ready.Close()
		return linkClient.svc.ClientStatus().State == StateConnected && connectedPeers(t, relay) == 1
	})
	canIssue.Store(true)
	var leaf []byte
	eventually(t, "private Pebble certificate from TLS-ALPN-01 through paired Link", 35*time.Second, func() bool {
		conn, err := pathDial(ctx, roots, addr, pathHookHost)
		if err != nil {
			return false
		}
		defer conn.Close()
		leaf = conn.ConnectionState().PeerCertificates[0].Raw
		return true
	})
	reserve("127.0.0.1/32")
	if reply, err := pathGet(ctx, roots, relayGateway.addr(), pathHookHost); err == nil || pathTimedOut(err) || backendHits.Load() != 0 {
		t.Fatalf("validation or ordinary HTTPS before confirmation reached the app: status=%d, hits=%d, err=%v", reply.status, backendHits.Load(), err)
	}
	pathMust(t, linkClient.svc.ConfirmIngress(ctx))
	reply, err := pathGet(ctx, roots, relayGateway.addr(), pathHookHost)
	pathMust(t, err)
	if reply.status != http.StatusOK || reply.body != "issued through paired Link" || !bytes.Equal(reply.leaf, leaf) || backendHits.Load() != 1 {
		t.Fatal("confirmation did not expose the same private Pebble leaf and intended backend")
	}
	t.Log("private Pebble issued through paired Link; ordinary ingress reached the backend only after confirmation")
}

func startPrivatePebble(t *testing.T, ctx context.Context, bin, dir string, tlsPort int) (string, *x509.CertPool) {
	t.Helper()
	key, err := newKey()
	pathMust(t, err)
	keyPEM, err := encodeKey(key)
	pathMust(t, err)
	sn, err := serial()
	pathMust(t, err)
	cert := &x509.Certificate{SerialNumber: sn, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), BasicConstraintsValid: true, IsCA: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	pathMust(t, err)
	certFile, keyFile := filepath.Join(dir, "pebble.crt"), filepath.Join(dir, "pebble.key")
	pathMust(t, os.WriteFile(certFile, []byte(encodeCert(der)), 0600))
	pathMust(t, os.WriteFile(keyFile, []byte(keyPEM), 0600))
	launch := func(name string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, filepath.Join(bin, name), args...)
		cmd.Env = []string{"PEBBLE_VA_NOSLEEP=1", "PEBBLE_AUTHZREUSE=0", "PEBBLE_WFE_NONCEREJECT=0"}
		var logs bytes.Buffer
		cmd.Stdout, cmd.Stderr = &logs, &logs
		pathMust(t, cmd.Start())
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			if t.Failed() {
				t.Logf("%s: %s", name, &logs)
			}
		})
	}
	local := func() string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(freePort(t))) }
	dns, directory, management := local(), local(), local()
	launch("pebble-challtestsrv", "-http01", "", "-https01", "", "-doh", "", "-tlsalpn01", "", "-dns01", dns,
		"-management", local(), "-defaultIPv4", "127.0.0.1", "-defaultIPv6", "")
	config, err := json.Marshal(pathConfig{"pebble": pathConfig{"listenAddress": directory, "managementListenAddress": management,
		"certificate": certFile, "privateKey": keyFile, "httpPort": freePort(t), "tlsPort": tlsPort,
		"retryAfter": pathConfig{"authz": 1, "order": 1},
		"profiles":   pathConfig{"default": pathConfig{"description": "private ingress fixture", "validityPeriod": 3600}}}})
	pathMust(t, err)
	configFile := filepath.Join(dir, "pebble.json")
	pathMust(t, os.WriteFile(configFile, config, 0600))
	launch("pebble", "-config", configFile, "-dnsserver", dns)
	apiRoots, roots := x509.NewCertPool(), x509.NewCertPool()
	if !apiRoots.AppendCertsFromPEM([]byte(encodeCert(der))) {
		t.Fatal("could not load the private Pebble API root")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: apiRoots}}
	t.Cleanup(transport.CloseIdleConnections)
	httpClient := &http.Client{Transport: transport, Timeout: time.Second}
	eventually(t, "Pebble management root", 10*time.Second, func() bool {
		resp, err := httpClient.Get("https://" + management + "/roots/0")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		pem, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return err == nil && resp.StatusCode == http.StatusOK && roots.AppendCertsFromPEM(pem)
	})
	return "https://" + directory + "/dir", roots
}

func TestPairedIngressPreservesAcceptedPostDuringDrain(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	dbPool := testutil.NewTestDB(t)
	cfg := dbPool.Config()
	cfg.MaxConns = 1
	rp, err := pgxpool.NewWithConfig(ctx, cfg)
	pathMust(t, err)
	t.Cleanup(rp.Close)
	cp := testutil.NewTestDB(t)

	ca, err := NewCA(time.Now())
	pathMust(t, err)
	leaf, err := IssueServer(ca, pathHookHost, time.Now())
	pathMust(t, err)
	pair, err := tlsCert(leaf)
	pathMust(t, err)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(ca.CertPEM)) {
		t.Fatal("missing fixture TLS roots")
	}
	accepted, release := make(chan struct{}), make(chan struct{})
	var draining atomic.Bool
	var backendHits atomic.Int64
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendHits.Add(1)
		if draining.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/held" {
			close(accepted)
			select {
			case <-release:
				_, _ = io.WriteString(w, "complete response")
			case <-r.Context().Done():
			}
		}
	}))
	backend.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	backend.StartTLS()
	t.Cleanup(backend.Close)

	r := productIngressInstall(t, ctx, rp, Config{AdvertiseAddr: "192.0.2.10", IngressRelay: true})
	pathMust(t, r.svc.SetRelay(ctx, pathLinkHost))
	gw := startGateway(t, r)
	port := freePort(t)
	c := NewService(cp, hostshare.NewStore(cp), Config{AdvertiseAddr: "127.0.0.1", ListenAddr: ":8080", LinkListenAddr: ":" + strconv.Itoa(port),
		IngressClient: &IngressClientConfig{Host: pathHookHost,
			Observe: func(probe context.Context, _, _ string) (string, string, error) {
				if draining.Load() {
					<-probe.Done()
					return "", "", probe.Err()
				}
				return "fixture-task", "fixture-generation", nil
			},
			ObserveDrain: func(probe context.Context, _, _ string) (string, string, error) {
				if !draining.Load() || probe.Err() != nil {
					return "", "", ErrIngressClosed
				}
				return "fixture-task", "fixture-generation", nil
			},
		}})
	c.client.ingress.addr = backend.Listener.Addr().String()
	pathMust(t, c.Start(ctx))
	t.Cleanup(c.Close)
	pathMust(t, c.SetClient(ctx))
	id := testEgressApp(t, cp, "planned-drain")
	store := hostshare.NewStore(cp)
	domain, err := store.Add(ctx, hostshare.AddParams{AppID: id, Host: pathHookHost, Exposed: true, TLS: true})
	pathMust(t, err)
	_, err = store.SetViaRelay(ctx, domain.ID, true)
	pathMust(t, err)
	chain, err := c.store.q.GetApplicationChain(ctx, id)
	pathMust(t, err)
	pathMust(t, c.SetOrgGrants(ctx, []int64{chain.OrgID}, func(context.Context) error { return nil }))
	code, err := r.svc.CreatePairingCode(ctx, pathPeer, gw.addr())
	pathMust(t, err)
	pathMust(t, c.Pair(ctx, code))
	pathMust(t, hostshare.NewStore(rp).ReplaceIngressHosts(ctx, []hostshare.IngressHost{{Host: pathHookHost, Peer: pathPeer}}))
	publish, stop := context.WithTimeout(ctx, 2*time.Second)
	graph, _, err := r.svc.GatewayTCP(publish)
	stop()
	pathMust(t, err)
	if len(graph["routers"].(map[string]any)) != 2 {
		t.Fatal("relay did not publish the selected route beside Link with a one-connection pool")
	}
	eventually(t, "confirmed paired path", 10*time.Second, func() bool { return c.ConfirmIngress(ctx) == nil })
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, gw.addr())
		}}
	t.Cleanup(tr.CloseIdleConnections)
	call := func(method, uri string) (string, error) {
		req, err := http.NewRequestWithContext(ctx, method, "https://"+pathHookHost+uri, nil)
		if err != nil {
			return "", err
		}
		resp, err := tr.RoundTrip(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("status %d", resp.StatusCode)
		}
		body, err := io.ReadAll(resp.Body)
		return string(body), err
	}
	result := make(chan error, 1)
	go func() {
		body, err := call(http.MethodPost, "/held")
		if err == nil && body != "complete response" {
			err = fmt.Errorf("incomplete POST response: %q", body)
		}
		result <- err
	}()
	select {
	case <-accepted:
	case err := <-result:
		t.Fatalf("POST did not reach the app: %v", err)
	case <-ctx.Done():
		t.Fatal("POST did not reach the app")
	}
	draining.Store(true)
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 9 * time.Second}, "tcp", gw.addr(),
		&tls.Config{RootCAs: roots, ServerName: pathHookHost, MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}})
	if err == nil {
		_ = conn.Close()
		t.Fatal("planned drain admitted a fresh TLS stream")
	}
	if pathTimedOut(err) || backendHits.Load() != 1 {
		t.Fatalf("new TLS stream was not refused promptly with the backend untouched: hits=%d, err=%v", backendHits.Load(), err)
	}
	select {
	case err := <-result:
		t.Fatalf("planned drain closed an accepted POST: %v", err)
	case <-time.After(3 * ingressPoll):
	}
	close(release)
	select {
	case err := <-result:
		pathMust(t, err)
	case <-ctx.Done():
		t.Fatal("accepted response did not finish")
	}
}

func productIngressH2(t *testing.T, ctx context.Context, roots *x509.CertPool, target string) *http.ClientConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	transport := &http.Transport{
		Protocols:       protocols,
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, target)
		},
	}
	conn, err := transport.NewClientConn(ctx, "https", net.JoinHostPort(pathHookHost, "443"))
	pathMust(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func productIngressH2Request(t *testing.T, ctx context.Context, conn *http.ClientConn, authority string) pathReply {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+pathHookHost+"/", nil)
	pathMust(t, err)
	req.Host = authority
	res, err := conn.RoundTrip(req)
	pathMust(t, err)
	defer res.Body.Close()
	if res.ProtoMajor != 2 || res.TLS == nil || res.TLS.NegotiatedProtocol != "h2" || len(res.TLS.PeerCertificates) == 0 {
		t.Fatal("request did not use negotiated TLS h2 on the held connection")
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 4096))
	pathMust(t, err)
	return pathReply{res.StatusCode, res.Header.Get(pathGen), string(body), res.TLS.PeerCertificates[0].Raw}
}

func productIngressValidateALPN(t *testing.T, ctx context.Context, relayIP string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 18*time.Second)
	cmd := exec.CommandContext(ctx, "/lab/gatefixture")
	cmd.Env = append(os.Environ(), "GATE_LISTEN=127.0.0.1")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	defer func() { cancel(); _ = cmd.Wait() }()

	admin := http.Client{Timeout: time.Second}
	defer admin.CloseIdleConnections()
	roots := x509.NewCertPool()
	eventually(t, "offline validator CA", 5*time.Second, func() bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:9090/_admin/ca.pem", nil)
		pathMust(t, err)
		resp, err := admin.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		pem, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return err == nil && resp.StatusCode == http.StatusOK && roots.AppendCertsFromPEM(pem)
	})
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	pathMust(t, err)
	const localCA = "127.0.0.1:8888"
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != localCA {
				return nil, fmt.Errorf("ACME fixture refused nonlocal endpoint %s", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}
	defer transport.CloseIdleConnections()
	ca := acme.Client{Key: key, DirectoryURL: "https://" + localCA + "/directory", HTTPClient: &http.Client{Transport: transport}}
	_, err = ca.Register(ctx, &acme.Account{Contact: []string{"mailto:" + relayIP + "@example.test"}}, acme.AcceptTOS)
	pathMust(t, err)
	order, err := ca.AuthorizeOrder(ctx, acme.DomainIDs(pathHookHost))
	pathMust(t, err)
	if len(order.AuthzURLs) != 1 {
		t.Fatal("expected one local ACME authorization")
	}
	authz, err := ca.GetAuthorization(ctx, order.AuthzURLs[0])
	pathMust(t, err)
	for _, challenge := range authz.Challenges {
		if challenge.Type != "tls-alpn-01" {
			continue
		}
		_, err = ca.Accept(ctx, challenge)
		var failed *acme.Error
		if !errors.As(err, &failed) || failed.StatusCode != http.StatusBadRequest ||
			failed.Detail != "validation failed: handshake: EOF" {
			t.Fatalf("expected the local validator's TLS handshake to be refused on relay :443, got %v", err)
		}
		authz, err = ca.GetAuthorization(ctx, order.AuthzURLs[0])
		pathMust(t, err)
		for _, result := range authz.Challenges {
			if result.Type == challenge.Type && result.Status == acme.StatusInvalid {
				t.Logf("PASS local CA reached the allowlisted relay on :443; TLS-ALPN validation refused before issuance: %s", failed.Detail)
				return
			}
		}
		t.Fatal("the local CA did not record the refused TLS-ALPN challenge as invalid")
	}
	t.Fatal("the local CA did not offer TLS-ALPN-01")
}

func productIngressInstall(t *testing.T, ctx context.Context, pool *pgxpool.Pool, cfg Config) install {
	t.Helper()
	port := freePort(t)
	cfg.ListenAddr, cfg.LinkListenAddr, cfg.Version = ":8080", ":"+strconv.Itoa(port), "v0.0.0-test"
	svc := NewService(pool, hostshare.NewStore(pool), cfg)
	pathMust(t, svc.Start(ctx))
	t.Cleanup(svc.Close)
	return install{svc: svc, port: port}
}
