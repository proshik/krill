package traefik

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"path"
	"regexp"
	"slices"
	"strings"
)

// HTTPApp is an already scoped application's domain settings and resolved
// backend bindings. This renderer does not discover or validate live tasks.
type HTTPApp struct {
	Name        string
	ServiceID   string
	NetworkID   string
	Port        uint16
	Domains     []Domain
	HiddenPaths []string
	Backends    []HTTPBackend
}

type HTTPBackend struct {
	ServiceID string
	NetworkID string
	Port      uint16
	IP        netip.Addr
	TLS       *HTTPBackendTLS
}

type HTTPBackendTLS struct {
	Port                          uint16
	ServerName, RootCA            string
	ClientCertFile, ClientKeyFile string
}

func (a HTTPApp) HasRoutes() bool { return len(appDomainRoutes(a.Name, a.Domains, a.HiddenPaths)) != 0 }

var appGraphName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
var helperGraphName = regexp.MustCompile(`^helper-[a-z2-7]{26,48}\.ingress\.invalid$`)

// ClientHTTPGraph renders an owned HTTP-provider graph without Swarm-provider
// references. panelGraph is the independently rendered panel.DynamicConfig;
// the returned graph can be guarded without mutating that input.
func ClientHTTPGraph(apps []HTTPApp, panelGraph map[string]any) (map[string]any, error) {
	return clientHTTPGraph(apps, panelGraph, "")
}

func clientHTTPGraph(apps []HTTPApp, panelGraph map[string]any, fixedHost string) (map[string]any, error) {
	routers, middlewares, services, transports := map[string]any{}, map[string]any{}, map[string]any{}, map[string]any{}
	if len(panelGraph) != 0 {
		panelHTTP, ok := panelGraph["http"].(map[string]any)
		if !ok || len(panelGraph) != 1 {
			return nil, errors.New("invalid panel HTTP graph")
		}
		for name, dst := range map[string]map[string]any{"routers": routers, "middlewares": middlewares, "services": services} {
			section, ok := panelHTTP[name].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("invalid panel %s", name)
			}
			for key, item := range section {
				value, ok := item.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("invalid panel %s item %q", name, key)
				}
				dst[key] = maps.Clone(value)
			}
		}
	}
	selected := false
	for _, app := range apps {
		fixed := false
		if fixedHost != "" {
			for _, domain := range app.Domains {
				addressed := strings.EqualFold(domain.Host, fixedHost)
				if !addressed && !domain.ViaRelay {
					continue
				}
				if selected || !addressed || !domain.ViaRelay || !domain.Exposed || !domain.TLS || len(app.Domains) != 1 {
					return nil, errors.New("fixed ingress graph requires one exclusive relay domain")
				}
				fixed, selected = true, true
			}
		}
		routes := appDomainRoutes(app.Name, app.Domains, app.HiddenPaths)
		if len(routes) == 0 {
			continue
		}
		if !appGraphName.MatchString(app.Name) {
			return nil, fmt.Errorf("invalid app HTTP service name %q", app.Name)
		}
		if _, exists := services[app.Name]; exists {
			return nil, fmt.Errorf("duplicate HTTP service %q", app.Name)
		}
		service := app.Name
		if fixed {
			service = "noop@internal"
		} else if slices.ContainsFunc(app.Backends, func(b HTTPBackend) bool { return b.TLS != nil }) {
			if err := addHTTPSBackends(app, services, transports); err != nil {
				return nil, err
			}
		} else {
			servers, err := appHTTPServers(app)
			if err != nil {
				return nil, err
			}
			services[app.Name] = map[string]any{"loadBalancer": map[string]any{"servers": servers, "passHostHeader": true}}
		}
		appMiddlewares := map[string]bool{}
		for _, r := range routes {
			if _, exists := routers[r.name]; exists {
				return nil, fmt.Errorf("duplicate HTTP router %q", r.name)
			}
			router := map[string]any{"rule": r.rule, "priority": r.priority, "entryPoints": []string{r.entrypoint}, "service": service}
			if r.entrypoint == "websecure" {
				resolver := "le"
				if r.viaRelay {
					resolver = "le-alpn"
				}
				router["tls"] = map[string]any{"certResolver": resolver}
			}
			var names []string
			for _, p := range r.policies {
				if !appMiddlewares[p.name] {
					if _, exists := middlewares[p.name]; exists {
						return nil, fmt.Errorf("duplicate HTTP middleware %q", p.name)
					}
					middlewares[p.name] = dynamicAppPolicy(p)
					appMiddlewares[p.name] = true
				}
				names = append(names, p.name)
			}
			if len(names) > 0 {
				router["middlewares"] = names
			}
			routers[r.name] = router
		}
	}
	if fixedHost != "" && !selected {
		return nil, errors.New("fixed ingress graph is missing its selected domain")
	}
	http := map[string]any{"routers": routers, "middlewares": middlewares}
	if fixedHost == "" || len(services) != 0 {
		http["services"] = services
	}
	if len(transports) != 0 {
		http["serversTransports"] = transports
	}
	return map[string]any{"http": http}, nil
}

