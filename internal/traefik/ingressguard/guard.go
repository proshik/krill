// Package krillingressguard is the local Traefik middleware for paired ingress.
package krillingressguard

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const Module = "krillingressguard"
const NonceHeader = "X-Krill-Ingress-Nonce"
const ProofHeader = "X-Krill-Ingress-Proof"
const GenerationHeader = "X-Krill-Ingress-Generation"
const OperationHeader = "X-Krill-Ingress-Operation"

const RouteLifetime = 4 * time.Second
const BackendProbeALPN = "krill-backend-probe/1"

type Config struct {
	Host       string `json:"host"`
	Generation string `json:"generation"`
	Key        string `json:"key"`
	RouteDir   string `json:"routeDir,omitempty"`
	CertFile   string `json:"certFile,omitempty"`
	KeyFile    string `json:"keyFile,omitempty"`
}

func CreateConfig() *Config { return &Config{} }

func Sign(key, purpose, nonce, host, generation string) string {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte(purpose + "\n" + nonce + "\n" + host + "\n" + generation))
	return hex.EncodeToString(mac.Sum(nil))
}

func New(_ context.Context, next http.Handler, config *Config, _ string) (http.Handler, error) {
	if config.Host == "" || config.Generation == "" || len(config.Key) < 32 {
		return nil, errors.New("ingress guard needs a host, generation and proof key")
	}
	cfg := *config
	var fixed *fixedRoutes
	if cfg.RouteDir != "" {
		var pair tls.Certificate
		if cfg.CertFile != "" || cfg.KeyFile != "" {
			var err error
			pair, err = tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
			if err != nil {
				return nil, errors.New("cannot load fixed ingress gateway identity")
			}
		}
		flights, _ := fixedFlights.LoadOrStore(cfg.RouteDir+"\x00"+cfg.Key, &inFlight{active: make(map[string]int)})
		fixed = &fixedRoutes{cfg: cfg, pair: pair, inFlight: flights.(*inFlight)}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && strings.EqualFold(r.TLS.ServerName, cfg.Host) {
			if !strings.EqualFold(r.Host, cfg.Host) {
				w.WriteHeader(http.StatusMisdirectedRequest)
				return
			}
			if fixed != nil {
				fixed.serve(w, r)
				return
			}
			nonce, tag, ok := strings.Cut(r.Header.Get(NonceHeader), ".")
			if ok && len(nonce) == 32 && hmac.Equal([]byte(tag), []byte(Sign(cfg.Key, "request", nonce, cfg.Host, ""))) {
				w.Header().Set(GenerationHeader, cfg.Generation)
				w.Header().Set(ProofHeader, Sign(cfg.Key, "response", nonce, cfg.Host, cfg.Generation))
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		r.Header.Del(NonceHeader)
		r.Header.Del(OperationHeader)
		next.ServeHTTP(w, r)
	}), nil
}

type Target struct {
	Addr, Name, CA string
	Until          int64
	Seal           string
	Credential     string `json:",omitempty"`
}

func (t Target) Signature(key, host, slot string) string {
	t.Seal = ""
	body, _ := json.Marshal(t)
	return Sign(key, "fixed-target/"+slot, string(body), host, "")
}

var fixedFlights sync.Map

type inFlight struct {
	mu      sync.Mutex
	active  map[string]int
	pending map[string]int
}

type fixedRoutes struct {
	cfg  Config
	pair tls.Certificate
	*inFlight
}

func (f *fixedRoutes) target(slot string) (Target, error) {
	var t Target
	data, err := os.ReadFile(filepath.Join(f.cfg.RouteDir, slot+".json"))
	if err != nil || len(data) > 16<<10 || json.Unmarshal(data, &t) != nil || !hmac.Equal([]byte(t.Seal), []byte(t.Signature(f.cfg.Key, f.cfg.Host, slot))) {
		return t, errors.New("unknown ingress route target")
	}
	addr, err := netip.ParseAddrPort(t.Addr)
	now := time.Now()
	if err != nil || !addr.Addr().Is4() || !addr.Addr().IsPrivate() || addr.Port() != 8443 ||
		!strings.HasPrefix(t.Name, "helper-") || !strings.HasSuffix(t.Name, ".ingress.invalid") ||
		!now.Before(time.Unix(0, t.Until)) || time.Unix(0, t.Until).After(now.Add(RouteLifetime)) {
		return t, errors.New("expired or invalid ingress route target")
	}
	return t, nil
}

func CredentialPaths(id string) (string, string) {
	prefix := filepath.Join("tls", id)
	return filepath.Join(prefix, "gateway.pem"), filepath.Join(prefix, "gateway.key")
}

func (f *fixedRoutes) credential(id string) (tls.Certificate, error) {
	if id == "" && len(f.pair.Certificate) != 0 {
		return f.pair, nil
	}
	decoded, err := hex.DecodeString(id)
	if err != nil || len(decoded) != sha256.Size || hex.EncodeToString(decoded) != id {
		return tls.Certificate{}, errors.New("invalid fixed ingress credential identity")
	}
	cert, key := CredentialPaths(id)
	root := filepath.Dir(f.cfg.RouteDir)
	pair, err := tls.LoadX509KeyPair(filepath.Join(root, cert), filepath.Join(root, key))
	if err != nil || len(pair.Certificate) != 1 {
		return tls.Certificate{}, errors.New("cannot load selected fixed ingress credential")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	sum := sha256.Sum256(pair.Certificate[0])
	now := time.Now()
	if err != nil || hex.EncodeToString(sum[:]) != id || now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		return tls.Certificate{}, errors.New("invalid selected fixed ingress credential")
	}
	return pair, nil
}

func (f *fixedRoutes) transport(t Target) (*http.Transport, error) {
	pair, err := f.credential(t.Credential)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(t.CA)) {
		return nil, errors.New("invalid ingress helper issuer")
	}
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	return &http.Transport{DisableKeepAlives: true, TLSHandshakeTimeout: 3 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		},
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots,
			ServerName: t.Name, Certificates: []tls.Certificate{pair}}}, nil
}

