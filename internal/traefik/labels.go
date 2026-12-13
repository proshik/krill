package traefik

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Domain is one host routed to an application, with optional TLS.
type Domain struct {
	Host           string
	TLS            bool
	Exposed        bool
	Paths          []string // allowed path prefixes; empty = all
	BasicAuthUsers []string // htpasswd entries "user:bcrypthash"; empty = no basic-auth
	AllowedIPs     []string // CIDR/IP entries; empty = no IP filter
	Primary        bool     // the application's primary domain (redirect target)
	ViaRelay       bool     // selects le-alpn only in an owned HTTP graph
	// RedirectToPrimary answers every request on the host with a permanent
	// redirect to the primary domain. It is routed whatever Exposed says, and
	// Paths, BasicAuthUsers, AllowedIPs and hidden metrics paths do not apply.
	RedirectToPrimary bool
}

// Redirect middleware parameters. Traefik matches the regex against the full
// request URL (scheme://host[:port]/path?query); the capture keeps the request
// URI. With permanent=true Traefik v3 answers 301 to GET and 308 to any other
// method, so a non-GET request keeps its method.
const (
	redirectRegex     = `^https?://[^/]+(.*)$`
	redirectURIToken  = "${1}"
	redirectPermanent = "true"
)

// primaryTarget is the scheme://host every redirecting domain points at, or ""
// when the list has no primary (or the primary is itself marked as redirecting,
// which the schema forbids).
func primaryTarget(domains []Domain) string {
	for _, d := range domains {
		if d.Primary && !d.RedirectToPrimary {
			if d.TLS {
				return "https://" + d.Host
			}
			return "http://" + d.Host
		}
	}
	return ""
}

