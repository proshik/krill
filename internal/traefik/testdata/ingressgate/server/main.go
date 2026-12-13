// Command gatefixture serves the first gate of KRL-005 from inside the
// disposable gateways' network. It is a fixture, not product code, and uses the
// standard library only. Three listeners:
//
//   - :8080 is the HTTP provider the gate's routers come from, shaped like the
//     gateway's panel provider: one JSON document behind a token.
//   - :8888 is an offline ACME CA over TLS, with a certificate of its own CA;
//     the gateways are given that CA. (The ACME client of the pinned gateway
//     refuses a directory over plain HTTP.) The CA never verifies a signature,
//     but it does the validator's work for real: HTTP-01 is fetched from the
//     gateway's :80 and TLS-ALPN-01 is attempted on its :443. Every account,
//     order and challenge is recorded, which is how the gate learns which
//     domains a gateway asked a resolver for.
//   - :9090 is the gate's control surface: upload and select a generation,
//     read the CA's certificate, read and reset its events.
//
// An account's contact names the gateway it validates against: the local part
// of the mailto before the first "-" or "+" is the gateway's network alias.
package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	providerToken = "gate-provider-token"
	caName        = "krl005-gate-ca"
	serverName    = "gate-fixture"
	certLifetime  = 90 * 24 * time.Hour
	orderLifetime = time.Hour
	probeTimeout  = 5 * time.Second
)

var acmeIdentifierOID = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 1, 31}

func main() {
	if port := os.Getenv("FIXTURE_APP_PORT"); port != "" {
		hostname, err := os.Hostname()
		if err != nil {
			log.Fatal(err)
		}
		marker := os.Getenv("FIXTURE_APP_MARKER")
		app := &http.Server{Addr: net.JoinHostPort("127.0.0.1", port), ReadHeaderTimeout: probeTimeout,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, "%s %s %s\n", marker, port, hostname)
			})}
		log.Fatal(app.ListenAndServe())
	}
	ca, err := newCA()
	if err != nil {
		log.Fatalf("ca: %v", err)
	}
	p := &provider{gens: map[string]string{}}
	providerMux := http.NewServeMux()
	providerMux.HandleFunc("GET /config", p.config)
	admin := http.NewServeMux()
	admin.HandleFunc("POST /_admin/gen", p.upload)
	admin.HandleFunc("POST /_admin/use", p.choose)
	admin.HandleFunc("GET /_admin/events", ca.listEvents)
	admin.HandleFunc("POST /_admin/reset", ca.reset)
	admin.HandleFunc("GET /_admin/ca.pem", ca.pem)
	acme := http.NewServeMux()
	acme.HandleFunc("/directory", ca.directory)
	acme.HandleFunc("/new-nonce", ca.nonce)
	acme.HandleFunc("/new-account", ca.account)
	acme.HandleFunc("/acct/{id}", ca.accountInfo)
	acme.HandleFunc("/new-order", ca.newOrder)
	acme.HandleFunc("/order/{id}", ca.orderInfo)
	acme.HandleFunc("/authz/{oid}/{i}", ca.authzInfo)
	acme.HandleFunc("/chal/{oid}/{i}/{kind}", ca.challenge)
	acme.HandleFunc("/finalize/{id}", ca.finalize)
	acme.HandleFunc("/cert/{id}", ca.certificate)

	// GATE_LISTEN is an address prefix for a smoke test on a workstation.
	host := os.Getenv("GATE_LISTEN")
	errs := make(chan error, 3)
	for _, srv := range []*http.Server{
		{Addr: net.JoinHostPort(host, "8080"), Handler: providerMux, ReadHeaderTimeout: probeTimeout},
		{Addr: net.JoinHostPort(host, "9090"), Handler: admin, ReadHeaderTimeout: probeTimeout},
		{Addr: net.JoinHostPort(host, "8888"), Handler: acme, ReadHeaderTimeout: probeTimeout,
			TLSConfig: &tls.Config{Certificates: []tls.Certificate{ca.serverCert}, MinVersion: tls.VersionTLS12}},
	} {
		go func(srv *http.Server) {
			if srv.TLSConfig != nil {
				errs <- srv.ListenAndServeTLS("", "")
				return
			}
			errs <- srv.ListenAndServe()
		}(srv)
	}
	log.Printf("listening")
	log.Fatal(<-errs)
}

