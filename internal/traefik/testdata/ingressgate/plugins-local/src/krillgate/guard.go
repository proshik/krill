// Package krillgate is the first-gate fixture of the client HTTPS guard: a
// Traefik middleware that confines every request on a connection whose SNI is
// a pinned host to that same host. The pinned Traefik image loads it through
// its local-plugin mechanism; tasks/KRL-005-link-ingress.md holds the design.
//
// It is a fixture, not product code: standard library only, so the image's
// interpreter can run it.
package krillgate

import (
	"context"
	"net/http"
	"strings"
)

// Config is the middleware's settings as the dynamic configuration carries them.
type Config struct {
	Pinned []string `json:"pinned,omitempty"`
}

// CreateConfig returns the middleware's default settings.
func CreateConfig() *Config { return &Config{} }

// Guard is the middleware.
type Guard struct {
	next   http.Handler
	pinned map[string]struct{}
}

// New returns the guard. Traefik passes the request context, the next handler,
// the settings and the middleware's name; host names compare without ASCII case.
func New(ctx context.Context, next http.Handler, config *Config, name string) (http.Handler, error) {
	g := &Guard{next: next, pinned: make(map[string]struct{}, len(config.Pinned))}
	for _, h := range config.Pinned {
		g.pinned[strings.ToLower(h)] = struct{}{}
	}
	return g, nil
}

// ServeHTTP refuses a request whose authority differs from the SNI of a pinned
// connection before any other middleware or backend sees it. The comparison is
// exact: a port suffix, a trailing dot or another case-folding is a mismatch.
func (g *Guard) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	if req.TLS != nil {
		sni := strings.ToLower(req.TLS.ServerName)
		if _, pinned := g.pinned[sni]; pinned && !strings.EqualFold(req.Host, sni) {
			rw.WriteHeader(http.StatusMisdirectedRequest)
			return
		}
	}
	g.next.ServeHTTP(rw, req)
}
