package server_test

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/link"
)

func linkOperatorToken(t *testing.T, e *linkEnv, email string) (string, int64) {
	t.Helper()
	_, _, org := nodesOrg(t, e.q, e.orgSvc, email, "Link operator org")
	u, err := e.q.GetUserByEmail(t.Context(), email)
	if err != nil {
		t.Fatal(err)
	}
	return issueAPIToken(t, e.q, u.ID, org, api.Level("operator")), org
}

func TestLinkAPIPairingUsesOneTimeCodesWithoutReplacingPair(t *testing.T) {
	relay := newLinkServer(t, "198.51.100.10", withLinkAPI)
	rtoken, _ := linkOperatorToken(t, relay, "relay@example.test")
	if err := relay.link.SetRelay(t.Context(), "link.example.com"); err != nil {
		t.Fatal(err)
	}
	rcall := linkMCP(t, relay, rtoken)
	const issue = `{"peer_name":"client-a"}`
	res := linkREST(relay, rtoken, "POST", "/link/pairing-codes", issue)
	if res.Code != 200 || res.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("REST issuance: HTTP %d, cache %q", res.Code, res.Header().Get("Cache-Control"))
	}
	repeat, failed := rcall("krill_link_pairing_code", issue)
	if failed {
		t.Fatal("MCP repeat issuance failed")
	}
	independent, failed := rcall("krill_link_pairing_code", `{"peer_name":"client-b"}`)
	if failed {
		t.Fatal("MCP issuance for the second peer failed")
	}
	type issuance struct {
		Code      string    `json:"code"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	var codes [3]issuance
	for i, raw := range []string{res.Body.String(), repeat, independent} {
		if err := json.Unmarshal([]byte(raw), &codes[i]); err != nil || codes[i].Code == "" || codes[i].ExpiresAt.IsZero() {
			t.Fatal("issuance returned an invalid result")
		}
	}
	if codes[0].Code == codes[1].Code {
		t.Fatal("issuance replay returned the old code")
	}
	dialAddr := localLinkAPIGateway(t, relay)
	var pairInputs [len(codes)]string
	for i, result := range codes {
		code, err := link.DecodeCode(result.Code)
		if err != nil || code.Addr != "link.example.com:443" {
			t.Fatal("issued code does not address the relay")
		}
		var storedExpiry time.Time
		if err := relay.pool.QueryRow(t.Context(), `SELECT expires_at FROM link_pairing_codes WHERE secret_sha256=$1`, link.SecretSHA256(code.Secret)).Scan(&storedExpiry); err != nil || !storedExpiry.Equal(result.ExpiresAt) {
			t.Fatal("response did not contain the database expiry")
		}
		status, failed := rcall("krill_link_status", `{}`)
		if failed || strings.Contains(status, code.Secret) || strings.Contains(status, result.Code) || strings.Contains(status, link.SecretSHA256(code.Secret)) {
			t.Fatal("pairing material escaped through status")
		}
		// The API always uses the real relay host on 443. This fixture runs a
		// gateway on a free loopback port; leave the code's SNI and pin intact.
		code.Addr = dialAddr
		pairInputs[i] = `{"code":` + strconv.Quote(code.Encode()) + `}`
	}
	client := newLinkServer(t, "198.51.100.10", withLinkAPI)
	ctoken, _ := linkOperatorToken(t, client, "client@example.test")
	if err := client.link.SetClient(t.Context()); err != nil {
		t.Fatal(err)
	}
	ccall := linkMCP(t, client, ctoken)
	if res := linkREST(client, ctoken, "POST", "/link/pair", pairInputs[0]); res.Code != 200 {
		t.Fatalf("real REST pairing: HTTP %d", res.Code)
	}
	paired, err := client.link.Settings(t.Context())
	if err != nil || paired.ClientCert == nil || !paired.PairedAt.Valid {
		t.Fatal("pairing did not persist")
	}
	for _, input := range pairInputs { // original, reissued, and independent live code
		res := linkREST(client, ctoken, "POST", "/link/pair", input)
		if res.Code != 409 {
			t.Errorf("already paired: HTTP %d", res.Code)
		} else {
			assertAPIErrorCode(t, res, "already_paired")
		}
		if text, failed := ccall("krill_link_pair", input); !failed || !strings.HasPrefix(text, "already_paired:") {
			t.Error("MCP did not report already_paired")
		}
	}
	after, err := client.link.Settings(t.Context())
	if err != nil || after.ClientCert == nil || *after.ClientCert != *paired.ClientCert || after.PairedAt != paired.PairedAt {
		t.Error("pairing replay replaced the active pair")
	}
	var consumed, peers int
	if err := relay.pool.QueryRow(t.Context(), `SELECT count(*) FROM link_pairing_codes WHERE used_at IS NOT NULL`).Scan(&consumed); err != nil || consumed != 1 {
		t.Fatalf("want exactly one consumed code, got %d (%v)", consumed, err)
	}
	if err := relay.pool.QueryRow(t.Context(), `SELECT count(*) FROM link_peers`).Scan(&peers); err != nil || peers != 1 {
		t.Fatalf("want exactly one peer, got %d (%v)", peers, err)
	}
	if res := linkREST(client, ctoken, "POST", "/link/unpair", ""); res.Code != 200 {
		t.Fatalf("unpair: HTTP %d", res.Code)
	}
	if text, failed := ccall("krill_link_pair", pairInputs[0]); !failed || !strings.HasPrefix(text, "conflict: relay refused pairing: refused") {
		t.Fatal("an unpaired client could redeem the used code again")
	}
	if _, failed := ccall("krill_link_pair", pairInputs[2]); failed {
		t.Fatal("the independent second code was not usable after explicit unpair")
	}
	if err := relay.pool.QueryRow(t.Context(), `SELECT count(*) FROM link_pairing_codes WHERE used_at IS NOT NULL AND peer_name='client-b'`).Scan(&consumed); err != nil || consumed != 1 {
		t.Fatal("the second peer's code was not consumed by the explicit pairing")
	}
}

// localLinkAPIGateway models the existing gateway's PROXY v2 and mutual TLS
// hop. The original pairing connection traverses the real relay listener;
// both TLS handshakes and all pairing protocol checks run in production code.
func localLinkAPIGateway(t *testing.T, relay *linkEnv) string {
	t.Helper()
	local, err := link.NewStore(relay.pool).Local(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	gatewayCert, err := tls.X509KeyPair([]byte(local.Gateway.CertPEM), []byte(local.Gateway.KeyPEM))
	if err != nil {
		t.Fatal("invalid gateway certificate fixture")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(local.Listener.CertPEM)) {
		t.Fatal("invalid listener certificate fixture")
	}
	config := &tls.Config{ServerName: link.ListenerServerName, RootCAs: roots, Certificates: []tls.Certificate{gatewayCert}, MinVersion: tls.VersionTLS13}
	port, err := relay.link.ActivePort(t.Context())
	if err != nil || port == 0 {
		t.Fatal("relay listener is not active")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var work sync.WaitGroup
	work.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			work.Go(func() {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				up, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
				if err != nil {
					return
				}
				defer up.Close()
				_ = up.SetDeadline(time.Now().Add(10 * time.Second))
				src := netip.MustParseAddrPort(c.RemoteAddr().String())
				dst := netip.MustParseAddrPort(c.LocalAddr().String())
				if _, err := up.Write(link.EncodeProxyHeader(src, dst)); err != nil {
					return
				}
				tc := tls.Client(up, config)
				if err := tc.Handshake(); err != nil {
					return
				}
				done := make(chan struct{})
				go func() { _, _ = io.Copy(tc, c); _ = tc.CloseWrite(); close(done) }()
				_, _ = io.Copy(c, tc)
				_ = c.Close()
				<-done
			})
		}
	})
	t.Cleanup(func() { _ = ln.Close(); work.Wait() })
	return ln.Addr().String()
}