func (f *fixedRoutes) serve(w http.ResponseWriter, r *http.Request) {
	op := r.Header.Get(OperationHeader)
	nonce, tag, signed := strings.Cut(r.Header.Get(NonceHeader), ".")
	r.Header.Del(NonceHeader)
	r.Header.Del(OperationHeader)
	purpose := "request"
	if op != "" {
		purpose += "/" + op
	}
	if signed && len(nonce) == 32 && hmac.Equal([]byte(tag), []byte(Sign(f.cfg.Key, purpose, nonce, f.cfg.Host, ""))) {
		f.witness(w, r, op, nonce)
		return
	}
	// Selection and the in-flight count must share a lock with the drain proof.
	f.mu.Lock()
	t, err := f.target("active")
	if err == nil {
		f.active[t.Name]++
		if f.pending == nil {
			f.pending = make(map[string]int)
		}
		f.pending[t.Credential]++
	}
	f.mu.Unlock()
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	flight := &fixedRequest{routes: f, target: t, pending: true}
	defer flight.finish()
	transport, err := f.transport(t)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	flight.tlsConfig = transport.TLSClientConfig
	flight.handshakeTimeout = transport.TLSHandshakeTimeout
	transport.DialTLSContext = flight.dialTLS
	proxy := &httputil.ReverseProxy{Transport: transport, FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&url.URL{Scheme: "https", Host: t.Addr})
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
		}}
	proxy.ServeHTTP(w, r)
}

type fixedRequest struct {
	routes           *fixedRoutes
	target           Target
	pending          bool
	tlsConfig        *tls.Config
	handshakeTimeout time.Duration
}

func (r *fixedRequest) dialTLS(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	conn, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	secure := tls.Client(conn, r.tlsConfig)
	// A custom TLS dialer owns the handshake deadline instead of http.Transport.
	handshake, cancel := context.WithTimeout(ctx, r.handshakeTimeout)
	err = secure.HandshakeContext(handshake)
	cancel()
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	r.routes.mu.Lock()
	r.settleLocked()
	r.routes.mu.Unlock()
	return secure, nil
}

func (r *fixedRequest) settleLocked() {
	if !r.pending {
		return
	}
	r.pending = false
	credential := r.target.Credential
	r.routes.pending[credential]--
	if r.routes.pending[credential] == 0 {
		delete(r.routes.pending, credential)
	}
}

func (r *fixedRequest) finish() {
	f := r.routes
	f.mu.Lock()
	r.settleLocked()
	f.active[r.target.Name]--
	if f.active[r.target.Name] == 0 {
		delete(f.active, r.target.Name)
	}
	f.mu.Unlock()
}

func (f *fixedRoutes) witness(w http.ResponseWriter, r *http.Request, op, nonce string) {
	purpose := "response"
	if old, ok := strings.CutPrefix(op, "drain:"); ok {
		f.mu.Lock()
		current, err := f.target("active")
		drained := err == nil && current.Name != old && f.active[old] == 0
		f.mu.Unlock()
		if !drained {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		purpose += "/" + op
	} else if op == "drain-closed" || op == "draining" {
		f.mu.Lock()
		_, err := os.Lstat(filepath.Join(f.cfg.RouteDir, "active.json"))
		closed := errors.Is(err, os.ErrNotExist) && (op == "draining" || len(f.active) == 0)
		f.mu.Unlock()
		if !closed {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		purpose += "/" + op
	} else if op == "" {
		t, err := f.target("active")
		if err != nil || !f.probe(r.Context(), t) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	} else if fields := strings.Split(op, ":"); len(fields) == 3 && (fields[0] == "credential-candidate" || fields[0] == "credential-active" || fields[0] == "credential-current") {
		slot := "active"
		if fields[0] == "credential-candidate" {
			slot = "candidate"
		}
		f.mu.Lock()
		t, err := f.target(slot)
		ready := err == nil && t.Name == fields[1] && t.Credential == fields[2] && t.Credential != ""
		if fields[0] == "credential-active" {
			for id := range f.pending {
				ready = ready && id == t.Credential
			}
		}
		f.mu.Unlock()
		if !ready || !f.probe(r.Context(), t) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		purpose += "/" + op
	} else if name, ok := strings.CutPrefix(op, "candidate:"); ok {
		t, err := f.target("candidate")
		if err != nil || t.Name != name || !f.probe(r.Context(), t) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		purpose += "/" + op
	} else {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set(GenerationHeader, f.cfg.Generation)
	w.Header().Set(ProofHeader, Sign(f.cfg.Key, purpose, nonce, f.cfg.Host, f.cfg.Generation))
	w.WriteHeader(http.StatusNoContent)
}

func (f *fixedRoutes) probe(ctx context.Context, t Target) bool {
	transport, err := f.transport(t)
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+t.Addr+"/", nil)
	if err != nil {
		return false
	}
	transport.TLSClientConfig.NextProtos = []string{BackendProbeALPN}
	req.Host = f.cfg.Host
	req.Header.Set("X-Forwarded-Host", f.cfg.Host)
	req.Header.Set("X-Forwarded-Proto", "https")
	res, err := transport.RoundTrip(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	return res.StatusCode == http.StatusOK
}