// SplitPaths parses a stored newline-separated paths string into trimmed,
// non-empty prefixes.
func SplitPaths(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if p := strings.TrimSpace(line); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// NormalizePaths makes legacy trailing slashes and a root prefix consistent
// with segment routing. Empty means catch-all; input paths are pre-validated.
func NormalizePaths(paths []string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		p = strings.TrimRight(p, "/")
		if p == "" {
			return nil
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// Paths outrank a catch-all even when metrics protection makes its rule longer.
const (
	PriorityPaths    = 200
	PriorityCatchAll = 100
)

// domainRule builds the Traefik router rule for a host with an optional
// path allow-list (segment match) and an optional deny-list of metrics paths.
// Both lists must be pre-validated (no backticks). A hidden path is matched
// case-insensitively, together with everything under it and any ";" path
// parameter: backends that ignore case (ASP.NET) or strip ";..." (servlet
// containers) would otherwise serve /METRICS or /metrics;x from the domain.
func domainRule(host string, paths, hidden []string) string {
	paths = NormalizePaths(paths)
	rule := fmt.Sprintf("Host(`%s`)", host)
	if len(paths) > 0 {
		parts := make([]string, 0, len(paths))
		for _, p := range paths {
			parts = append(parts, fmt.Sprintf("(Path(`%s`) || PathPrefix(`%s/`))", p, p))
		}
		rule += " && (" + strings.Join(parts, " || ") + ")"
	}
	if len(hidden) > 0 {
		parts := make([]string, 0, len(hidden))
		for _, p := range hidden {
			parts = append(parts, fmt.Sprintf("PathRegexp(`(?i)^%s(?:[/;].*)?$`)", regexp.QuoteMeta(p)))
		}
		rule += " && !(" + strings.Join(parts, " || ") + ")"
	}
	return rule
}

// hiddenPaths excludes metrics paths on the app HTTP port from every domain.
// AppLabels builds the service-level Traefik labels for an application's domains.
// serviceName is the Swarm service name (and the Traefik loadbalancer-service id).
// Non-TLS domains get a plain router on the web entrypoint. TLS domains get a
// secure router on websecure (cert via the "le" resolver) plus a web router that
// redirects to HTTPS. There is no global redirect, so plain-HTTP domains keep working.
//
// A RedirectToPrimary domain gets Host-only routers carrying a redirectregex
// middleware to the primary domain (TLS: a websecure router with its own
// certificate plus a web router redirecting straight to the target). Without a
// primary in the list it is not routed at all. Traefik's ACME HTTP-01 router
// has the highest possible priority, so certificate challenges still work.
func AppLabels(serviceName string, domains []Domain, port int32, network string, hiddenPaths []string) map[string]string {
	routes := appDomainRoutes(serviceName, domains, hiddenPaths)
	if len(routes) == 0 {
		return map[string]string{"traefik.enable": "false"}
	}
	l := map[string]string{
		"traefik.enable":         "true",
		"traefik.docker.network": network,
		"traefik.http.services." + serviceName + ".loadbalancer.server.port": strconv.Itoa(int(port)),
	}
	for _, route := range routes {
		prefix := "traefik.http.routers." + route.name + "."
		l[prefix+"rule"] = route.rule
		l[prefix+"entrypoints"] = route.entrypoint
		l[prefix+"service"] = serviceName
		l[prefix+"priority"] = strconv.Itoa(route.priority)
		if route.entrypoint == "websecure" {
			l[prefix+"tls.certresolver"] = "le"
		}
		var names []string
		for _, policy := range route.policies {
			names = append(names, policy.name)
			p := "traefik.http.middlewares." + policy.name + "."
			switch policy.kind {
			case policyHTTPS:
				l[p+"redirectscheme.scheme"] = "https"
			case policyPrimary:
				l[p+"redirectregex.regex"] = redirectRegex
				l[p+"redirectregex.replacement"] = policy.values[0] + redirectURIToken
				l[p+"redirectregex.permanent"] = redirectPermanent
			case policyIP:
				l[p+"ipallowlist.sourcerange"] = strings.Join(policy.values, ",")
			case policyAuth:
				l[p+"basicauth.users"] = strings.Join(policy.values, ",")
			}
		}
		if len(names) > 0 {
			l[prefix+"middlewares"] = strings.Join(names, ",")
		}
	}
	return l
}

type appPolicyKind int

const (
	policyHTTPS appPolicyKind = iota
	policyPrimary
	policyIP
	policyAuth
)

type appPolicy struct {
	name   string
	kind   appPolicyKind
	values []string
}

type appDomainRoute struct {
	name, rule, entrypoint string
	priority               int
	viaRelay               bool
	policies               []appPolicy
}

func appDomainRoutes(service string, domains []Domain, hidden []string) []appDomainRoute {
	target := primaryTarget(domains)
	var routes []appDomainRoute
	for i, d := range domains {
		base := fmt.Sprintf("%s-d%d", service, i)
		if d.RedirectToPrimary && !d.Primary {
			if target == "" {
				continue
			}
			r := appDomainRoute{base, domainRule(d.Host, nil, nil), "web", PriorityCatchAll, false,
				[]appPolicy{{base + "-toprimary", policyPrimary, []string{target}}}}
			routes = append(routes, r)
			if d.TLS {
				r.name, r.entrypoint = base+"s", "websecure"
				routes = append(routes, r)
			}
			continue
		}
		if !d.Exposed {
			continue
		}
		r := appDomainRoute{name: base, rule: domainRule(d.Host, d.Paths, hidden), entrypoint: "web", priority: PriorityCatchAll}
		if len(NormalizePaths(d.Paths)) != 0 {
			r.priority = PriorityPaths
		}
		if d.TLS {
			redirect := r
			redirect.policies = []appPolicy{{base + "-redirect", policyHTTPS, nil}}
			routes = append(routes, redirect)
			r.name, r.entrypoint, r.viaRelay = base+"s", "websecure", d.ViaRelay
		}
		if len(d.AllowedIPs) > 0 {
			r.policies = append(r.policies, appPolicy{base + "-ipallow", policyIP, d.AllowedIPs})
		}
		if len(d.BasicAuthUsers) > 0 {
			r.policies = append(r.policies, appPolicy{base + "-auth", policyAuth, d.BasicAuthUsers})
		}
		routes = append(routes, r)
	}
	return routes
}
