//go:build integration

package link

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tcnetwork "github.com/testcontainers/testcontainers-go/network"

	"github.com/proshik/krill/internal/traefik"
)

func TestIngressUpstreamTLSIdentity(t *testing.T) {
	if os.Getenv("KRILL_INGRESS_FIXTURE") != "isolated-dind" {
		t.Skip("run with internal/traefik/testdata/ingressgate/run-link-path.sh")
	}
	if _, err := os.Stat("/.dockerenv"); err != nil || os.Getenv("DOCKER_HOST") != "unix:///var/run/docker.sock" {
		t.Fatal("fixture requires its nested Docker daemon")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ip, err := netip.ParseAddr(os.Getenv("KRILL_FIXTURE_IP"))
	pathMust(t, err)
	if !ip.IsPrivate() {
		t.Fatal("fixture requires a private namespace address")
	}
	const (
		frontend    = "edge.upstream.example.test"
		expected    = "incarnation-a.app.example.test"
		replacement = "incarnation-b.app.example.test"
	)
	now := time.Now()
	root, err := NewCA(now)
	pathMust(t, err)
	foreignRoot, err := NewCA(now)
	pathMust(t, err)
	leaf := func(ca KeyPair, host string) KeyPair {
		t.Helper()
		cert, err := IssueServer(ca, host, now)
		pathMust(t, err)
		return cert
	}
	front := leaf(root, frontend)
	frontCert, err := ParseCert(front.CertPEM)
	pathMust(t, err)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(root.CertPEM)) {
		t.Fatal("could not load fixture CA")
	}
	original := startIngressUpstream(t, net.JoinHostPort(ip.String(), "0"), leaf(root, expected), "expected backend")
	addr := original.addr

	routers, services, transports := pathConfig{}, pathConfig{}, pathConfig{}
	for route, name := range map[string]string{"expected": expected, "replacement": replacement} {
		routers[route] = pathConfig{"rule": "Host(`" + frontend + "`) && Path(`/" + route + "`)",
			"entryPoints": []string{"websecure"}, "service": route, "tls": pathConfig{}}
		services[route] = pathConfig{"loadBalancer": pathConfig{
			"serversTransport": route, "servers": []pathConfig{{"url": "https://" + addr}},
		}}
		transports[route] = pathConfig{"serverName": name, "rootCAs": []string{"/fixture/upstream-ca.pem"}}
	}
	graph, err := json.Marshal(pathConfig{
		"http": pathConfig{"routers": routers, "services": services, "serversTransports": transports},
		"tls":  pathConfig{"certificates": []pathConfig{{"certFile": "/fixture/front.pem", "keyFile": "/fixture/front.key"}}},
	})
	pathMust(t, err)
	nw, err := tcnetwork.New(ctx)
	pathMust(t, err)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		if err := nw.Remove(cleanupCtx); err != nil {
			t.Errorf("remove fixture network: %v", err)
		}
	})
	dir := t.TempDir()
	for name, body := range map[string][]byte{
		"graph.json": graph, "upstream-ca.pem": []byte(root.CertPEM),
		"front.pem": []byte(front.CertPEM), "front.key": []byte(front.KeyPEM),
	} {
		pathMust(t, os.WriteFile(filepath.Join(dir, name), body, 0400))
	}
	id := pathDocker(t, ctx, "run", "-d", "--pull=never", "--name", "fixture-upstream-tls", "--network", nw.Name,
		"--mount", "type=bind,src="+dir+",dst=/fixture,readonly", "traefik:"+traefik.TraefikVersion,
		"--entrypoints.websecure.address=:443", "--providers.file.filename=/fixture/graph.json",
		"--providers.file.watch=false", "--global.checknewversion=false", "--log.level=DEBUG", "--accesslog=true")
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		pathDocker(t, cleanupCtx, "rm", "-f", id)
	})
	t.Cleanup(func() {
		logCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		t.Log(pathDocker(t, logCtx, "logs", id))
	})
	gatewayIP := pathDocker(t, ctx, "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", id)
	direct := net.JoinHostPort(gatewayIP, "443")
	gatewayState := func() string {
		return pathDocker(t, ctx, "inspect", "--format", "{{.ID}} {{.State.StartedAt}} {{.RestartCount}}", id)
	}
	started := gatewayState()
	if ports := pathDocker(t, ctx, "port", id); ports != "" {
		t.Fatalf("fixture gateway published ports: %s", ports)
	}
	t.Logf("fixed graph sha256=%x, Traefik %s no published ports, upstream %s", sha256.Sum256(graph), started, addr)

	eventually(t, "original trusted upstream returning its marker", 10*time.Second, func() bool {
		r, err := pathProbe(ctx, roots, direct, frontend, "/expected")
		return err == nil && r.status == http.StatusOK && r.body == "expected backend" && bytes.Equal(r.leaf, frontCert.Raw)
	})
	original.assert(t, expected, 1)
	original.close()

	other := startIngressUpstream(t, addr, leaf(root, replacement), "replacement backend")
	check := func(route string, status int, marker string) {
		t.Helper()
		r, err := pathProbe(ctx, roots, direct, frontend, route)
		pathMust(t, err)
		if r.status != status || (marker != "" && r.body != marker) || !bytes.Equal(r.leaf, frontCert.Raw) {
			t.Fatalf("%s: status=%d, expected %d and the fixture response", route, r.status, status)
		}
	}
	check("/expected", http.StatusInternalServerError, "")
	other.assert(t, expected, 0)
	t.Log("PASS same address and same graph: fresh TLS to the same-CA replacement sent no HTTP request")
	check("/replacement", http.StatusOK, "replacement backend")
	other.assert(t, replacement, 1)
	if other.hellos.Load() < 2 || other.connections.Load() < 2 {
		t.Fatal("replacement positive control did not use a second TLS connection")
	}
	other.close()

	untrusted := startIngressUpstream(t, addr, leaf(foreignRoot, expected), "untrusted backend")
	check("/expected", http.StatusInternalServerError, "")
	untrusted.assert(t, expected, 0)
	t.Log("PASS same SAN signed by a different CA: fresh TLS reached the listener but no HTTP handler ran")
	logs := pathDocker(t, ctx, "logs", id)
	if !strings.Contains(logs, "x509: certificate is valid for "+replacement+", not "+expected) ||
		!strings.Contains(logs, "x509: certificate signed by unknown authority") {
		t.Fatal("Traefik did not log both SAN and CA verification failures")
	}
	if after := gatewayState(); after != started {
		t.Fatalf("gateway was replaced or restarted: %s → %s", started, after)
	}
}