// ---- provider ---------------------------------------------------------------

type provider struct {
	mu    sync.Mutex
	gens  map[string]string
	using string
}

func (p *provider) config(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Krill-Token") != providerToken {
		http.NotFound(w, r)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	body := "{}"
	if p.using != "" {
		body = p.gens[p.using]
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, body)
}

type generation struct {
	Name string `json:"name"`
	Body string `json:"body"`
}

func (p *provider) upload(w http.ResponseWriter, r *http.Request) {
	var g generation
	if err := json.NewDecoder(r.Body).Decode(&g); err != nil || g.Name == "" || !json.Valid([]byte(g.Body)) {
		http.Error(w, "want {name, body: a JSON document}", http.StatusBadRequest)
		return
	}
	p.mu.Lock()
	p.gens[g.Name] = g.Body
	p.mu.Unlock()
	log.Printf("generation stored: %s", g.Name)
}

func (p *provider) choose(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	p.mu.Lock()
	defer p.mu.Unlock()
	if name != "" {
		if _, ok := p.gens[name]; !ok {
			http.Error(w, "unknown generation", http.StatusNotFound)
			return
		}
	}
	p.using = name
	log.Printf("generation selected: %q", name)
}

// ---- CA ---------------------------------------------------------------------

type identifier struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

type challenge struct {
	Type   string `json:"type"`
	URL    string `json:"url"`
	Status string `json:"status"`
	Token  string `json:"token,omitempty"`
}

type authz struct {
	domain     string
	status     string
	challenges []challenge
}

type account struct {
	name       string
	kid        string
	thumbprint string
}

type order struct {
	id     string
	acct   *account
	ids    []identifier
	authz  []*authz
	status string
	cert   string
}

type ca struct {
	mu         sync.Mutex
	leaf       *x509.Certificate
	serverCert tls.Certificate
	key        *ecdsa.PrivateKey
	accts      map[string]*account
	orders     map[string]*order
	events     []string
}

func newCA() (*ca, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: caName},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	serverCert, err := serverCertificate(leaf, key)
	if err != nil {
		return nil, err
	}
	return &ca{leaf: leaf, serverCert: serverCert, key: key, accts: map[string]*account{}, orders: map[string]*order{}}, nil
}

// serverCertificate is what the CA's own HTTPS listener presents: a name the
// gateways reach it by, signed by the CA they are told to trust.
func serverCertificate(ca *x509.Certificate, caKey *ecdsa.PrivateKey) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: serverName},
		DNSNames:     []string{serverName, "localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	)
}

// pem answers the CA's certificate, for the gateways' ACME clients.
func (c *ca) pem(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/x-pem-file")
	_, _ = w.Write(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.leaf.Raw}))
}

// note records an event. The caller holds c.mu.
func (c *ca) note(format string, args ...any) {
	c.events = append(c.events, fmt.Sprintf("%d %s", time.Now().UnixNano(), fmt.Sprintf(format, args...)))
	log.Printf(format, args...)
}

func (c *ca) listEvents(w http.ResponseWriter, _ *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	encode(w, http.StatusOK, map[string][]string{"events": append([]string(nil), c.events...)})
}

func (c *ca) reset(w http.ResponseWriter, _ *http.Request) {
	c.mu.Lock()
	c.events = nil
	c.mu.Unlock()
}

