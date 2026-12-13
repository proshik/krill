//go:build integration

package traefik

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

const ingressFixtureHost = "hooks.example.test"

// TestIngressACMEWithoutChallengeOnRealTraefik checks the gateway contract
// independently of Link. It does not ask a CA to issue a certificate. The
// relay must pass TLS through to the client gateway, whose ACME handler (not
// its working HTTPS router) must refuse an attempt with no active challenge.
func TestIngressACMEWithoutChallengeOnRealTraefik(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	nw, err := network.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := nw.Remove(ctx); err != nil {
			t.Error(err)
		}
	})
	backend, err := testcontainers.Run(ctx, "nginx:alpine",
		network.WithNetwork([]string{"ingress-app"}, nw),
		testcontainers.WithFiles(testcontainers.ContainerFile{
			Reader:            strings.NewReader(`events {} http { server { listen 80; return 200 "fixture-webhook"; } }`),
			ContainerFilePath: "/etc/nginx/nginx.conf", FileMode: 0644,
		}), testcontainers.WithWaitStrategy(wait.ForLog("Configuration complete")))
	testcontainers.CleanupContainer(t, backend)
	if err != nil {
		t.Fatal(err)
	}
	const app = `{"http":{"routers":{"app":{"rule":%q,"entryPoints":["websecure"],"service":"app","tls":{"certResolver":"le-alpn"}}},"services":{"app":{"loadBalancer":{"servers":[{"url":"http://ingress-app"}]}}}}}`
	const passthrough = `{"tcp":{"routers":{"app":{"rule":%q,"entryPoints":["websecure"],"service":"app","tls":{"passthrough":true}}},"services":{"app":{"loadBalancer":{"servers":[{"address":"client-gateway:443"}]}}}}}`
	clientGateway, clientAddr := ingressFixtureGateway(t, ctx, nw, "client-gateway", fmt.Sprintf(app, "Host(`"+ingressFixtureHost+"`)"), true)
	_, relayAddr := ingressFixtureGateway(t, ctx, nw, "relay-gateway", fmt.Sprintf(passthrough, "HostSNI(`"+ingressFixtureHost+"`)"), false)

	direct := ingressFixtureHTTPS(t, ctx, clientAddr)
	forwarded := ingressFixtureHTTPS(t, ctx, relayAddr)
	if !bytes.Equal(direct, forwarded) {
		t.Fatal("direct and relayed HTTPS did not present the same client gateway certificate")
	}
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	conn, err := tls.DialWithDialer(dialer, "tcp", relayAddr, &tls.Config{
		ServerName: ingressFixtureHost, NextProtos: []string{"acme-tls/1"},
		InsecureSkipVerify: true, MinVersion: tls.VersionTLS12, //nolint:gosec // observe TLS of disposable gateways without a CA
	})
	if err == nil {
		protocol := conn.ConnectionState().NegotiatedProtocol
		conn.Close()
		t.Fatalf("ACME handshake accepted without a challenge (negotiated %q)", protocol)
	}
	logs, err := clientGateway.Logs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	all, err := io.ReadAll(logs)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(all, []byte("TLS: no certificate for TLSALPN challenge: "+ingressFixtureHost)) {
		t.Fatalf("TLS refusal did not reach the client gateway's ACME handler")
	}
	t.Log("ordinary direct and relayed HTTPS presented the same certificate and served the fixture")
	t.Log("TLS-ALPN reached the client gateway's ACME handler and was refused without an active challenge")
}

