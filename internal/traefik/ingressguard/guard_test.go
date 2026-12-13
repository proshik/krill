package krillingressguard

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIngressGuard(t *testing.T) {
	const host = "hook.example.test"
	const other = "other.example.test"
	key := strings.Repeat("k", 64)
	nonce := strings.Repeat("1", 32)
	h, err := New(t.Context(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(NonceHeader) != "" {
			t.Error("gateway probe header reached the application")
		}
		w.WriteHeader(http.StatusOK)
	}), &Config{Host: host, Generation: "live", Key: key}, "guard")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, sni, host, challenge string
		status                     int
	}{
		{"ordinary ingress", host, host, "", 200},
		{"direct other", other, other, "", 200},
		{"different authority", host, other, "", 421},
		{"invalid proof request", host, host, nonce + ".invalid", 200},
		{"authenticated proof", host, host, nonce + "." + Sign(key, "request", nonce, host, ""), 204},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "https://"+tc.host+"/", nil)
			r.TLS = &tls.ConnectionState{ServerName: tc.sni}
			r.Header.Set(NonceHeader, tc.challenge)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("got %d, want %d", w.Code, tc.status)
			}
			if w.Code == 204 && (w.Header().Get(GenerationHeader) != "live" || w.Header().Get(ProofHeader) != Sign(key, "response", nonce, host, "live")) {
				t.Fatal("missing generation or signed proof")
			}
			if w.Code != 204 && w.Header().Get(ProofHeader) != "" {
				t.Fatal("proof leaked on a normal or refused request")
			}
		})
	}
}

func TestDrainProofRequiresReplacedTargetAndNoOldRequest(t *testing.T) {
	f := &fixedRoutes{cfg: Config{Host: "hook.example.test", Generation: "live", Key: strings.Repeat("k", 64), RouteDir: t.TempDir()},
		inFlight: &inFlight{active: make(map[string]int)}}
	const old = "helper-aaaaaaaaaaaaaaaaaaaaaaaaaa.ingress.invalid"
	const newName = "helper-bbbbbbbbbbbbbbbbbbbbbbbbbb.ingress.invalid"
	set := func(name, signedSlot string) {
		value := Target{Addr: "10.9.1.2:8443", Name: name, Until: time.Now().Add(RouteLifetime).UnixNano()}
		value.Seal = value.Signature(f.cfg.Key, f.cfg.Host, signedSlot)
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.cfg.RouteDir, "active.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	witness := func(want int) {
		t.Helper()
		op := "drain:" + old
		nonce := strings.Repeat("1", 32)
		r := httptest.NewRequest(http.MethodGet, "https://"+f.cfg.Host+"/", nil)
		r.Header.Set(OperationHeader, op)
		r.Header.Set(NonceHeader, nonce+"."+Sign(f.cfg.Key, "request/"+op, nonce, f.cfg.Host, ""))
		w := httptest.NewRecorder()
		f.serve(w, r)
		if w.Code != want || (want == 204 && w.Header().Get(ProofHeader) != Sign(f.cfg.Key, "response/"+op, nonce, f.cfg.Host, "live")) {
			t.Fatalf("drain witness returned %d, want %d and a proof only on success", w.Code, want)
		}
	}
	set(old, "active")
	witness(http.StatusServiceUnavailable)
	set(newName, "candidate")
	witness(http.StatusServiceUnavailable)
	set(newName, "active")
	f.active[old] = 1
	witness(http.StatusServiceUnavailable)
	delete(f.active, old)
	witness(http.StatusNoContent)
}

func TestFixedProbeUsesHTTPSForwardingAndReservedALPN(t *testing.T) {
	const host = "hook.example.test"
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	fixture.Close()
	pair, cert := fixture.TLS.Certificates[0], fixture.Certificate()
	backend, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{pair},
		NextProtos: []string{BackendProbeALPN}, ClientAuth: tls.RequireAnyClientCert})
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	go func() {
		c, err := backend.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(time.Second))
		r, err := http.ReadRequest(bufio.NewReader(c))
		if err != nil {
			return
		}
		defer r.Body.Close()
		state := c.(*tls.Conn).ConnectionState()
		status := "200 OK"
		if r.Host != host || r.Header.Get("X-Forwarded-Host") != host || r.Header.Get("X-Forwarded-Proto") != "https" ||
			state.NegotiatedProtocol != BackendProbeALPN || len(state.PeerCertificates) != 1 {
			status = "307 Temporary Redirect"
		}
		_, _ = fmt.Fprintf(c, "HTTP/1.1 %s\r\nContent-Length: 0\r\n\r\n", status)
	}()
	f := fixedRoutes{cfg: Config{Host: host}, pair: pair}
	target := Target{Addr: backend.Addr().String(), Name: cert.DNSNames[0], CA: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))}
	if !f.probe(t.Context(), target) {
		t.Fatal("authenticated readiness probe did not reproduce HTTPS scheme and host semantics")
	}
}

func TestClosedDrainRequiresAbsentSelectionAndNoRequests(t *testing.T) {
	dir := t.TempDir()
	f := &fixedRoutes{cfg: Config{Host: "hook.example.test", Generation: "live", Key: strings.Repeat("k", 64), RouteDir: dir},
		inFlight: &inFlight{active: make(map[string]int)}}
	nonce := strings.Repeat("1", 32)
	request := func(op string, signed bool, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "https://"+f.cfg.Host+"/", nil)
		if signed {
			r.Header.Set(OperationHeader, op)
			purpose := "request"
			if op != "" {
				purpose += "/" + op
			}
			r.Header.Set(NonceHeader, nonce+"."+Sign(f.cfg.Key, purpose, nonce, f.cfg.Host, ""))
		}
		w := httptest.NewRecorder()
		f.serve(w, r)
		proof := w.Header().Get(ProofHeader)
		if w.Code != want || (want == 204 && proof != Sign(f.cfg.Key, "response/"+op, nonce, f.cfg.Host, "live")) || (want != 204 && proof != "") {
			t.Fatalf("closed drain: status=%d, proof present=%t; want status=%d", w.Code, proof != "", want)
		}
	}
	active := filepath.Join(dir, "active.json")
	if err := os.WriteFile(active, []byte("not a signed target"), 0600); err != nil {
		t.Fatal(err)
	}
	request("drain-closed", true, http.StatusServiceUnavailable)
	request("draining", true, http.StatusServiceUnavailable)
	if err := os.Remove(active); err != nil {
		t.Fatal(err)
	}
	f.active["old-connection"] = 1
	request("drain-closed", true, http.StatusServiceUnavailable)
	request("draining", true, http.StatusNoContent)
	request("draining", false, http.StatusServiceUnavailable)
	delete(f.active, "old-connection")
	request("drain-closed", true, http.StatusNoContent)
	ref := Target{Addr: "10.9.1.2:8443", Name: "helper-aaaaaaaaaaaaaaaaaaaaaaaaaa.ingress.invalid", Until: time.Now().Add(RouteLifetime).UnixNano()}
	ref.Seal = ref.Signature(f.cfg.Key, f.cfg.Host, "active")
	encoded, err := json.Marshal(ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(active, encoded, 0600); err != nil {
		t.Fatal(err)
	}
	request("", true, http.StatusServiceUnavailable)
}
