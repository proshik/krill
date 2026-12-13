package traefik

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/docker/docker/client"

	guard "github.com/proshik/krill/internal/traefik/ingressguard"
)

const ingressSnapshotLifetime = 2 * time.Second

// IngressSnapshotPublisher tracks readiness separately from what Traefik may
// retain when an HTTP provider poll fails.
type IngressSnapshotPublisher struct {
	guard            *IngressPublisher
	preinstalledLeaf bool
	mu               sync.Mutex
	initialACMEReady func(context.Context) bool
	ready            atomic.Pointer[ingressSnapshot]
}

type ingressSnapshot struct {
	digest     [32]byte
	generation string
	body       string
	until      time.Time
}

func NewIngressSnapshotPublisher(host string) (*IngressSnapshotPublisher, error) {
	guard, err := NewIngressPublisher(host)
	if err != nil {
		return nil, err
	}
	return &IngressSnapshotPublisher{guard: guard}, nil
}

func (p *IngressSnapshotPublisher) ClientGraph(apps []HTTPApp, panels map[string]any) (map[string]any, error) {
	var fixedHost string
	if p.guard.fixed.RouteDir != "" {
		fixedHost = p.guard.host
	}
	graph, err := clientHTTPGraph(apps, panels, fixedHost)
	if err != nil {
		return nil, err
	}
	if p.preinstalledLeaf {
		for _, item := range graph["http"].(map[string]any)["routers"].(map[string]any) {
			if tls, ok := item.(map[string]any)["tls"].(map[string]any); ok && tls["certResolver"] == "le-alpn" {
				delete(tls, "certResolver")
			}
		}
	}
	for _, app := range apps {
		if len(app.Backends) == 0 || app.Backends[0].TLS == nil || !slices.ContainsFunc(app.Domains, func(d Domain) bool {
			return d.Host == p.guard.host && d.TLS && d.ViaRelay && d.Exposed && !d.RedirectToPrimary && len(d.AllowedIPs) == 0
		}) {
			continue
		}
		// A path-only host has no app router on / to answer the signed probe.
		graph["http"].(map[string]any)["routers"].(map[string]any)["krill-ingress-witness"] = map[string]any{
			"rule":        fmt.Sprintf("Host(`%s`) && Path(`/`) && HeaderRegexp(`%s`, `^[0-9a-f]{32}\\.[0-9a-f]{64}$`)", p.guard.host, guard.NonceHeader),
			"entryPoints": []string{"websecure"}, "tls": map[string]any{}, "priority": 1, "service": "noop@internal",
		}
		break
	}
	return graph, nil
}

// Invalidate retires the ready witness without waiting for an in-flight poll.
func (p *IngressSnapshotPublisher) Invalidate() { p.ready.Store(&ingressSnapshot{}) }

// Refresh reuses the protected bytes only across consecutive healthy polls
// with the same unprotected graph. prepare must return an owned, complete graph.
func (p *IngressSnapshotPublisher) Refresh(ctx context.Context, prepare func(context.Context) (map[string]any, error)) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return "", err
	}
	before := p.ready.Load()
	graph, err := prepare(ctx)
	if err != nil {
		p.ready.CompareAndSwap(before, nil)
		return "", err
	}
	// Keep TLS routing available while withholding only the trigger for the first order.
	acmeReady := p.initialACMEReady == nil || p.initialACMEReady(ctx)
	if !acmeReady {
		http, _ := graph["http"].(map[string]any)
		routers, _ := http["routers"].(map[string]any)
		for _, item := range routers {
			router, _ := item.(map[string]any)
			tls, _ := router["tls"].(map[string]any)
			if tls["certResolver"] == "le-alpn" {
				delete(tls, "certResolver")
			}
		}
	}
	snapshot, err := p.prepare(ctx, graph, before)
	if err != nil {
		p.ready.CompareAndSwap(before, nil)
		return "", err
	}
	if !p.ready.CompareAndSwap(before, &snapshot) {
		return "", errors.New("ingress snapshot invalidated during publication")
	}
	if acmeReady {
		p.initialACMEReady = nil
	}
	return snapshot.body, nil
}

func (p *IngressSnapshotPublisher) prepare(ctx context.Context, graph map[string]any, previous *ingressSnapshot) (ingressSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return ingressSnapshot{}, err
	}
	plain, err := json.Marshal(graph)
	if err != nil {
		return ingressSnapshot{}, err
	}
	digest := sha256.Sum256(plain)
	now := time.Now()
	if previous != nil && now.Before(previous.until) && digest == previous.digest {
		next := *previous
		next.until = now.Add(ingressSnapshotLifetime)
		return next, nil
	}
	generation, err := p.guard.Protect(graph)
	if err != nil {
		return ingressSnapshot{}, err
	}
	body, err := json.Marshal(graph)
	if err != nil {
		return ingressSnapshot{}, err
	}
	return ingressSnapshot{digest: digest, generation: generation, body: string(body), until: now.Add(ingressSnapshotLifetime)}, nil
}

// Observe is the Link witness for this publisher, not just a check that some
// generation of the guard is still serving on Traefik.
func (p *IngressSnapshotPublisher) Observe(ctx context.Context, engine *client.Client, service, addr, host, endpoint, header, token string, roots *x509.CertPool) (string, string, error) {
	return p.observeReady(func(_ string) (string, string, error) {
		return p.guard.observe(ctx, engine, service, addr, host, IngressProviderArgs(endpoint, header, token), roots)
	})
}

func (p *IngressSnapshotPublisher) observeReady(witness func(generation string) (string, string, error)) (string, string, error) {
	before := p.ready.Load()
	if before == nil || !time.Now().Before(before.until) {
		return "", "", errors.New("ingress snapshot is not ready")
	}
	task, generation, err := witness(before.generation)
	if err != nil {
		return "", "", err
	}
	after := p.ready.Load()
	if after == nil || !time.Now().Before(after.until) || before.generation != generation || after.generation != generation {
		return "", "", errors.New("ingress gateway did not serve the ready snapshot")
	}
	return task, generation, nil
}