func ingressFixtureGateway(t *testing.T, ctx context.Context, nw *testcontainers.DockerNetwork, alias, config string, alpn bool) (testcontainers.Container, string) {
	t.Helper()
	args := []string{"--providers.file.filename=/tmp/routes.json", "--log.level=DEBUG"}
	for _, arg := range TraefikSpec(nil, AcmeConfig{Email: "fixture@example.test", TLSALPN: alpn}, PanelProvider{}).Args {
		if strings.HasPrefix(arg, "--entrypoints.") || strings.HasPrefix(arg, "--certificatesresolvers.") {
			args = append(args, strings.Replace(arg, "/letsencrypt/", "/tmp/", 1))
		}
	}
	// Override both resolvers before starting. The only CA address configured
	// is inside each disposable gateway; no packets can go to a real CA.
	args = append(args, "--certificatesresolvers.le.acme.caserver=https://127.0.0.1:9/directory")
	if alpn {
		args = append(args, "--certificatesresolvers.le-alpn.acme.caserver=https://127.0.0.1:9/directory")
	}
	gw, err := testcontainers.Run(ctx, "traefik:"+TraefikVersion,
		network.WithNetwork([]string{alias}, nw), testcontainers.WithCmd(args...),
		testcontainers.WithFiles(testcontainers.ContainerFile{
			Reader: strings.NewReader(config), ContainerFilePath: "/tmp/routes.json", FileMode: 0644,
		}), testcontainers.WithExposedPorts("443/tcp"), testcontainers.WithWaitStrategy(wait.ForListeningPort("443/tcp")))
	testcontainers.CleanupContainer(t, gw)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := gw.PortEndpoint(ctx, "443/tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	return gw, addr
}

func ingressFixtureHTTPS(t *testing.T, ctx context.Context, addr string) []byte {
	t.Helper()
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}, //nolint:gosec // test gateway's default cert
	}
	defer tr.CloseIdleConnections()
	var status int
	c := &http.Client{Transport: tr, Timeout: 3 * time.Second}
	deadline := time.Now().Add(15 * time.Second)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+ingressFixtureHost+"/webhook", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.Do(req)
		if err == nil {
			status = resp.StatusCode
			body, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr == nil && resp.StatusCode == http.StatusOK && string(body) == "fixture-webhook" {
				return resp.TLS.PeerCertificates[0].Raw
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("ordinary HTTPS never reached the fixture: last status %d, error %v", status, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestRealTraefikSharedHostTLSOptionsMustAgree characterizes the pinned
// gateway's TLS policy selection. A later ingress implementation cannot rely
// on an isolated TLS option being in effect during an app-by-app label update.
func TestRealTraefikSharedHostTLSOptionsMustAgree(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	nw, err := network.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := nw.Remove(ctx); err != nil {
			t.Error(err)
		}
	})
	const shared = `{
		"tls":{"options":{"isolated":{"minVersion":"VersionTLS13"}}},
		"http":{"routers":{
			"one":{"rule":%q,"entryPoints":["websecure"],"service":"discard","tls":{"options":"isolated"}},
			"two":{"rule":%q,"entryPoints":["websecure"],"service":"discard","tls":%s}},
		"services":{"discard":{"loadBalancer":{"servers":[{"url":"http://127.0.0.1:9"}]}}}}
	}`
	for _, tc := range []struct {
		name       string
		secondTLS  string
		wantLegacy bool
	}{
		{"all-paths-current", `{"options":"isolated"}`, false},
		{"one-path-stale", `{}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hostRule := "Host(`" + ingressFixtureHost + "`) && "
			cfg := fmt.Sprintf(shared, hostRule+"PathPrefix(`/one`)", hostRule+"PathPrefix(`/two`)", tc.secondTLS)
			_, addr := ingressFixtureGateway(t, ctx, nw, tc.name, cfg, false)
			transport := &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
				},
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13}, //nolint:gosec // fixture gateway's default cert
			}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
			// A 502 from each route's deliberately unreachable local service
			// proves the two HTTPS routers are both present on this gateway.
			deadline := time.Now().Add(15 * time.Second)
			for _, path := range []string{"/one", "/two"} {
				for {
					resp, err := client.Get("https://" + ingressFixtureHost + path)
					if err == nil {
						resp.Body.Close()
						if resp.StatusCode == http.StatusBadGateway {
							break
						}
					}
					if time.Now().After(deadline) {
						t.Fatalf("fixture path %s never became ready: %v", path, err)
					}
					time.Sleep(100 * time.Millisecond)
				}
			}
			conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", addr, &tls.Config{
				ServerName: ingressFixtureHost, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12,
				InsecureSkipVerify: true, //nolint:gosec // observe the TLS version selected by a lab gateway
			})
			if err == nil {
				conn.Close()
			}
			if gotLegacy := err == nil; gotLegacy != tc.wantLegacy {
				t.Fatalf("TLS 1.2 accepted = %t, want %t (err %v)", gotLegacy, tc.wantLegacy, err)
			}
			t.Logf("TLS 1.2 accepted with both routes loaded: %t", err == nil)
		})
	}
}