func encode(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Replay-Nonce", nonce())
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func problem(w http.ResponseWriter, status int, detail string) {
	encode(w, status, map[string]any{
		"type":   "urn:ietf:params:acme:error:" + map[int]string{400: "malformed", 401: "unauthorized", 403: "orderNotReady", 404: "notFound"}[status],
		"detail": detail,
		"status": status,
	})
}

func nonce() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (c *ca) base(r *http.Request) string {
	if r.TLS != nil {
		return "https://" + r.Host
	}
	return "http://" + r.Host
}

func (c *ca) directory(w http.ResponseWriter, r *http.Request) {
	b := c.base(r)
	encode(w, http.StatusOK, map[string]string{
		"newNonce": b + "/new-nonce", "newAccount": b + "/new-account", "newOrder": b + "/new-order",
		"revokeCert": b + "/revoke-cert", "keyChange": b + "/key-change",
	})
}

func (c *ca) nonce(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodHead && r.Method != http.MethodPost {
		http.Error(w, "HEAD or POST", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Replay-Nonce", nonce())
	w.WriteHeader(http.StatusNoContent)
}

// jws is a flattened JWS. Signatures are not verified: the gateways are the
// only clients that can reach this CA.
type jws struct {
	Protected string `json:"protected"`
	Payload   string `json:"payload"`
}

func read(r *http.Request) (protected, payload map[string]any, err error) {
	var m jws
	if err = json.NewDecoder(r.Body).Decode(&m); err != nil {
		return nil, nil, err
	}
	if protected, err = decode(m.Protected); err != nil {
		return nil, nil, err
	}
	payload, err = decode(m.Payload) // an empty payload is a POST-as-GET
	return protected, payload, err
}

func decode(s string) (map[string]any, error) {
	if s == "" {
		return map[string]any{}, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	m := map[string]any{}
	err = json.Unmarshal(b, &m)
	return m, err
}

// thumbprint is the account key's RFC 7638 thumbprint: the JWK's required
// members, sorted, without whitespace.
func thumbprint(jwk map[string]any) (string, error) {
	kty, _ := jwk["kty"].(string)
	var members []string
	switch kty {
	case "RSA":
		members = []string{"e", "kty", "n"}
	case "EC":
		members = []string{"crv", "kty", "x", "y"}
	case "OKP":
		members = []string{"crv", "kty", "x"}
	default:
		return "", fmt.Errorf("unsupported account key type %q", kty)
	}
	canonical := make(map[string]string, len(members))
	for _, m := range members {
		v, _ := jwk[m].(string)
		canonical[m] = v
	}
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(canonical); err != nil {
		return "", err
	}
	sum := sha256.Sum256(bytes.TrimSuffix(b.Bytes(), []byte("\n")))
	return base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

// gatewayName derives the gateway alias from the account's contact address.
func gatewayName(contact []string) string {
	mailto := ""
	if len(contact) > 0 {
		mailto = contact[0]
	}
	local, _, _ := strings.Cut(strings.TrimPrefix(mailto, "mailto:"), "@")
	if i := strings.IndexAny(local, "-+"); i >= 0 {
		local = local[:i]
	}
	return local
}

func (c *ca) accountFor(protected map[string]any) *account {
	kid, _ := protected["kid"].(string)
	return c.accts[kid[strings.LastIndex(kid, "/")+1:]]
}

func (c *ca) account(w http.ResponseWriter, r *http.Request) {
	protected, payload, err := read(r)
	if err != nil {
		problem(w, http.StatusBadRequest, "malformed request: "+err.Error())
		return
	}
	jwk, _ := protected["jwk"].(map[string]any)
	thumb, err := thumbprint(jwk)
	if err != nil {
		problem(w, http.StatusBadRequest, err.Error())
		return
	}
	var contact []string
	if cs, ok := payload["contact"].([]any); ok {
		for _, x := range cs {
			if s, ok := x.(string); ok {
				contact = append(contact, s)
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, a := range c.accts {
		if a.thumbprint == thumb {
			c.note("new-account %s (existing)", a.name)
			w.Header().Set("Location", a.kid)
			encode(w, http.StatusOK, map[string]any{"status": "valid", "contact": contact})
			return
		}
	}
	id := strconv.Itoa(len(c.accts) + 1)
	a := &account{name: gatewayName(contact), kid: c.base(r) + "/acct/" + id, thumbprint: thumb}
	c.accts[id] = a
	c.note("new-account %s", a.name)
	w.Header().Set("Location", a.kid)
	encode(w, http.StatusCreated, map[string]any{"status": "valid", "contact": contact})
}

func (c *ca) accountInfo(w http.ResponseWriter, r *http.Request) {
	protected, _, err := read(r)
	if err != nil {
		problem(w, http.StatusBadRequest, "malformed request: "+err.Error())
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	a := c.accts[r.PathValue("id")]
	if a == nil || a != c.accountFor(protected) {
		problem(w, http.StatusNotFound, "no such account")
		return
	}
	encode(w, http.StatusOK, map[string]any{"status": "valid", "kid": a.kid})
}

func (c *ca) newOrder(w http.ResponseWriter, r *http.Request) {
	protected, payload, err := read(r)
	if err != nil {
		problem(w, http.StatusBadRequest, "malformed request: "+err.Error())
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	a := c.accountFor(protected)
	if a == nil {
		problem(w, http.StatusUnauthorized, "unknown account")
		return
	}
	var ids []identifier
	if raw, ok := payload["identifiers"].([]any); ok {
		for _, x := range raw {
			b, _ := json.Marshal(x)
			var id identifier
			if json.Unmarshal(b, &id) == nil {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		problem(w, http.StatusBadRequest, "no identifiers")
		return
	}
	id := strconv.Itoa(len(c.orders) + 1)
	o := &order{id: id, acct: a, ids: ids}
	var names []string
	for _, i := range ids {
		names = append(names, i.Value)
		token := nonce()
		n := len(o.authz)
		o.authz = append(o.authz, &authz{domain: i.Value, challenges: []challenge{
			{Type: "http-01", URL: fmt.Sprintf("%s/chal/%s/%d/http-01", c.base(r), id, n), Status: "pending", Token: token},
			{Type: "tls-alpn-01", URL: fmt.Sprintf("%s/chal/%s/%d/tls-alpn-01", c.base(r), id, n), Status: "pending", Token: token},
		}})
	}
	c.orders[id] = o
	c.note("new-order %s %s", a.name, strings.Join(names, ","))
	w.Header().Set("Location", c.base(r)+"/order/"+id)
	encode(w, http.StatusCreated, c.orderJSON(r, o))
}

// refresh derives an order's status from its authorizations. The caller holds c.mu.
func (o *order) refresh() {
	switch {
	case o.cert != "":
		o.status = "valid"
	case all(o.authz, func(a *authz) bool { return a.status == "valid" }):
		o.status = "ready"
	case all(o.authz, func(a *authz) bool { return a.status == "invalid" }):
		o.status = "invalid"
	default:
		o.status = "pending"
	}
}

func all[T any](xs []T, f func(T) bool) bool {
	for _, x := range xs {
		if !f(x) {
			return false
		}
	}
	return true
}

func (c *ca) orderJSON(r *http.Request, o *order) map[string]any {
	authzs := make([]string, len(o.authz))
	for i := range o.authz {
		authzs[i] = fmt.Sprintf("%s/authz/%s/%d", c.base(r), o.id, i)
	}
	m := map[string]any{
		"status": o.status, "expires": time.Now().Add(orderLifetime).UTC().Format(time.RFC3339),
		"identifiers": o.ids, "authorizations": authzs, "finalize": c.base(r) + "/finalize/" + o.id,
	}
	if o.cert != "" {
		m["certificate"] = c.base(r) + "/cert/" + o.id
	}
	return m
}

func (c *ca) lookup(r *http.Request) (*order, int, bool) {
	o := c.orders[r.PathValue("oid")]
	i, err := strconv.Atoi(r.PathValue("i"))
	if o == nil || err != nil || i < 0 || i >= len(o.authz) {
		return nil, 0, false
	}
	return o, i, true
}

func (c *ca) orderInfo(w http.ResponseWriter, r *http.Request) {
	if _, _, err := read(r); err != nil {
		problem(w, http.StatusBadRequest, "malformed request: "+err.Error())
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	o := c.orders[r.PathValue("id")]
	if o == nil {
		problem(w, http.StatusNotFound, "no such order")
		return
	}
	encode(w, http.StatusOK, c.orderJSON(r, o))
}

func (c *ca) authzJSON(r *http.Request, o *order, i int) map[string]any {
	a := o.authz[i]
	return map[string]any{
		"status": a.status, "expires": time.Now().Add(orderLifetime).UTC().Format(time.RFC3339),
		"identifier": identifier{Type: "dns", Value: a.domain}, "challenges": a.challenges, "wildcard": false,
	}
}

func (c *ca) authzInfo(w http.ResponseWriter, r *http.Request) {
	if _, _, err := read(r); err != nil {
		problem(w, http.StatusBadRequest, "malformed request: "+err.Error())
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	o, i, ok := c.lookup(r)
	if !ok {
		problem(w, http.StatusNotFound, "no such authorization")
		return
	}
	encode(w, http.StatusOK, c.authzJSON(r, o, i))
}

func (c *ca) challenge(w http.ResponseWriter, r *http.Request) {
	if _, _, err := read(r); err != nil {
		problem(w, http.StatusBadRequest, "malformed request: "+err.Error())
		return
	}
	kind := r.PathValue("kind")
	c.mu.Lock()
	o, i, ok := c.lookup(r)
	if !ok {
		c.mu.Unlock()
		problem(w, http.StatusNotFound, "no such challenge")
		return
	}
	a := o.authz[i]
	var token string
	for _, ch := range a.challenges {
		if ch.Type == kind {
			token = ch.Token
		}
	}
	if token == "" {
		c.mu.Unlock()
		problem(w, http.StatusNotFound, "no such challenge")
		return
	}
	gateway, domain, thumb := o.acct.name, a.domain, o.acct.thumbprint
	c.mu.Unlock()

	// The validator's work, outside the lock: reach the gateway for real.
	err := validate(kind, gateway, domain, token, token+"."+thumb)

	c.mu.Lock()
	defer c.mu.Unlock()
	status, outcome := "valid", "valid"
	if err != nil {
		status, outcome = "invalid", "invalid ("+err.Error()+")"
	}
	c.note("challenge %s %s %s %s", gateway, domain, kind, outcome)
	for j := range a.challenges {
		if a.challenges[j].Type == kind {
			a.challenges[j].Status = status
		}
	}
	if err == nil {
		a.status = "valid"
	} else if all(a.challenges, func(ch challenge) bool { return ch.Status == "invalid" }) {
		a.status = "invalid"
	}
	o.refresh()
	if err != nil {
		problem(w, http.StatusBadRequest, "validation failed: "+err.Error())
		return
	}
	for _, ch := range a.challenges {
		if ch.Type == kind {
			encode(w, http.StatusOK, ch)
			return
		}
	}
}

// validate does what an ACME validator does for one challenge.
func validate(kind, gateway, domain, token, keyAuthorization string) error {
	switch kind {
	case "http-01":
		client := &http.Client{Timeout: probeTimeout}
		resp, err := client.Get("http://" + net.JoinHostPort(gateway, "80") + "/.well-known/acme-challenge/" + token)
		if err != nil {
			return fmt.Errorf("fetch: %w", err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}
		if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != keyAuthorization {
			return fmt.Errorf("got %d %q", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		return nil
	case "tls-alpn-01":
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: probeTimeout}, "tcp", net.JoinHostPort(gateway, "443"),
			&tls.Config{ServerName: domain, NextProtos: []string{"acme-tls/1"}, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}) //nolint:gosec // the challenge certificate is checked by its acmeIdentifier
		if err != nil {
			return fmt.Errorf("handshake: %w", err)
		}
		defer conn.Close()
		state := conn.ConnectionState()
		if state.NegotiatedProtocol != "acme-tls/1" {
			return fmt.Errorf("negotiated %q", state.NegotiatedProtocol)
		}
		if len(state.PeerCertificates) == 0 {
			return errors.New("no certificate")
		}
		got, err := acmeIdentifier(state.PeerCertificates[0].Raw)
		if err != nil {
			return err
		}
		want := sha256.Sum256([]byte(keyAuthorization))
		if !bytes.Equal(got, want[:]) {
			return errors.New("acmeIdentifier is not the key authorization's digest")
		}
		return nil
	}
	return fmt.Errorf("unsupported challenge %q", kind)
}

// rawCertificate is enough of X.509 to reach a certificate's extensions with
// encoding/asn1. The challenge certificate carries a critical extension that
// crypto/x509 does not know, and refuses for exactly that reason, so it is read
// here without it.
type rawCertificate struct {
	TBS                rawTBSCertificate
	SignatureAlgorithm pkix.AlgorithmIdentifier
	SignatureValue     asn1.BitString
}

type rawTBSCertificate struct {
	Raw          asn1.RawContent
	Version      int `asn1:"optional,explicit,tag:0"`
	SerialNumber *big.Int
	Issuer       asn1.RawValue
	Validity     asn1.RawValue
	Subject      asn1.RawValue
	PublicKey    publicKeyInfo
	Extensions   []pkix.Extension `asn1:"optional,explicit,tag:3"`
}

type publicKeyInfo struct {
	Raw       asn1.RawContent
	Algorithm pkix.AlgorithmIdentifier
	PublicKey asn1.BitString
}

// acmeIdentifier reads the TLS-ALPN challenge identifier out of a raw
// certificate: the value of the critical extension a validator looks for.
func acmeIdentifier(der []byte) ([]byte, error) {
	var cert rawCertificate
	rest, err := asn1.Unmarshal(der, &cert)
	if err != nil {
		return nil, fmt.Errorf("parse challenge certificate: %w", err)
	}
	if len(rest) > 0 {
		return nil, errors.New("trailing data after the challenge certificate")
	}
	for _, ext := range cert.TBS.Extensions {
		if !ext.Id.Equal(acmeIdentifierOID) {
			continue
		}
		// The value is a DER OCTET STRING of 32 bytes: tag 04, length 20.
		if len(ext.Value) != 2+sha256.Size || ext.Value[0] != 0x04 || ext.Value[1] != sha256.Size {
			return nil, errors.New("malformed acmeIdentifier")
		}
		return ext.Value[2:], nil
	}
	return nil, errors.New("no acmeIdentifier extension")
}

func (c *ca) finalize(w http.ResponseWriter, r *http.Request) {
	protected, payload, err := read(r)
	if err != nil {
		problem(w, http.StatusBadRequest, "malformed request: "+err.Error())
		return
	}
	csrB64, _ := payload["csr"].(string)
	csrDER, err := base64.RawURLEncoding.DecodeString(csrB64)
	if err != nil {
		problem(w, http.StatusBadRequest, "csr: "+err.Error())
		return
	}
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil {
		problem(w, http.StatusBadRequest, "csr: "+err.Error())
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	o := c.orders[r.PathValue("id")]
	if o == nil || o.acct != c.accountFor(protected) {
		problem(w, http.StatusNotFound, "no such order")
		return
	}
	o.refresh()
	if o.status != "ready" {
		problem(w, http.StatusForbidden, "order is "+o.status)
		return
	}
	names := csr.DNSNames
	if len(names) == 0 {
		for _, id := range o.ids {
			names = append(names, id.Value)
		}
	}
	tmpl := &x509.Certificate{
		SerialNumber:          randomSerial(),
		Subject:               pkix.Name{CommonName: names[0]},
		DNSNames:              names,
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(certLifetime),
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.leaf, csr.PublicKey, c.key)
	if err != nil {
		problem(w, http.StatusInternalServerError, "sign: "+err.Error())
		return
	}
	chain := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	o.cert = string(append(chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.leaf.Raw})...))
	o.status = "valid"
	c.note("finalize %s %s", o.acct.name, strings.Join(names, ","))
	encode(w, http.StatusOK, c.orderJSON(r, o))
}

func randomSerial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return big.NewInt(time.Now().UnixNano())
	}
	return n
}

func (c *ca) certificate(w http.ResponseWriter, r *http.Request) {
	if _, _, err := read(r); err != nil {
		problem(w, http.StatusBadRequest, "malformed request: "+err.Error())
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	o := c.orders[r.PathValue("id")]
	if o == nil || o.cert == "" {
		problem(w, http.StatusNotFound, "no such certificate")
		return
	}
	w.Header().Set("Replay-Nonce", nonce())
	w.Header().Set("Content-Type", "application/pem-certificate-chain")
	_, _ = io.WriteString(w, o.cert)
}
