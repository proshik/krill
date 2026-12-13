package traefik

import (
	"net/netip"
	"reflect"
	"testing"
)

func TestClientHTTPGraphUsesDomainPolicy(t *testing.T) {
	app := httpGraphFixture()
	app.Domains = []Domain{
		{Host: "hook.example.test", TLS: true, Exposed: true, Primary: true, ViaRelay: true,
			Paths: []string{"/hook"}, AllowedIPs: []string{"10.0.0.0/8"}, BasicAuthUsers: []string{"fixture:hash"}},
		{Host: "direct.example.test", TLS: true, Exposed: true},
		{Host: "old.example.test", TLS: true, RedirectToPrimary: true, Paths: []string{"/not-applied"}},
		{Host: "internal.example.test"},
	}
	panelRouter := map[string]any{"rule": "Host(`panel.example.test`)", "middlewares": []string{"forwarded"}}
	panelGraph := map[string]any{"http": map[string]any{
		"routers": map[string]any{"panel": panelRouter}, "services": map[string]any{},
		"middlewares": map[string]any{"forwarded": map[string]any{"headers": map[string]any{}}},
	}}
	graph, err := ClientHTTPGraph([]HTTPApp{app}, panelGraph)
	if err != nil {
		t.Fatal(err)
	}
	http := graph["http"].(map[string]any)
	routers := http["routers"].(map[string]any)
	legacy := AppLabels(app.Name, app.Domains, int32(app.Port), "fixture-net", app.HiddenPaths)
	if len(routers) != 7 || len(graph) != 1 {
		t.Fatalf("unexpected HTTP graph size: sections=%d routers=%d", len(graph), len(routers))
	}
	for name, resolver := range map[string]string{"fixture-app-d0s": "le-alpn", "fixture-app-d1s": "le", "fixture-app-d2s": "le"} {
		r := routers[name].(map[string]any)
		got := r["tls"].(map[string]any)["certResolver"]
		if got != resolver || legacy["traefik.http.routers."+name+".tls.certresolver"] != "le" {
			t.Errorf("%s: resolver=%v, want %s; legacy must remain le", name, got, resolver)
		}
		if r["rule"] != legacy["traefik.http.routers."+name+".rule"] {
			t.Errorf("%s differs from the legacy rule", name)
		}
	}
	svc := http["services"].(map[string]any)[app.Name].(map[string]any)["loadBalancer"].(map[string]any)
	if !reflect.DeepEqual(svc["servers"], []map[string]any{{"url": "http://10.2.0.3:8191"}}) || svc["passHostHeader"] != true {
		t.Fatalf("unexpected app service %v", svc)
	}
	pub, err := NewIngressPublisher("hook.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pub.Protect(graph); err != nil {
		t.Fatal(err)
	}
	want := []string{ingressGuardName, "fixture-app-d0-ipallow", "fixture-app-d0-auth"}
	if got := routers["fixture-app-d0s"].(map[string]any)["middlewares"]; !reflect.DeepEqual(got, want) {
		t.Errorf("middlewares = %v, want %v", got, want)
	}
	if got := routers["panel"].(map[string]any)["middlewares"]; !reflect.DeepEqual(got, []string{ingressGuardName, "forwarded"}) {
		t.Errorf("panel middlewares = %v", got)
	}
	if !reflect.DeepEqual(panelRouter["middlewares"], []string{"forwarded"}) {
		t.Fatal("guard changed the original panel graph")
	}
}

func TestClientHTTPGraphRefusesUnboundBackends(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*HTTPApp)
	}{
		{"no tasks", func(a *HTTPApp) { a.Backends = nil }},
		{"other service", func(a *HTTPApp) { a.Backends[0].ServiceID = "other" }},
		{"other network", func(a *HTTPApp) { a.Backends[0].NetworkID = "other" }},
		{"other port", func(a *HTTPApp) { a.Backends[0].Port++ }},
		{"non-private address", func(a *HTTPApp) { a.Backends[0].IP = netip.MustParseAddr("192.0.2.9") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := httpGraphFixture()
			tc.edit(&a)
			if graph, err := ClientHTTPGraph([]HTTPApp{a}, nil); err == nil || graph != nil {
				t.Fatalf("accepted invalid backend: error=%v graph=%v", err, graph)
			}
		})
	}
	a := httpGraphFixture()
	a.Domains[0].Exposed = false
	a.Backends = nil
	graph, err := ClientHTTPGraph([]HTTPApp{a}, nil)
	if err != nil || len(graph["http"].(map[string]any)["services"].(map[string]any)) != 0 {
		t.Fatalf("private app must not publish a service or require a binding: %v", err)
	}
}

