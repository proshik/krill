//go:build integration

package link

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func PairedTrafficFixture(t *testing.T) (*Service, *pgxpool.Pool, func(int64), func() *Service) {
	t.Helper()
	relay, client, _ := pairedPair(t)
	kp, err := NewSelfSigned(testDest, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tlsCert(kp)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/traffic-check" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, "isolated HTTPS endpoint")
	}))
	endpoint.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	endpoint.StartTLS()
	t.Cleanup(endpoint.Close)
	relayDialsTo(relay, endpoint.Listener.Addr().String())
	dest := Destination{Host: testDest, Port: 443}
	if err := relay.svc.AddDestination(t.Context(), dest); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the peer to receive the test destination", 10*time.Second, func() bool {
		ds, ok := client.svc.client.RelayDestinations()
		return ok && slices.Contains(ds, dest)
	})
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(kp.CertPEM)) {
		t.Fatal("invalid test HTTPS root")
	}
	request := func(serviceID int64) {
		t.Helper()
		transport := &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig:   &tls.Config{RootCAs: roots},
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				stream, _, err := client.svc.client.OpenEgress(ctx, dest, serviceID)
				return stream, err
			},
		}
		defer transport.CloseIdleConnections()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+testDest+"/traffic-check", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := (&http.Client{Transport: transport, Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK || string(body) != "isolated HTTPS endpoint" {
			t.Fatalf("HTTPS through Link: status %d, body %q, error %v", resp.StatusCode, body, err)
		}
		peer, err := relay.svc.store.q.ListLinkPeers(t.Context())
		if err != nil || len(peer) != 1 {
			t.Fatalf("paired peer unavailable: %v", err)
		}
		// Include TLS close bytes before handing control back to the sampler.
		eventually(t, "the HTTPS stream to finish", 5*time.Second, func() bool {
			session, ok := relay.svc.relay.reg.live(peer[0].ID).(*relaySession)
			return ok && session.streams.Load() == 0
		})
	}
	pool := relay.svc.store.pool
	return relay.svc, pool, request, func() *Service {
		relay.svc.Close()
		return startInstall(t, pool, freePort(t)).svc
	}
}
