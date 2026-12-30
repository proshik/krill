package client

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLinkWriteRequiresAcknowledgment(t *testing.T) {
	for _, tc := range []struct {
		status           int
		ordinary, egress string
	}{
		{200, `{"status":`, `{"pending":`},
		{200, `null`, `null`},
		{200, `{"status":"ok","Status":"ok"}`, `{"pending":true,"pending":false}`},
		{200, `{"status":"ok"}{}`, `{"pending":false}{}`},
		{200, `{"status":"pending"}`, `{}`},
		{201, `{"status":"ok"}`, `{"pending":false}`},
		{204, ``, ``},
		{307, ``, ``},
		{408, `fixture-canary`, `fixture-canary`},
		{502, `fixture-canary`, `fixture-canary`},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.status == 307 {
				w.Header().Set("Location", "/fixture-canary")
			}
			w.WriteHeader(tc.status)
			switch {
			case r.Method == http.MethodPut && r.URL.Path == "/api/v1/link/destinations":
				_, _ = fmt.Fprint(w, tc.ordinary)
			case r.Method == http.MethodPut && r.URL.Path == "/api/v1/apps/10/egress":
				_, _ = fmt.Fprint(w, tc.egress)
			default:
				t.Error("unexpected mutation route or redirect")
			}
		}))
		c, err := New(srv.URL, "fixture", "test")
		if err != nil {
			t.Fatal(err)
		}
		changes := c.SetLinkDestinations(t.Context(), []string{})
		_, egress := c.SetAppEgress(t.Context(), "10", []string{})
		srv.Close()
		for _, err := range []error{changes, egress} {
			if !errors.Is(err, ErrLinkOutcomeUnknown) || strings.Contains(err.Error(), "fixture-canary") {
				t.Errorf("HTTP %d: ambiguous write was accepted, misclassified or disclosed data", tc.status)
			}
		}
	}
}

func TestLinkAppExactRefProbeRejectsIncompleteIdentity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/whoami" {
			t.Error("sent an app request without a complete exact-reference probe")
		}
		w.Header().Set("Krill-App-References", "exact")
		_, _ = fmt.Fprint(w, `null`)
	}))
	defer srv.Close()
	c, err := New(srv.URL, "fixture", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.AppLink(t.Context(), "team/./example"); !errors.Is(err, errLinkInvalidReply) {
		t.Fatalf("unexpected exact-reference probe result: %v", err)
	}
}

func TestLinkPairTransportRefusesUnsafeResponses(t *testing.T) {
	const canary = "synthetic-sensitive-response-marker"
	const host = "link.example.test"
	ca := strings.Repeat("a", 64)
	var forwards atomic.Int32
	trap := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { forwards.Add(1) }))
	defer trap.Close()
	valid := fixtureInvitation(t, host, 443, ca, canary)
	for _, tt := range []struct {
		name              string
		issueStatus       int
		issueBody         string
		redeemBody        string
		wantRedeems       int32
		wantAlreadyPaired bool
	}{
		{"redirect", 307, canary, "", 0, false},
		{"invalid json", 200, canary, "", 0, false},
		{"duplicate issuance field", 200, `{"expires_at":null,` + valid[1:], "", 0, false},
		{"wrong port", 200, fixtureInvitation(t, host, 8443, ca, canary), "", 0, false},
		{"wrong CA", 200, fixtureInvitation(t, host, 443, strings.Repeat("b", 64), canary), "", 0, false},
		{"already paired", 200, valid, "", 1, true},
		{"duplicate redemption ack", 200, valid, `{"status":"ok","status":"ok"}`, 1, false},
		{"trailing redemption ack", 200, valid, `{"status":"ok"}{}`, 1, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var issue, redeem atomic.Int32
			r := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodPost || req.URL.Path != "/api/v1/link/pairing-codes" {
					t.Error("unexpected relay route")
				}
				issue.Add(1)
				if tt.issueStatus == 307 {
					w.Header().Set("Location", trap.URL+"/"+canary)
				}
				w.WriteHeader(tt.issueStatus)
				_, _ = fmt.Fprint(w, tt.issueBody)
			}))
			defer r.Close()
			c := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodPost || req.URL.Path != "/api/v1/link/pair" {
					t.Error("unexpected client route")
				}
				redeem.Add(1)
				var body struct{ Code string }
				var expected struct{ Code string }
				if json.Unmarshal([]byte(tt.issueBody), &expected) != nil || json.NewDecoder(req.Body).Decode(&body) != nil || expected.Code == "" || body.Code != expected.Code {
					t.Error("credential was not preserved on the protected wire")
				}
				if tt.redeemBody != "" {
					_, _ = fmt.Fprint(w, tt.redeemBody)
					return
				}
				w.WriteHeader(409)
				_, _ = fmt.Fprintf(w, `{"code":"already_paired","message":%q,"request_id":%q}`, canary, canary)
			}))
			defer c.Close()
			newClient := func(s *httptest.Server) *LinkPairClient {
				t.Helper()
				pc, err := NewLinkPairClient(s.URL, "fixture", "test")
				if err != nil {
					t.Fatal(err)
				}
				roots := x509.NewCertPool()
				roots.AddCert(s.Certificate())
				pc.http.Transport.(*http.Transport).TLSClientConfig.RootCAs = roots
				return pc
			}
			var verifies int
			err := newClient(r).PairWith(t.Context(), newClient(c), "peer-a", host, ca, func(context.Context, time.Time) error { verifies++; return nil })
			if err == nil || strings.Contains(err.Error(), canary) || strings.Contains(err.Error(), trap.URL) {
				t.Fatal("invalid response succeeded or disclosed raw diagnostic data")
			}
			var apiErr *APIError
			if tt.wantAlreadyPaired {
				if !errors.As(err, &apiErr) || apiErr.Code != "already_paired" {
					t.Error("lost already-paired classification")
				}
			} else if !errors.Is(err, ErrLinkOutcomeUnknown) {
				t.Error("an uncertain issuance was not classified as unknown")
			}
			if issue.Load() != 1 || redeem.Load() != tt.wantRedeems || forwards.Load() != 0 || verifies != int(tt.wantRedeems) {
				t.Errorf("unexpected issue/redeem/redirect/verify requests: %d/%d/%d/%d", issue.Load(), redeem.Load(), forwards.Load(), verifies)
			}
		})
	}
}

func fixtureInvitation(t *testing.T, host string, port int, ca, marker string) string {
	t.Helper()
	envelope := fmt.Sprintf(`{"addr":%q,"sni":%q,"ca_sha256":%q,"secret":%q}`, fmt.Sprintf("%s:%d", host, port), host, ca, marker)
	return fmt.Sprintf(`{"code":%q,"expires_at":%q}`, "krl1_"+base64.RawURLEncoding.EncodeToString([]byte(envelope)), time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano))
}