func TestClientHTTPGraphAuthenticatesEachReplica(t *testing.T) {
	a := httpGraphFixture()
	client := HTTPBackendTLS{Port: 8443, ServerName: "helper-aaaaaaaaaaaaaaaaaaaaaaaaaa.ingress.invalid", RootCA: "-----BEGIN CERTIFICATE-----\nfixture",
		ClientCertFile: "/run/secrets/ingress-gateway.pem", ClientKeyFile: "/run/secrets/ingress-gateway.key"}
	a.Backends[0].TLS = &client
	second := a.Backends[0]
	second.IP = netip.MustParseAddr("10.2.0.4")
	second.Port++
	other := client
	other.ServerName = "helper-bbbbbbbbbbbbbbbbbbbbbbbbbb.ingress.invalid"
	second.TLS = &other
	a.Backends = append(a.Backends, second)
	graph, err := ClientHTTPGraph([]HTTPApp{a}, nil)
	if err != nil {
		t.Fatal(err)
	}
	http := graph["http"].(map[string]any)
	services := http["services"].(map[string]any)
	transports := http["serversTransports"].(map[string]any)
	weighted := services[a.Name].(map[string]any)["weighted"].(map[string]any)["services"].([]map[string]any)
	if len(weighted) != 2 || len(transports) != 2 {
		t.Fatalf("replicas were not grouped by TLS identity: %v %v", services, transports)
	}
	for i, entry := range weighted {
		b := a.Backends[i]
		lb := services[entry["name"].(string)].(map[string]any)["loadBalancer"].(map[string]any)
		tr := transports[lb["serversTransport"].(string)].(map[string]any)
		if tr["serverName"] != b.TLS.ServerName || tr["insecureSkipVerify"] != nil ||
			!reflect.DeepEqual(tr["rootCAs"], []string{b.TLS.RootCA}) ||
			!reflect.DeepEqual(tr["certificates"], []map[string]string{{"certFile": b.TLS.ClientCertFile, "keyFile": b.TLS.ClientKeyFile}}) ||
			!reflect.DeepEqual(lb["servers"], []map[string]any{{"url": "https://" + netip.AddrPortFrom(b.IP, b.TLS.Port).String()}}) {
			t.Fatalf("replica %d did not get its own authenticated HTTPS transport: %v %v", i, lb, tr)
		}
	}
	a.Backends[1].TLS = nil
	if _, err := ClientHTTPGraph([]HTTPApp{a}, nil); err == nil {
		t.Fatal("authenticated app graph accepted a raw HTTP fallback")
	}
}

func TestFixedIngressGraphPreservesOnlyLegacyBackends(t *testing.T) {
	selected := httpGraphFixture()
	selected.Domains[0].TLS, selected.Domains[0].ViaRelay = true, true
	legacy := httpGraphFixture()
	legacy.Name = "legacy-app"
	legacy.Domains = []Domain{{Host: "legacy.example.test", Exposed: true, TLS: true}}
	p, err := NewIngressSnapshotPublisher(selected.Domains[0].Host)
	if err != nil {
		t.Fatal(err)
	}
	p.guard.fixed.RouteDir = "/fixture"
	p.preinstalledLeaf = true
	graph, err := p.ClientGraph([]HTTPApp{selected, legacy}, nil)
	if err != nil {
		t.Fatal(err)
	}
	http := graph["http"].(map[string]any)
	routers := http["routers"].(map[string]any)
	services, ok := http["services"].(map[string]any)
	if !ok {
		t.Fatal("fixed mode omitted all legacy services")
	}
	selectedHTTPS := routers["fixture-app-d0s"].(map[string]any)
	legacyHTTPS := routers["legacy-app-d0s"].(map[string]any)
	if selectedHTTPS["service"] != "noop@internal" || selectedHTTPS["tls"].(map[string]any)["certResolver"] != nil || services[selected.Name] != nil {
		t.Fatal("selected host publishes a fallback backend or an ACME resolver")
	}
	if legacyHTTPS["service"] != legacy.Name || legacyHTTPS["tls"].(map[string]any)["certResolver"] != "le" || services[legacy.Name] == nil {
		t.Fatal("legacy HTTPS lost its backend or resolver")
	}
	legacy.Domains[0].ViaRelay = true
	if _, err := p.ClientGraph([]HTTPApp{selected, legacy}, nil); err == nil {
		t.Fatal("fixed graph accepted a second relay domain")
	}
	legacy.Domains[0] = Domain{Host: selected.Domains[0].Host, Exposed: true, TLS: true}
	if _, err := p.ClientGraph([]HTTPApp{selected, legacy}, nil); err == nil {
		t.Fatal("fixed graph accepted a competing provider route for the selected domain")
	}
}

func httpGraphFixture() HTTPApp {
	return HTTPApp{Name: "fixture-app", ServiceID: "service-id", NetworkID: "network-id", Port: 8191,
		Domains: []Domain{{Host: "hook.example.test", Exposed: true}}, HiddenPaths: []string{"/metrics"},
		Backends: []HTTPBackend{{ServiceID: "service-id", NetworkID: "network-id", Port: 8191, IP: netip.MustParseAddr("10.2.0.3")}},
	}
}