func addHTTPSBackends(app HTTPApp, services, transports map[string]any) error {
	certPath := func(p string) bool {
		return path.IsAbs(p) && p != "/" && path.Clean(p) == p && !strings.ContainsRune(p, 0)
	}
	var children []string
	for _, b := range app.Backends {
		ip, tls := b.IP, b.TLS
		if tls == nil || app.ServiceID == "" || b.ServiceID != app.ServiceID || app.NetworkID == "" || b.NetworkID != app.NetworkID ||
			!ip.Is4() || !ip.IsPrivate() || b.Port == 0 || tls.Port == 0 || !helperGraphName.MatchString(tls.ServerName) ||
			!strings.HasPrefix(tls.RootCA, "-----BEGIN CERTIFICATE-----\n") || !certPath(tls.ClientCertFile) || !certPath(tls.ClientKeyFile) {
			return fmt.Errorf("invalid authenticated backend for %q", app.Name)
		}
		id := app.Name + "-" + strings.TrimSuffix(tls.ServerName, ".ingress.invalid")
		if _, exists := services[id]; exists {
			return fmt.Errorf("duplicate authenticated backend for %q", app.Name)
		}
		transports[id] = map[string]any{"serverName": tls.ServerName, "rootCAs": []string{tls.RootCA},
			"certificates": []map[string]string{{"certFile": tls.ClientCertFile, "keyFile": tls.ClientKeyFile}}}
		services[id] = map[string]any{"loadBalancer": map[string]any{"serversTransport": id, "passHostHeader": true,
			"servers": []map[string]any{{"url": "https://" + netip.AddrPortFrom(ip, tls.Port).String()}}}}
		children = append(children, id)
	}
	slices.Sort(children)
	var weighted []map[string]any
	for _, id := range children {
		weighted = append(weighted, map[string]any{"name": id})
	}
	services[app.Name] = map[string]any{"weighted": map[string]any{"services": weighted}}
	return nil
}

func appHTTPServers(app HTTPApp) ([]map[string]any, error) {
	if app.ServiceID == "" || app.NetworkID == "" || app.Port == 0 || len(app.Backends) == 0 {
		return nil, fmt.Errorf("missing HTTP backend binding for %q", app.Name)
	}
	var servers []map[string]any
	for _, b := range app.Backends {
		ip := b.IP.Unmap()
		if b.ServiceID != app.ServiceID || b.NetworkID != app.NetworkID || b.Port != app.Port || !ip.IsPrivate() || ip.Zone() != "" {
			return nil, fmt.Errorf("HTTP backend does not match the scoped service, network and port for %q", app.Name)
		}
		servers = append(servers, map[string]any{"url": "http://" + netip.AddrPortFrom(ip, b.Port).String()})
	}
	return servers, nil
}

func dynamicAppPolicy(p appPolicy) map[string]any {
	switch p.kind {
	case policyHTTPS:
		return map[string]any{"redirectScheme": map[string]any{"scheme": "https"}}
	case policyPrimary:
		return map[string]any{"redirectRegex": map[string]any{
			"regex": redirectRegex, "replacement": p.values[0] + redirectURIToken, "permanent": redirectPermanent == "true",
		}}
	case policyIP:
		return map[string]any{"ipAllowList": map[string]any{"sourceRange": slices.Clone(p.values)}}
	case policyAuth:
		return map[string]any{"basicAuth": map[string]any{"users": slices.Clone(p.values)}}
	default:
		panic("unknown app HTTP policy")
	}
}
