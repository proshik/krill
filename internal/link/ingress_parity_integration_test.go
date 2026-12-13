//go:build integration

package link

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/swarm"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
	"golang.org/x/crypto/bcrypt"

	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/traefik"
)

func TestClientRouteParity(t *testing.T) {
	if os.Getenv("KRILL_INGRESS_FIXTURE") != "isolated-dind" {
		t.Skip("run with internal/traefik/testdata/ingressgate/run-link-path.sh")
	}
	if _, err := os.Stat("/.dockerenv"); err != nil || os.Getenv("DOCKER_HOST") != "unix:///var/run/docker.sock" {
		t.Fatal("fixture requires its nested Docker daemon")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	ip := os.Getenv("KRILL_FIXTURE_IP")
	if !netip.MustParseAddr(ip).IsPrivate() {
		t.Fatal("fixture needs a private namespace address")
	}
	network, err := tcnetwork.New(ctx, tcnetwork.WithDriver("overlay"), tcnetwork.WithAttachable())
	pathMust(t, err)
	from := pathDocker(t, ctx, "network", "inspect", "--format", "{{(index .IPAM.Config 0).Gateway}}", "bridge")
	allow := []string{netip.PrefixFrom(netip.MustParseAddr(from), 32).String()}
	deny := []string{"192.0.2.0/24"}
	password, err := bcrypt.GenerateFromPassword([]byte("fixture-password"), bcrypt.MinCost)
	pathMust(t, err)
	users := []string{"fixture:" + string(password)}

	const (
		plain     = "plain.parity.example.test"
		shared    = "shared.parity.example.test"
		old       = "old.parity.example.test"
		blocked   = "blocked.parity.example.test"
		protected = "protected.parity.example.test"
		internal  = "internal.parity.example.test"
		panelHost = "panel.parity.example.test"
		forwarded = "fixture-forwarded"
	)
	hidden := []string{"/metrics", "/api/metrics"}
	root := []traefik.Domain{
		{Host: plain, Exposed: true},
		{Host: shared, TLS: true, Exposed: true, Primary: true, ViaRelay: true},
		{Host: old, TLS: true, RedirectToPrimary: true, Paths: []string{"/unused"}, AllowedIPs: deny, BasicAuthUsers: users},
		{Host: blocked, TLS: true, Exposed: true, AllowedIPs: deny, BasicAuthUsers: users},
		{Host: protected, TLS: true, Exposed: true, AllowedIPs: allow, BasicAuthUsers: users},
		{Host: internal, TLS: true},
	}
	api := []traefik.Domain{{Host: shared, TLS: true, Exposed: true, ViaRelay: true, Paths: []string{"/api/"}}}
	private := []traefik.Domain{{Host: "private.parity.example.test", TLS: true}}
	makeApp := func(name string, domains []traefik.Domain, port uint16) string {
		args := []string{"service", "create", "--quiet", "--detach=true", "--no-resolve-image", "--name", name, "--network", network.Name}
		labels := traefik.AppLabels(name, domains, int32(port), network.Name, hidden)
		keys := make([]string, 0, len(labels))
		for k := range labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			args = append(args, "--label", k+"="+labels[k])
		}
		return pathDocker(t, ctx, append(args, "traefik/whoami:v1.12.0", "--name="+name, "--port="+strconv.Itoa(int(port)))...)
	}
	apps := []traefik.HTTPApp{
		{Name: "fixture-root", Domains: root, Port: 8191},
		{Name: "fixture-api", Domains: api, Port: 8192},
		{Name: "fixture-private", Domains: private, Port: 8193},
	}
	for i := range apps {
		app := &apps[i]
		app.ServiceID = makeApp(app.Name, app.Domains, app.Port)
		app.NetworkID, app.HiddenPaths = network.ID, hidden
		ip := parityTaskIP(t, ctx, app.ServiceID, app.NetworkID, app.Port)
		app.Backends = []traefik.HTTPBackend{{ServiceID: app.ServiceID, NetworkID: app.NetworkID, Port: app.Port, IP: ip}}
		t.Logf("fixture backend %s in overlay %s port %d: %s", app.ServiceID, app.NetworkID, app.Port, ip)
	}

	now := time.Now()
	ca, err := NewCA(now)
	pathMust(t, err)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(ca.CertPEM)) {
		t.Fatal("cannot load fixture CA")
	}
	var certs []pathConfig
	for _, host := range []string{shared, old, blocked, protected, internal, panelHost, private[0].Host} {
		leaf, err := IssueServer(ca, host, now)
		pathMust(t, err)
		certs = append(certs, pathConfig{"certFile": leaf.CertPEM, "keyFile": leaf.KeyPEM})
	}
	panelBackend := pathHTTP(t, ip, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !panel.SecureViaGateway(r, forwarded) || r.Host != panelHost {
			http.Error(w, "panel bypass", http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, "fixture panel")
	}))
	panelGraph := func() pathConfig {
		return panel.DynamicConfig(panel.Settings{Host: panelHost, State: panel.StateActive, AllowedIPs: deny}, "http://"+panelBackend, forwarded)
	}
	legacyGraph := panelGraph()
	candidateGraph, err := traefik.ClientHTTPGraph(apps, panelGraph())
	pathMust(t, err)
	pub, err := traefik.NewIngressPublisher(shared)
	pathMust(t, err)
	_, err = pub.Protect(candidateGraph)
	pathMust(t, err)
	serveGraph := func(cfg pathConfig) string {
		cfg["tls"] = pathConfig{"certificates": certs}
		data, err := json.Marshal(cfg)
		pathMust(t, err)
		return "http://" + pathHTTP(t, ip, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(data)
		}))
	}
	legacyURL, candidateURL := serveGraph(legacyGraph), serveGraph(candidateGraph)
	start := func(name string, dockerArgs, args []string) string {
		command := []string{"run", "-d", "--pull=never", "--network", "bridge", "--name", name}
		command = append(command, dockerArgs...)
		command = append(command, "traefik:"+traefik.TraefikVersion)
		id := pathDocker(t, ctx, append(command, args...)...)
		pathDocker(t, ctx, "network", "connect", network.Name, id)
		return pathDocker(t, ctx, "inspect", "--format", "{{(index .NetworkSettings.Networks \"bridge\").IPAddress}}", id)
	}
	legacy := start("fixture-parity-legacy", []string{"--volume", "/var/run/docker.sock:/var/run/docker.sock:ro"}, []string{
		"--entrypoints.web.address=:80", "--entrypoints.websecure.address=:443", "--providers.http.endpoint=" + legacyURL,
		"--providers.http.pollInterval=500ms", "--providers.swarm.endpoint=unix:///var/run/docker.sock",
		"--providers.swarm.exposedByDefault=false", "--providers.swarm.network=" + network.Name, "--providers.swarm.refreshSeconds=1s",
	})
	candidate := start("fixture-parity-candidate", []string{"--volume", "/lab/product-plugins:/plugins-local:ro"},
		traefik.IngressCandidateArgs(candidateURL))
	if m := pathDocker(t, ctx, "inspect", "--format", "{{range .Mounts}}{{.Destination}} {{end}}{{json .HostConfig.PortBindings}}", "fixture-parity-candidate"); m != "/plugins-local {}" {
		t.Fatalf("unexpected candidate mounts or port bindings: %s", m)
	}

	probe := func(addr, method, scheme, host, authority, route string, auth bool) (parityReply, error) {
		req, err := http.NewRequestWithContext(ctx, method, scheme+"://"+host+route, nil)
		if err != nil {
			return parityReply{}, err
		}
		if authority != "" {
			req.Host = authority
		}
		if auth {
			req.SetBasicAuth("fixture", "fixture-password")
		}
		port := "80"
		if scheme == "https" {
			port = "443"
		}
		client := http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(addr, port))
				}}}
		resp, err := client.Do(req)
		if err != nil {
			return parityReply{}, err
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(io.LimitReader(resp.Body, 16384))
		return parityReply{resp.StatusCode, resp.Header.Get("Location"), resp.Header.Get("WWW-Authenticate"), string(data)}, err
	}
	for _, addr := range []string{legacy, candidate} {
		eventually(t, "panel provider on "+addr, 20*time.Second, func() bool {
			r, e := probe(addr, "GET", "https", panelHost, "", "/api/status", false)
			return e == nil && r.status == 200 && r.body == "fixture panel"
		})
	}
	eventually(t, "legacy Swarm provider serving the app", 20*time.Second, func() bool {
		r, err := probe(legacy, "GET", "http", plain, "", "/hello", false)
		return err == nil && r.status == 200 && strings.Contains(r.body, "Name: fixture-root\n")
	})

	cases := []struct {
		name, method, scheme, host, route string
		auth                              bool
		status                            int
		location, body                    string
	}{
		{"plain", "GET", "http", plain, "/hello", false, 200, "", "Name: fixture-root"},
		{"TLS redirect", "GET", "http", shared, "/x?q=%2F", false, 302, "https://" + shared + "/x?q=%2F", ""},
		{"TLS root", "GET", "https", shared, "/", false, 200, "", "Name: fixture-root"},
		{"primary redirect HTTP", "GET", "http", old, "/x?q=%2F&v=3", false, 301, "https://" + shared + "/x?q=%2F&v=3", ""},
		{"primary redirect HTTPS and method", "POST", "https", old, "/form?q=1", false, 308, "https://" + shared + "/form?q=1", ""},
		{"shared exact", "GET", "https", shared, "/api", false, 200, "", `"name":"fixture-api"`},
		{"shared nested", "GET", "https", shared, "/api/v1", false, 200, "", "Name: fixture-api"},
		{"shared sibling prefix", "GET", "https", shared, "/apiX", false, 200, "", "Name: fixture-root"},
		{"hidden metrics HTTP", "GET", "http", plain, "/metrics", false, 404, "", ""},
		{"hidden metrics TLS", "GET", "https", shared, "/METRICS;x", false, 404, "", ""},
		{"hidden nested path router", "GET", "https", shared, "/api/metrics/data", false, 404, "", ""},
		{"IP before Basic Auth", "GET", "https", blocked, "/", false, 403, "", ""},
		{"IP before auth even with credentials", "GET", "https", blocked, "/", true, 403, "", ""},
		{"Basic Auth challenge", "GET", "https", protected, "/", false, 401, "", ""},
		{"allow and authenticate", "GET", "https", protected, "/", true, 200, "", "Name: fixture-root"},
		{"internal domain on public app", "GET", "https", internal, "/", false, 404, "", ""},
		{"internal-only app", "GET", "https", private[0].Host, "/", false, 404, "", ""},
		{"panel HTTP", "GET", "http", panelHost, "/", false, 302, "https://" + panelHost + "/", ""},
		{"panel IP filter", "GET", "https", panelHost, "/", false, 403, "", ""},
		{"panel machine path", "GET", "https", panelHost, "/api/status", false, 200, "", "fixture panel"},
	}
	for _, cc := range cases {
		t.Run(cc.name, func(t *testing.T) {
			a, err := probe(legacy, cc.method, cc.scheme, cc.host, "", cc.route, cc.auth)
			pathMust(t, err)
			b, err := probe(candidate, cc.method, cc.scheme, cc.host, "", cc.route, cc.auth)
			pathMust(t, err)
			t.Logf("legacy=%d candidate=%d Location=%q challenge=%t", a.status, b.status, b.location, b.challenge != "")
			for name, got := range map[string]parityReply{"legacy": a, "candidate": b} {
				if got.status != cc.status || got.location != cc.location || !strings.Contains(got.body, cc.body) || (got.challenge != "") != (cc.status == 401) {
					t.Errorf("%s: status=%d location=%q body=%q challenge=%t; want %d %q containing %q", name, got.status, got.location, got.body, got.challenge != "", cc.status, cc.location, cc.body)
				}
			}
			if a.challenge != b.challenge {
				t.Error("authentication challenge differs")
			}
		})
	}
	if t.Failed() {
		t.FailNow()
	}
	guarded, err := probe(candidate, "GET", "https", shared, panelHost, "/api/status", false)
	pathMust(t, err)
	if guarded.status != http.StatusMisdirectedRequest || strings.Contains(guarded.body, "fixture panel") {
		t.Fatalf("guard did not precede the panel machine route: %d", guarded.status)
	}
	t.Log("candidate guard returned 421 before the otherwise reachable panel handler")
}

type parityReply struct {
	status                    int
	location, challenge, body string
}

func parityTaskIP(t *testing.T, ctx context.Context, service, network string, port uint16) netip.Addr {
	t.Helper()
	var ip netip.Addr
	eventually(t, fmt.Sprintf("one running backend of %s in %s", service, network), 20*time.Second, func() bool {
		id := pathTask(ctx, service)
		if id == "" {
			return false
		}
		var task swarm.Task
		pathMust(t, json.Unmarshal([]byte(pathDocker(t, ctx, "inspect", "--type", "task", "--format", "{{json .}}", id)), &task))
		if task.ServiceID != service || task.Spec.ContainerSpec == nil || !slices.Contains(task.Spec.ContainerSpec.Args, "--port="+strconv.Itoa(int(port))) {
			t.Fatal("unexpected scoped fixture backend")
		}
		for _, networkEntry := range task.NetworksAttachments {
			if networkEntry.Network.ID != network {
				continue
			}
			for _, addr := range networkEntry.Addresses {
				p, err := netip.ParsePrefix(addr)
				if err == nil && p.Addr().Is4() {
					ip = p.Addr()
					return true
				}
			}
		}
		return false
	})
	return ip
}
