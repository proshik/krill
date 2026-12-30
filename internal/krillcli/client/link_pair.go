package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var linkCAFingerprint = regexp.MustCompile(`^[a-f0-9]{64}$`)

type LinkPairClient struct {
	api  *Client
	http *http.Client
}

func NewLinkPairClient(server, token, agent string) (*LinkPairClient, error) {
	u, err := url.Parse(strings.TrimSpace(server))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("Link pairing requires a named context with a bare HTTPS origin")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	}
	if strings.Contains(host, "%") || strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("Link pairing requires an unambiguous HTTPS origin")
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return nil, errors.New("invalid Link pairing HTTPS port")
	}
	api, err := New("https://"+net.JoinHostPort(host, strconv.Itoa(n)), token, agent)
	if err != nil {
		return nil, errors.New("invalid saved Link context")
	}
	transport := &http.Transport{
		// Fresh direct connections and a non-replayable body: no credential POST retries.
		DialContext:            (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    10 * time.Second,
		DisableKeepAlives:      true,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 32 << 10,
	}
	return &LinkPairClient{api: api, http: &http.Client{
		Transport: transport, CheckRedirect: noRedirect, Timeout: 70 * time.Second,
	}}, nil
}

func (c *LinkPairClient) Origin() string { return c.api.Server() }

func (c *LinkPairClient) Identity(ctx context.Context) (Whoami, error) {
	out, _, err := c.api.linkIdentity(ctx, c.http)
	return out, err
}

func (c *LinkPairClient) Status(ctx context.Context) (LinkStatus, error) {
	return c.api.linkStatus(ctx, c.http)
}

func (c *LinkPairClient) PairWith(ctx context.Context, peer *LinkPairClient, name, host, ca string, verify func(context.Context, time.Time) error) error {
	// Keep the credential as a JSON string on the wire without returning it to the CLI.
	var wire struct {
		Code      json.RawMessage `json:"code"`
		ExpiresAt time.Time       `json:"expires_at"`
	}
	err := c.request(ctx, http.MethodPost, "/api/v1/link/pairing-codes", map[string]string{"peer_name": name}, &wire)
	defer clear(wire.Code)
	if err != nil {
		return fmt.Errorf("relay issuance: %w", err)
	}
	if !wire.ExpiresAt.After(time.Now()) || !linkPairEnvelopeMatches(wire.Code, host, ca) {
		return fmt.Errorf("%w: issued invitation does not match the confirmed Link endpoint or is expired; no redemption sent", ErrLinkOutcomeUnknown)
	}
	if err := verify(ctx, wire.ExpiresAt); err != nil {
		return fmt.Errorf("relay invitation issued, no redemption sent: %w", err)
	}
	if ctx.Err() != nil || !wire.ExpiresAt.After(time.Now()) {
		return fmt.Errorf("%w: invitation expired or redemption was cancelled before sending", ErrLinkOutcomeUnknown)
	}
	var result struct {
		Status string `json:"status"`
	}
	if err := peer.request(ctx, http.MethodPost, "/api/v1/link/pair", struct {
		Code json.RawMessage `json:"code"`
	}{Code: wire.Code}, &result); err != nil {
		return fmt.Errorf("client redemption (a relay invitation may remain): %w", err)
	}
	if result.Status != "ok" {
		return ErrLinkOutcomeUnknown
	}
	return nil
}

func linkPairEnvelopeMatches(wire []byte, host, ca string) bool {
	const prefix = `"krl1_`
	if len(wire) <= len(prefix)+1 || len(wire) > 2050 || !bytes.HasPrefix(wire, []byte(prefix)) || wire[len(wire)-1] != '"' {
		return false
	}
	wire = wire[len(prefix) : len(wire)-1]
	body := make([]byte, base64.RawURLEncoding.DecodedLen(len(wire)))
	defer clear(body)
	n, err := base64.RawURLEncoding.Decode(body, wire)
	if err != nil {
		return false
	}
	var envelope struct {
		Addr   string          `json:"addr"`
		SNI    string          `json:"sni"`
		CA     string          `json:"ca_sha256"`
		Secret json.RawMessage `json:"secret"`
	}
	defer func() { clear(envelope.Secret) }()
	if !decodeLinkReply(body[:n], &envelope, true) {
		return false
	}
	return envelope.Addr == net.JoinHostPort(host, "443") && envelope.SNI == host &&
		linkCAFingerprint.MatchString(ca) && envelope.CA == ca && len(envelope.Secret) >= 34 && envelope.Secret[0] == '"'
}

func (c *LinkPairClient) request(ctx context.Context, method, path string, in, out any) error {
	_, err := c.api.linkRequestWith(ctx, c.http, method, path, in, out)
	return err
}