type ingressUpstreamFixture struct {
	addr                      string
	server                    *http.Server
	done                      chan struct{}
	connections, hellos, hits atomic.Int64
	sni                       atomic.Pointer[string]
}

func startIngressUpstream(t *testing.T, addr string, pair KeyPair, marker string) *ingressUpstreamFixture {
	t.Helper()
	cert, err := tls.X509KeyPair([]byte(pair.CertPEM), []byte(pair.KeyPEM))
	pathMust(t, err)
	ln, err := net.Listen("tcp", addr)
	pathMust(t, err)
	b := &ingressUpstreamFixture{addr: ln.Addr().String(), done: make(chan struct{})}
	b.server = &http.Server{
		ReadHeaderTimeout: 3 * time.Second,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, SessionTicketsDisabled: true,
			GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
				b.sni.Store(&hello.ServerName)
				b.hellos.Add(1)
				return &cert, nil
			}},
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				b.connections.Add(1)
			}
		},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b.hits.Add(1)
			_, _ = io.WriteString(w, marker)
		}),
	}
	go func() {
		defer close(b.done)
		if err := b.server.ServeTLS(ln, "", ""); !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve fixture upstream: %v", err)
		}
	}()
	t.Cleanup(b.close)
	return b
}

func (b *ingressUpstreamFixture) close() {
	_ = b.server.Close()
	<-b.done
}

func (b *ingressUpstreamFixture) assert(t *testing.T, name string, hits int64) {
	t.Helper()
	sni := b.sni.Load()
	if sni == nil || *sni != name || b.connections.Load() < 1 || b.hellos.Load() < 1 || b.hits.Load() != hits {
		t.Fatalf("SNI %s: unexpected upstream counters or SNI (accepted=%d TLS hellos=%d HTTP=%d)",
			name, b.connections.Load(), b.hellos.Load(), b.hits.Load())
	}
	t.Logf("upstream %s: SNI=%s accepted=%d TLS hellos=%d HTTP=%d", b.addr, *sni, b.connections.Load(), b.hellos.Load(), b.hits.Load())
}
