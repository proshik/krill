package client

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type protectedTransport struct{ *http.Transport }

func NewProtectedClient(server, token, userAgent string) (*Client, error) {
	u, err := url.Parse(server)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(server, "#") ||
		(u.Path != "" && u.Path != "/") || u.RawPath != "" {
		return nil, errors.New("protected_input_required: choose a saved HTTPS origin")
	}
	c, err := New(server, token, userAgent)
	if err != nil {
		return nil, errors.New("protected_input_required: invalid saved context")
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	direct := protectedTransport{&http.Transport{
		DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext, TLSHandshakeTimeout: 5 * time.Second,
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, Protocols: protocols, DisableKeepAlives: true,
	}}
	c.hc.Transport, c.long.Transport, c.upload.Transport = direct, direct, direct
	return c, nil
}

func (c *Client) requireProtectedInput() error {
	if _, ok := c.hc.Transport.(protectedTransport); !ok {
		return errors.New("protected_input_required: use a protected client")
	}
	return nil
}
