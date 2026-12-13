//go:build integration

package traefik

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
	dockercontainer "github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	"golang.org/x/crypto/bcrypt"
)

// TestIngressGateOnRealTraefik is the first gate of KRL-005
// (tasks/KRL-005-link-ingress.md): what has to hold on the pinned gateway for
// one Krill-owned HTTPS configuration to keep :443. Everything runs on
// disposable containers and Swarm services with neutral names.
//
// The gate's services carry the labels a deploy writes, except traefik.enable.
// A gateway configured like an installation's exposes only services that opt in
// with that label, so a daemon that runs one (a developer's own Krill, with its
// own certificate resolver) never sees the gate's routers or asks a real CA for
// their hosts; the gate's gateways expose the services by a label of their own.
// G1 confirms the arrangement on a gateway that has the installation's rule.
//
// Hosts: h1 is relay-eligible (the guard pins it) and shared by application a
// (catch-all) and b (/api); h2 is b behind Basic Auth; h3 is b behind an IP
// allowlist that denies the test; r redirects to h1; panel stands for the panel;
// legacyonly exists in the legacy labels only, so only an inert router could
// ask a certificate for it; plain is a plain-HTTP domain.
func TestIngressGateOnRealTraefik(t *testing.T) {
	g := newGate(t)
	t.Run("G1-provider-isolation", g.g1)
	t.Run("G2-cross-provider-backends", g.g2)
	t.Run("G3-guard", g.g3)
	t.Run("G4-acme", g.g4)
	t.Run("G5-second-ClientHello", g.g5)
	t.Run("G6-replaced-configuration", g.g6)
	t.Run("G7-probe", g.g7)
}

const (
	gateHostH1         = "h1.example.test"
	gateHostH2         = "h2.example.test"
	gateHostH3         = "h3.example.test"
	gateHostR          = "r.example.test"
	gateHostPanel      = "panel.example.test"
	gateHostLegacyOnly = "legacyonly.example.test"
	gateHostPlain      = "plain.example.test"
	gateHostNoEP       = "noep.example.test"
	gateHostC          = "c.example.test"
	gateHostD          = "d.example.test"
	gateHostE          = "e.example.test"
	gateHostCanary     = "canary.example.test"
	gateClientEntry    = "websecure-client"
	gatePassword       = "gate-password"
	gateWhoami         = "traefik/whoami:v1.12.0"
	gateCAName         = "krl005-gate-ca"
	gateDockerSock     = "/var/run/docker.sock:/var/run/docker.sock:ro"
)

type gateGateway struct {
	name          string
	c             testcontainers.Container
	web, sec, api string
}

type gate struct {
	t        *testing.T
	ctx      context.Context
	cli      *client.Client
	tok      string
	overlay  string
	nw       *testcontainers.DockerNetwork
	admin    string // the fixture's control surface, host:port
	secret   string // the canary header's value
	htpasswd string
	caPEM    []byte
	services []string

	pub, legacy, observer *gateGateway
}

func newGate(t *testing.T) *gate {
	t.Helper()
	ctx := context.Background()
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	g := &gate{t: t, ctx: ctx, cli: cli, tok: "k5g" + strings.ToLower(rand.Text()[:6]), secret: rand.Text()}
	g.overlay = g.tok + "-net"
	hash, err := bcrypt.GenerateFromPassword([]byte(gatePassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	g.htpasswd = "u:" + string(hash)
	t.Logf("gate %s: overlay %s", g.tok, g.overlay)

	// Registered first, so it runs last: after every container and the bridge.
	t.Cleanup(g.teardown)

	if _, err := cli.NetworkCreate(ctx, g.overlay, network.CreateOptions{
		Driver: "overlay", Attachable: true, Labels: map[string]string{"krill.gate": g.tok},
	}); err != nil {
		t.Fatal(err)
	}
	g.nw, err = tcnetwork.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.nw.Remove(context.Background()) })
	runEcho(t, ctx, g.nw, "panel-echo", "panel")
	g.startFixture(t)

	// What a deploy writes for an application, without the opt-in label.
	g.createService("a", []string{"--name", "a"}, g.appLabels("a", []Domain{
		{Host: gateHostH1, TLS: true, Exposed: true, Primary: true},
		{Host: gateHostPlain, Exposed: true},
		{Host: gateHostR, TLS: true, RedirectToPrimary: true},
	}, []string{"/metrics"}))
	g.createService("b", []string{"--name", "b"}, g.appLabels("b", []Domain{
		{Host: gateHostH1, TLS: true, Exposed: true, Paths: []string{"/api"}},
		{Host: gateHostH2, TLS: true, Exposed: true, Primary: true, BasicAuthUsers: []string{g.htpasswd}},
		{Host: gateHostH3, TLS: true, Exposed: true, AllowedIPs: []string{"192.0.2.0/24"}},
		{Host: gateHostLegacyOnly, TLS: true, Exposed: true, Primary: true},
	}, nil))
	g.createService("c", []string{"--name", "c"}, g.rawLabels())
	// What a deploy would write for a relay-eligible host: its HTTPS router
	// names the TLS-ALPN resolver, which on this gateway no valid router uses.
	g.createService("e", []string{"--name", "e"}, g.relayLabels())
	g.waitRunning(90*time.Second, "a", "b", "c", "e")

	plugins, err := filepath.Abs(filepath.Join("testdata", "ingressgate", "plugins-local"))
	if err != nil {
		t.Fatal(err)
	}
	g.pub = g.startTraefik(t, "publisher", g.gatewayArgs("publisher", gateClientEntry, true),
		[]string{gateDockerSock, plugins + ":/plugins-local:ro"}, true)
	g.legacy = g.startTraefik(t, "legacy", g.gatewayArgs("legacy", "websecure", false), []string{gateDockerSock}, true)
	// An installation's gateway: it exposes only services that opt in.
	g.observer = g.startTraefik(t, "observer", []string{
		"--providers.swarm.endpoint=unix:///var/run/docker.sock",
		"--providers.swarm.exposedByDefault=false",
		"--entrypoints.web.address=:80", "--entrypoints.websecure.address=:443", "--api.insecure=true",
	}, []string{gateDockerSock}, false)

	g.upload("g-empty", "{}")
	g.upload("g-unguarded", g.generation(genOptions{name: "g-unguarded"}))
	g.upload("g-pub1", g.generation(genOptions{name: "g-pub1", pinned: []string{gateHostH1}, canaryGuard: true}))
	g.upload("g-pub2", g.generation(genOptions{name: "g-pub2", pinned: []string{}, canaryGuard: true}))
	g.upload("g-pub3", g.generation(genOptions{name: "g-pub3", pinned: []string{gateHostH1, gateHostH2}, canaryGuard: true}))
	g.use("g-empty")
	return g
}

// teardown removes the gate's Swarm services and its overlay network, and waits
// for the tasks to go before the network goes.
func (g *gate) teardown() {
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	for _, name := range g.services {
		if err := g.cli.ServiceRemove(ctx, name); err != nil && !errdefs.IsNotFound(err) {
			g.t.Errorf("remove service %s: %v", name, err)
		}
	}
	for _, name := range g.services {
		deadline := time.Now().Add(90 * time.Second)
		for {
			list, err := g.cli.ContainerList(ctx, dockercontainer.ListOptions{
				Filters: filters.NewArgs(filters.Arg("label", "com.docker.swarm.service.name="+name)),
			})
			if err == nil && len(list) == 0 {
				break
			}
			if time.Now().After(deadline) {
				g.t.Errorf("tasks of %s did not go: %d left, %v", name, len(list), err)
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(time.Second) {
		err := g.cli.NetworkRemove(ctx, g.overlay)
		if err == nil || errdefs.IsNotFound(err) {
			return
		}
		if time.Now().After(deadline) {
			g.t.Errorf("remove overlay %s: %v", g.overlay, err)
			return
		}
	}
}

func (g *gate) appLabels(svc string, domains []Domain, hidden []string) map[string]string {
	l := AppLabels(g.tok+"-"+svc, domains, 80, g.overlay, hidden)
	delete(l, "traefik.enable")
	l["krill.gate"] = g.tok
	return l
}

// relayLabels is appLabels for one TLS host with the HTTPS router's resolver
// switched to le-alpn, the label the Acceptance describes for a via_relay host.
func (g *gate) relayLabels() map[string]string {
	l := g.appLabels("e", []Domain{{Host: gateHostE, TLS: true, Exposed: true, Primary: true}}, nil)
	l["traefik.http.routers."+g.tok+"-e-d0s.tls.certresolver"] = "le-alpn"
	return l
}

// rawLabels is a router without an entrypoint, to see where Traefik puts it.
func (g *gate) rawLabels() map[string]string {
	svc := g.tok + "-c"
	return map[string]string{
		"krill.gate":                     g.tok,
		"traefik.docker.network":         g.overlay,
		"traefik.http.routers.c.rule":    "Host(`" + gateHostC + "`)",
		"traefik.http.routers.c.service": svc,
		"traefik.http.services." + svc + ".loadbalancer.server.port": "80",
	}
}

func (g *gate) createService(n string, args []string, labels map[string]string) {
	g.t.Helper()
	name := g.tok + "-" + n
	one := uint64(1)
	spec := swarm.ServiceSpec{
		Annotations: swarm.Annotations{Name: name, Labels: labels},
		TaskTemplate: swarm.TaskSpec{
			ContainerSpec: &swarm.ContainerSpec{Image: gateWhoami, Args: args},
			Networks:      []swarm.NetworkAttachmentConfig{{Target: g.overlay}},
		},
		Mode: swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &one}},
	}
	if _, err := g.cli.ServiceCreate(g.ctx, spec, types.ServiceCreateOptions{}); err != nil {
		g.t.Fatal(err)
	}
	g.services = append(g.services, name)
}

// updateService changes a service's spec and returns the IDs of the tasks that
// ran before, the baseline the gate tells the new task from.
func (g *gate) updateService(n string, change func(*swarm.ServiceSpec)) []string {
	g.t.Helper()
	name := g.tok + "-" + n
	before := g.runningTasks(name)
	cur, _, err := g.cli.ServiceInspectWithRaw(g.ctx, name, swarm.ServiceInspectOptions{})
	if err != nil {
		g.t.Fatal(err)
	}
	change(&cur.Spec)
	if _, err := g.cli.ServiceUpdate(g.ctx, cur.ID, cur.Version, cur.Spec, swarm.ServiceUpdateOptions{}); err != nil {
		g.t.Fatal(err)
	}
	return before
}

func (g *gate) runningTasks(name string) []string {
	tasks, err := g.cli.TaskList(g.ctx, swarm.TaskListOptions{Filters: filters.NewArgs(
		filters.Arg("service", name), filters.Arg("desired-state", "running"))})
	if err != nil {
		return nil
	}
	var ids []string
	for _, task := range tasks {
		if task.Status.State == swarm.TaskStateRunning {
			ids = append(ids, task.ID)
		}
	}
	return ids
}

func (g *gate) waitRunning(timeout time.Duration, names ...string) {
	g.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		done := 0
		for _, n := range names {
			if len(g.runningTasks(g.tok+"-"+n)) > 0 {
				done++
			}
		}
		if done == len(names) {
			return
		}
		if time.Now().After(deadline) {
			g.t.Fatalf("services %v not running within %s", names, timeout)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// waitReplaced waits until no task of the baseline runs any more and a new one does.
func (g *gate) waitReplaced(n string, baseline []string) {
	g.t.Helper()
	name := g.tok + "-" + n
	deadline := time.Now().Add(120 * time.Second)
	for {
		now := g.runningTasks(name)
		if len(now) > 0 && !slices.ContainsFunc(now, func(id string) bool { return slices.Contains(baseline, id) }) {
			return
		}
		if time.Now().After(deadline) {
			g.t.Fatalf("%s: its new task did not run (before %v, now %v)", name, baseline, now)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func (g *gate) startFixture(t *testing.T) {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("testdata", "ingressgate", "server", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := testcontainers.Run(g.ctx, "golang:1.26.1-alpine",
		tcnetwork.WithNetwork([]string{"gate-fixture"}, g.nw),
		testcontainers.WithFiles(testcontainers.ContainerFile{
			Reader: bytes.NewReader(src), ContainerFilePath: "/src/main.go", FileMode: 0644,
		}),
		testcontainers.WithEnv(map[string]string{"GOFLAGS": "-mod=mod", "CGO_ENABLED": "0"}),
		testcontainers.WithCmd("go", "run", "/src/main.go"),
		testcontainers.WithLabels(map[string]string{"krill.gate": g.tok}),
		testcontainers.WithExposedPorts("9090/tcp"),
		testcontainers.WithWaitStrategy(wait.ForLog("listening").WithStartupTimeout(3*time.Minute)))
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatal(err)
	}
	g.admin, err = c.PortEndpoint(g.ctx, "9090/tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Get("http://" + g.admin + "/_admin/ca.pem")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if g.caPEM, err = io.ReadAll(resp.Body); err != nil || resp.StatusCode != http.StatusOK || !bytes.Contains(g.caPEM, []byte("BEGIN CERTIFICATE")) {
		t.Fatalf("the fixture's CA certificate: %d %v", resp.StatusCode, err)
	}
}

func (g *gate) startTraefik(t *testing.T, alias string, args, binds []string, onOverlay bool) *gateGateway {
	t.Helper()
	c, err := testcontainers.Run(g.ctx, "traefik:"+TraefikVersion,
		tcnetwork.WithNetwork([]string{alias}, g.nw),
		testcontainers.WithLabels(map[string]string{"krill.gate": g.tok}),
		testcontainers.WithCmd(args...),
		testcontainers.WithExposedPorts("80/tcp", "443/tcp", "8080/tcp"),
		testcontainers.WithFiles(testcontainers.ContainerFile{Reader: bytes.NewReader(g.caPEM), ContainerFilePath: "/gate-ca.pem", FileMode: 0644}),
		testcontainers.WithHostConfigModifier(func(hc *container.HostConfig) { hc.Binds = append(hc.Binds, binds...) }),
		testcontainers.WithWaitStrategy(wait.ForListeningPort("443/tcp")))
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatal(err)
	}
	if onOverlay {
		id := c.GetContainerID()
		if err := g.cli.NetworkConnect(g.ctx, g.overlay, id, nil); err != nil {
			t.Fatal(err)
		}
	}
	gw := &gateGateway{name: alias, c: c}
	for p, dst := range map[string]*string{"80/tcp": &gw.web, "443/tcp": &gw.sec, "8080/tcp": &gw.api} {
		if *dst, err = c.PortEndpoint(g.ctx, p, ""); err != nil {
			t.Fatal(err)
		}
	}
	return gw
}

// gatewayArgs is the gateway's static configuration with one HTTPS entrypoint
// in place of websecure, the gate's provider, the offline CA and, for the
// publisher, the guard and the TLS-ALPN resolver.
func (g *gate) gatewayArgs(alias, httpsEntry string, publisher bool) []string {
	args := []string{
		"--providers.swarm.endpoint=unix:///var/run/docker.sock",
		"--providers.swarm.exposedByDefault=true",
		"--providers.swarm.constraints=Label(`krill.gate`, `" + g.tok + "`)",
		"--providers.swarm.network=" + g.overlay,
		"--providers.http.endpoint=http://gate-fixture:8080/config",
		"--providers.http.pollInterval=1s",
		"--providers.http.headers.X-Krill-Token=gate-provider-token",
		"--entrypoints.web.address=:80",
		"--entrypoints." + httpsEntry + ".address=:443",
	}
	for _, a := range gatewayTimeoutArgs {
		args = append(args, strings.ReplaceAll(a, "websecure", httpsEntry))
	}
	args = append(args,
		"--certificatesresolvers.le.acme.email="+alias+"@gate.test",
		"--certificatesresolvers.le.acme.storage=/acme-le.json",
		"--certificatesresolvers.le.acme.caserver=https://gate-fixture:8888/directory",
		"--certificatesresolvers.le.acme.cacertificates=/gate-ca.pem",
		"--certificatesresolvers.le.acme.httpchallenge=true",
		"--certificatesresolvers.le.acme.httpchallenge.entrypoint=web",
		"--api.insecure=true",
	)
	if publisher {
		args = append(args,
			"--certificatesresolvers.le-alpn.acme.email="+alias+"-alpn@gate.test",
			"--certificatesresolvers.le-alpn.acme.storage=/acme-le-alpn.json",
			"--certificatesresolvers.le-alpn.acme.caserver=https://gate-fixture:8888/directory",
			"--certificatesresolvers.le-alpn.acme.cacertificates=/gate-ca.pem",
			"--certificatesresolvers.le-alpn.acme.tlschallenge=true",
			"--experimental.localPlugins.krillguard.moduleName=krillgate",
		)
	}
	return args
}

// ---- the provider's generations ---------------------------------------------

type genOptions struct {
	name        string
	pinned      []string // nil: no guard middleware in the generation at all
	canaryGuard bool     // the guard precedes the canary's own middlewares
}

// generation is what the publisher would render: the applications' HTTPS
// routers on the client entrypoint over Swarm services, the panel's router and
// a canary router that answers its secret with the generation's name (the
// status is the noop service's 418).
func (g *gate) generation(o genOptions) string {
	svc := func(n string) string { return g.tok + "-" + n + "@swarm" }
	secure := []string{gateClientEntry}
	mws := map[string]any{
		"krill-gen":   map[string]any{"headers": map[string]any{"customResponseHeaders": map[string]string{"X-Krill-Generation": o.name}}},
		"h2-auth":     map[string]any{"basicAuth": map[string]any{"users": []string{g.htpasswd}}},
		"h3-ipallow":  map[string]any{"ipAllowList": map[string]any{"sourceRange": []string{"192.0.2.0/24"}}},
		"r-toprimary": map[string]any{"redirectRegex": map[string]any{"regex": redirectRegex, "replacement": "https://" + gateHostH1 + redirectURIToken, "permanent": redirectPermanent}},
	}
	guard := func(rest ...string) []string {
		if o.pinned == nil {
			return rest
		}
		return append([]string{"krill-guard"}, rest...)
	}
	if o.pinned != nil {
		mws["krill-guard"] = map[string]any{"plugin": map[string]any{"krillguard": map[string]any{"pinned": o.pinned}}}
	}
	router := func(rule string, priority int, service, resolver string, mw ...string) map[string]any {
		r := map[string]any{"rule": rule, "priority": priority, "entryPoints": secure, "service": service}
		if resolver != "" {
			r["tls"] = map[string]any{"certResolver": resolver}
		}
		if len(mw) > 0 {
			r["middlewares"] = mw
		}
		return r
	}
	canaryMW := []string{"krill-gen"}
	if o.canaryGuard {
		canaryMW = guard(canaryMW...)
	}
	noep := map[string]any{"rule": domainRule(gateHostNoEP, nil, nil), "service": svc("a")}
	cfg := map[string]any{"http": map[string]any{
		"routers": map[string]any{
			"canary": map[string]any{"rule": "Header(`X-Krill-Canary`, `" + g.secret + "`)", "priority": 1000000,
				"entryPoints": secure, "service": "noop@internal", "tls": map[string]any{}, "middlewares": canaryMW},
			"a-h1":     router(domainRule(gateHostH1, nil, nil), PriorityCatchAll, svc("a"), "le-alpn", guard()...),
			"b-h1-api": router(domainRule(gateHostH1, []string{"/api"}, nil), PriorityPaths, svc("b"), "le-alpn", guard()...),
			"b-h2":     router(domainRule(gateHostH2, nil, nil), PriorityCatchAll, svc("b"), "le", guard("h2-auth")...),
			"b-h3":     router(domainRule(gateHostH3, nil, nil), PriorityCatchAll, svc("b"), "le", guard("h3-ipallow")...),
			"a-r":      router(domainRule(gateHostR, nil, nil), PriorityCatchAll, svc("a"), "le", guard("r-toprimary")...),
			"panel":    router("Host(`"+gateHostPanel+"`)", PriorityCatchAll, "panel", "le", guard()...),
			"d":        router(domainRule(gateHostD, nil, nil), PriorityCatchAll, svc("d"), "le", guard()...),
			"noep":     noep,
		},
		"middlewares": mws,
		"services": map[string]any{"panel": map[string]any{"loadBalancer": map[string]any{
			"servers": []map[string]any{{"url": "http://panel-echo:80"}},
		}}},
	}}
	b, err := json.Marshal(cfg)
	if err != nil {
		g.t.Fatal(err)
	}
	return string(b)
}

// ---- the fixture's control surface ------------------------------------------

func (g *gate) adminCall(method, path, body string) {
	g.t.Helper()
	req, err := http.NewRequestWithContext(g.ctx, method, "http://"+g.admin+path, strings.NewReader(body))
	if err != nil {
		g.t.Fatal(err)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		g.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, b)
	}
}

func (g *gate) upload(name, body string) {
	g.t.Helper()
	b, _ := json.Marshal(map[string]string{"name": name, "body": body})
	g.adminCall(http.MethodPost, "/_admin/gen", string(b))
}

func (g *gate) use(name string) {
	g.t.Helper()
	g.adminCall(http.MethodPost, "/_admin/use?name="+name, "")
}

type gateEvent struct {
	kind string // new-account | new-order | challenge | finalize
	args []string
}

// events are the offline CA's: what each gateway asked each resolver for, and
// how each challenge came out.
func (g *gate) events() []gateEvent {
	g.t.Helper()
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Get("http://" + g.admin + "/_admin/events")
	if err != nil {
		g.t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Events []string `json:"events"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		g.t.Fatal(err)
	}
	var out []gateEvent
	for _, line := range body.Events {
		_, rest, _ := strings.Cut(line, " ")
		kind, args, _ := strings.Cut(rest, " ")
		var fields []string
		if kind == "challenge" {
			// account, domain, challenge type, then the outcome, spaces included
			parts := strings.SplitN(args, " ", 4)
			fields = parts
		} else {
			fields = strings.Fields(args)
		}
		out = append(out, gateEvent{kind: kind, args: fields})
	}
	return out
}

// domains are the names an account asked for.
func domains(events []gateEvent, account string) []string {
	var out []string
	for _, e := range events {
		if e.kind == "new-order" && e.args[0] == account {
			out = append(out, strings.Split(e.args[1], ",")...)
		}
	}
	return out
}

// outcomes are "type:valid" or "type:invalid (...)" per challenge of a domain.
func outcomes(events []gateEvent, account, host string) []string {
	var out []string
	for _, e := range events {
		if e.kind == "challenge" && e.args[0] == account && e.args[1] == host {
			out = append(out, e.args[2]+":"+e.args[3])
		}
	}
	return out
}

func issued(events []gateEvent, account, host string) bool {
	for _, e := range events {
		if e.kind == "finalize" && e.args[0] == account && slices.Contains(strings.Split(e.args[1], ","), host) {
			return true
		}
	}
	return false
}

// ---- requests ----------------------------------------------------------------

type gateConn struct {
	tr *http.Transport
}

type gateReply struct {
	status int
	body   string
	header http.Header
	proto  string
	reused bool
	err    error
}

// dialGate speaks to a gateway on one TLS connection, with one SNI, over
// HTTP/1.1 or HTTP/2, and reuses that connection for every request.
func dialGate(addr, sni string, h2 bool) *gateConn {
	var p http.Protocols
	p.SetHTTP1(!h2)
	p.SetHTTP2(h2)
	return &gateConn{tr: &http.Transport{
		Protocols: &p,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
		TLSClientConfig:       &tls.Config{ServerName: sni, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}, //nolint:gosec // disposable gateways; their certificates are not what is under test
		ResponseHeaderTimeout: 15 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	}}
}

func (c *gateConn) get(authority, path string, hdr http.Header) gateReply {
	var r gateReply
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { r.reused = info.Reused },
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://gate.invalid"+path, nil)
	if err != nil {
		r.err = err
		return r
	}
	req.Host = authority
	for k, vs := range hdr {
		req.Header[k] = vs
	}
	resp, err := c.tr.RoundTrip(req) // redirects are reported, not followed
	if err != nil {
		r.err = err
		return r
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	r.status, r.body, r.header, r.proto = resp.StatusCode, string(b), resp.Header, resp.Proto
	return r
}

func (c *gateConn) close() { c.tr.CloseIdleConnections() }

func gateAuth() http.Header {
	return http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte("u:"+gatePassword))}}
}

// get opens a connection for one request and closes it.
func get(gw *gateGateway, sni, authority, path string, hdr http.Header, h2 bool) gateReply {
	c := dialGate(gw.sec, sni, h2)
	defer c.close()
	return c.get(authority, path, hdr)
}

// plainRequest is a request without TLS: to :80, or to :443 for a router that
// has no TLS of its own. Redirects are reported, not followed.
func plainRequest(addr, host, path string) (int, http.Header, string) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+addr+path, nil)
	if err != nil {
		return 0, nil, err.Error()
	}
	req.Host = host
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, resp.Header, string(b)
}

// probe is the design's one-request check of a gateway's data plane: the SNI of
// a relay-eligible host and the canary's secret, with another authority.
func (g *gate) probe(gw *gateGateway, sni string, h2 bool) gateReply {
	return get(gw, sni, gateHostCanary, "/", http.Header{"X-Krill-Canary": {g.secret}}, h2)
}

func (g *gate) waitFor(what string, timeout time.Duration, ok func() bool) {
	g.t.Helper()
	deadline := time.Now().Add(timeout)
	for !ok() {
		if time.Now().After(deadline) {
			for _, gw := range []*gateGateway{g.pub, g.legacy} {
				if gw != nil {
					g.diagnose(gw)
				}
			}
			g.t.Fatalf("%s: not within %s", what, timeout)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

var ansiCodes = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// diagnose prints a gateway's errors and warnings and what it serves, for a
// timeout's report.
func (g *gate) diagnose(gw *gateGateway) {
	g.t.Helper()
	logs, err := gw.c.Logs(context.Background())
	if err == nil {
		all, _ := io.ReadAll(io.LimitReader(logs, 512<<10))
		logs.Close()
		lines := []string{}
		for _, line := range strings.Split(string(all), "\n") {
			if line = strings.TrimSpace(ansiCodes.ReplaceAllString(line, "")); strings.Contains(line, " ERR ") || strings.Contains(line, " WRN ") {
				lines = append(lines, line)
			}
		}
		if len(lines) > 12 {
			lines = lines[len(lines)-12:]
		}
		for _, line := range lines {
			g.t.Logf("%s log: %s", gw.name, line)
		}
	}
	for _, provider := range []string{"http", "swarm"} {
		g.t.Logf("%s routers (%s): %s", gw.name, provider, routersByEntry(g.routers(gw, provider)))
	}
}

// waitGeneration switches the provider and waits until the publisher answers
// with that generation, which is how the design learns what a gateway serves.
func (g *gate) waitGeneration(name string) {
	g.t.Helper()
	g.use(name)
	g.waitFor("generation "+name, 60*time.Second, func() bool {
		r := g.probe(g.pub, gateHostCanary, false)
		return r.status == http.StatusTeapot && r.header.Get("X-Krill-Generation") == name
	})
}

type gateRouter struct {
	name, status string
	using        []string
	problem      string
}

func (g *gate) routers(gw *gateGateway, provider string) []gateRouter {
	g.t.Helper()
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Get("http://" + gw.api + "/api/http/routers")
	if err != nil {
		g.t.Fatal(err)
	}
	defer resp.Body.Close()
	var raw []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		g.t.Fatal(err)
	}
	var out []gateRouter
	for _, r := range raw {
		name, _ := r["name"].(string)
		if !strings.HasSuffix(name, "@"+provider) {
			continue
		}
		gr := gateRouter{name: strings.TrimSuffix(name, "@"+provider), status: fmt.Sprint(r["status"])}
		if using, ok := r["using"].([]any); ok {
			for _, u := range using {
				gr.using = append(gr.using, fmt.Sprint(u))
			}
		}
		if p, ok := r["error"]; ok && p != nil {
			gr.problem = fmt.Sprint(p)
		}
		out = append(out, gr)
	}
	return out
}

func servedCert(addr, sni string, alpn []string) (*x509.Certificate, string, error) {
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, &tls.Config{
		ServerName: sni, NextProtos: alpn, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12, //nolint:gosec // the certificate is what is read, not trusted
	})
	if err != nil {
		return nil, "", err
	}
	defer conn.Close()
	state := conn.ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return nil, state.NegotiatedProtocol, errors.New("no certificate")
	}
	return state.PeerCertificates[0], state.NegotiatedProtocol, nil
}

func brief(r gateReply) string {
	if r.err != nil {
		return "error: " + r.err.Error()
	}
	body := strings.TrimSpace(r.body)
	if i := strings.IndexByte(body, '\n'); i >= 0 {
		body = body[:i]
	}
	loc := r.header.Get("Location")
	if len(body) > 40 {
		body = body[:40]
	}
	if loc != "" {
		return fmt.Sprintf("%d %q -> %s", r.status, body, loc)
	}
	return fmt.Sprintf("%d %q", r.status, body)
}

// ---- G1 ----------------------------------------------------------------------

// g1: with websecure absent, the HTTPS routers that deploys wrote are served
// nowhere, the `web` ones still are, a gateway with the installation's
// exposure rule sees none of the gate, and routers without an entrypoint land
// where the gate has to know.
// in makes the gate's helpers report to a subtest for as long as it runs.
// Subtests run one at a time.
func (g *gate) in(t *testing.T) func() {
	saved := g.t
	g.t = t
	return func() { g.t = saved }
}

func (g *gate) g1(t *testing.T) {
	defer g.in(t)()
	// Swarm labels are being read: the `web` routers answer on the publisher.
	g.waitFor("Swarm web routers on the publisher", 60*time.Second, func() bool {
		code, _, body := plainRequest(g.pub.web, gateHostPlain, "/")
		return code == http.StatusOK && strings.HasPrefix(body, "Name: a")
	})
	t.Log("publisher: Swarm router on web (plain-HTTP domain) answers")

	code, hdr, _ := plainRequest(g.pub.web, gateHostH1, "/webhook")
	if code < 300 || code > 308 || hdr.Get("Location") != "https://"+gateHostH1+"/webhook" {
		t.Errorf("publisher: the web redirect of a TLS domain answers %d to %q, want a redirect to https://%s/webhook", code, hdr.Get("Location"), gateHostH1)
	} else {
		t.Logf("publisher: Swarm router on web (TLS domain) answers %d to https://%s/webhook", code, gateHostH1)
	}

	// The HTTPS routers of the same labels, on the gateway without websecure.
	for _, tc := range []struct {
		sni, host, path string
		hdr             http.Header
	}{
		{gateHostH1, gateHostH1, "/", nil}, {gateHostH1, gateHostH1, "/api", nil},
		{gateHostH2, gateHostH2, "/", gateAuth()}, {gateHostH3, gateHostH3, "/", nil},
		{gateHostLegacyOnly, gateHostLegacyOnly, "/", nil}, {gateHostR, gateHostR, "/", nil},
	} {
		r := get(g.pub, tc.sni, tc.host, tc.path, tc.hdr, false)
		l := get(g.legacy, tc.sni, tc.host, tc.path, tc.hdr, false)
		if r.status != http.StatusNotFound {
			t.Errorf("publisher: the Swarm router for %s%s answers %s without websecure", tc.host, tc.path, brief(r))
		}
		if l.status == http.StatusNotFound {
			t.Errorf("control: the legacy gateway does not serve %s%s (%s)", tc.host, tc.path, brief(l))
		}
	}
	t.Log("publisher: every HTTPS-labelled Swarm router answers 404; the legacy gateway serves the same labels")

	// The labels a deploy writes for a relay-eligible host name le-alpn. The
	// publisher has that resolver; the legacy gateway, like the previous
	// release, does not.
	if r := get(g.pub, gateHostE, gateHostE, "/", nil, false); r.status != http.StatusNotFound {
		t.Errorf("publisher: the Swarm router that names le-alpn for %s answers %s", gateHostE, brief(r))
	}
	t.Logf("%s, its Swarm router naming le-alpn: the legacy gateway, which has no such resolver, answers %s",
		gateHostE, brief(get(g.legacy, gateHostE, gateHostE, "/", nil, false)))

	for _, r := range g.routers(g.pub, "swarm") {
		if r.name != "c" && slices.Contains(r.using, gateClientEntry) {
			t.Errorf("publisher: Swarm router %s is served on %s", r.name, gateClientEntry)
		}
	}
	t.Logf("publisher: Swarm routers by entrypoint: %s", routersByEntry(g.routers(g.pub, "swarm")))
	t.Logf("legacy: Swarm routers by entrypoint: %s", routersByEntry(g.routers(g.legacy, "swarm")))

	// A gateway with the installation's rule sees nothing of the gate.
	if seen := g.routers(g.observer, "swarm"); len(seen) != 0 {
		t.Errorf("a gateway with exposedByDefault=false lists %d gate routers: %v", len(seen), seen)
	} else {
		t.Log("observer (exposedByDefault=false): no gate router, so an installation's gateway on the same daemon sees none")
	}

	// Routers without an entrypoint: one from the Swarm provider, one from the HTTP provider.
	g.waitGeneration("g-unguarded")
	var noep []gateRouter
	for _, r := range g.routers(g.pub, "swarm") {
		if r.name == "c" {
			noep = append(noep, r)
		}
	}
	for _, r := range g.routers(g.pub, "http") {
		if r.name == "noep" {
			noep = append(noep, r)
		}
	}
	for _, r := range noep {
		t.Logf("router without an entrypoint: %s status=%s using=%v problem=%q", r.name, r.status, r.using, r.problem)
	}
	for _, host := range []string{gateHostC, gateHostNoEP} {
		c80, _, _ := plainRequest(g.pub.web, host, "/")
		c443plain, _, _ := plainRequest(g.pub.sec, host, "/")
		r := get(g.pub, host, host, "/", nil, false)
		t.Logf("%s: plain :80 -> %d, plain :443 -> %d, TLS :443 -> %s", host, c80, c443plain, brief(r))
	}
}

func routersByEntry(rs []gateRouter) string {
	var out []string
	for _, r := range rs {
		out = append(out, r.name+"["+strings.Join(r.using, ",")+"]")
	}
	return strings.Join(out, " ")
}

// ---- G2 ----------------------------------------------------------------------

// g2: routers of the HTTP provider over Swarm services, through shared paths,
// protections, stop, scale, task replacement, a changed port, and the router
// arriving before its service.
func (g *gate) g2(t *testing.T) {
	defer g.in(t)()
	g.waitGeneration("g-pub1")

	// The router is in the generation; its service is not there yet.
	before := get(g.pub, gateHostD, gateHostD, "/", nil, false)
	t.Logf("router for %s before its service exists: %s", gateHostD, brief(before))
	if before.status == http.StatusOK {
		t.Errorf("%s is served before its service exists", gateHostD)
	}

	type probe struct {
		name, sni, host, path string
		hdr                   http.Header
		want                  int
		body                  string
	}
	probes := []probe{
		{"shared host catch-all", gateHostH1, gateHostH1, "/", nil, 200, "Name: a"},
		{"shared host /api", gateHostH1, gateHostH1, "/api", nil, 200, "Name: b"},
		{"shared host /api/v1/x", gateHostH1, gateHostH1, "/api/v1/x", nil, 200, "Name: b"},
		{"shared host /apix", gateHostH1, gateHostH1, "/apix", nil, 200, "Name: a"},
		{"Basic Auth, no credentials", gateHostH2, gateHostH2, "/", nil, 401, ""},
		{"Basic Auth, credentials", gateHostH2, gateHostH2, "/", gateAuth(), 200, "Name: b"},
		{"IP allowlist that denies", gateHostH3, gateHostH3, "/", nil, 403, ""},
		{"redirect to the primary", gateHostR, gateHostR, "/x", nil, 301, ""},
	}
	for _, p := range probes {
		r, l := get(g.pub, p.sni, p.host, p.path, p.hdr, false), get(g.legacy, p.sni, p.host, p.path, p.hdr, false)
		if p.name == "redirect to the primary" && r.header.Get("Location") != l.header.Get("Location") {
			t.Errorf("%s: Location %q, the legacy gateway sends %q", p.name, r.header.Get("Location"), l.header.Get("Location"))
		}
		if r.status != p.want || (p.body != "" && !strings.HasPrefix(r.body, p.body)) {
			t.Errorf("publisher: %s: %s, want %d %q (legacy: %s)", p.name, brief(r), p.want, p.body, brief(l))
		}
		if l.status != p.want {
			t.Errorf("control, legacy gateway: %s: %s, want %d", p.name, brief(l), p.want)
		}
	}
	t.Log("publisher and legacy agree on shared paths, Basic Auth, the IP allowlist and the redirect")

	// The service arrives after the router, with no change to the provider.
	g.createService("d", []string{"--name", "d"}, g.appLabels("d", []Domain{{Host: gateHostD, TLS: true, Exposed: true, Primary: true}}, nil))
	g.waitRunning(90*time.Second, "d")
	g.waitFor(gateHostD+" served once its service exists", 60*time.Second, func() bool {
		return strings.HasPrefix(get(g.pub, gateHostD, gateHostD, "/", nil, false).body, "Name: d")
	})
	t.Logf("%s served once its service exists (before: %s)", gateHostD, brief(before))

	// Scale to zero and back.
	zero := uint64(0)
	g.updateService("b", func(s *swarm.ServiceSpec) { s.Mode.Replicated.Replicas = &zero })
	g.waitFor("application b scaled to zero", 90*time.Second, func() bool {
		return len(g.runningTasks(g.tok+"-b")) == 0
	})
	p, l := get(g.pub, gateHostH2, gateHostH2, "/", gateAuth(), false), get(g.legacy, gateHostH2, gateHostH2, "/", gateAuth(), false)
	t.Logf("scaled to zero: publisher answers %s, legacy %s", brief(p), brief(l))
	if p.status == 200 || l.status == 200 {
		t.Errorf("a scaled-to-zero application is still served (publisher %d, legacy %d)", p.status, l.status)
	}
	one := uint64(1)
	g.updateService("b", func(s *swarm.ServiceSpec) { s.Mode.Replicated.Replicas = &one })
	g.waitRunning(90*time.Second, "b")
	g.waitFor("application b back", 60*time.Second, func() bool {
		return get(g.pub, gateHostH2, gateHostH2, "/", gateAuth(), false).status == 200
	})

	// A task replacement.
	base := g.updateService("a", func(s *swarm.ServiceSpec) { s.TaskTemplate.ForceUpdate++ })
	g.waitReplaced("a", base)
	g.waitFor("application a after its task was replaced", 60*time.Second, func() bool {
		return strings.HasPrefix(get(g.pub, gateHostH1, gateHostH1, "/", nil, false).body, "Name: a")
	})
	t.Log("a replaced task serves again")

	// A changed port: the router still names the same Swarm service.
	base = g.updateService("d", func(s *swarm.ServiceSpec) {
		s.TaskTemplate.ContainerSpec.Args = []string{"--name", "d", "--port", "8080"}
		s.Annotations.Labels["traefik.http.services."+g.tok+"-d.loadbalancer.server.port"] = "8080"
	})
	g.waitReplaced("d", base)
	g.waitFor(gateHostD+" on its new port", 60*time.Second, func() bool {
		return strings.HasPrefix(get(g.pub, gateHostD, gateHostD, "/", nil, false).body, "Name: d")
	})
	if r := get(g.legacy, gateHostD, gateHostD, "/", nil, false); !strings.HasPrefix(r.body, "Name: d") {
		t.Errorf("control: the legacy gateway does not follow the new port: %s", brief(r))
	}
	t.Logf("%s serves on its new port, on the publisher (%s) and on the legacy gateway", gateHostD,
		brief(get(g.pub, gateHostD, gateHostD, "/", nil, false)))
}

// ---- G3 ----------------------------------------------------------------------

// g3: the guard the pinned image loaded confines every request of a pinned
// connection to that host, before auth, redirect and backend, on HTTP/1.1 and
// HTTP/2, and other connections are left alone.
func (g *gate) g3(t *testing.T) {
	defer g.in(t)()
	g.waitGeneration("g-pub1")
	type tc struct {
		name, sni, authority, path string
		hdr                        http.Header
		want                       int
		body                       string
	}
	for _, c := range []tc{
		{"tunnel: same host", gateHostH1, gateHostH1, "/", nil, 200, "Name: a"},
		{"tunnel: shared path", gateHostH1, gateHostH1, "/api", nil, 200, "Name: b"},
		{"tunnel: other host, with credentials", gateHostH1, gateHostH2, "/", gateAuth(), 421, ""},
		{"tunnel: other host, no credentials", gateHostH1, gateHostH2, "/", nil, 421, ""},
		{"tunnel: allowlisted host", gateHostH1, gateHostH3, "/", nil, 421, ""},
		{"tunnel: redirect host", gateHostH1, gateHostR, "/", nil, 421, ""},
		{"tunnel: panel", gateHostH1, gateHostPanel, "/", nil, 421, ""},
		{"tunnel: same host with a port suffix", gateHostH1, gateHostH1 + ":443", "/", nil, 421, ""},
		{"tunnel: same host with a trailing dot", gateHostH1, gateHostH1 + ".", "/", nil, 421, ""},
		{"tunnel: upper-case SNI", strings.ToUpper(gateHostH1), gateHostH1, "/", nil, 200, "Name: a"},
		{"tunnel: upper-case authority", gateHostH1, strings.ToUpper(gateHostH1), "/", nil, 200, "Name: a"},
		{"direct: Basic Auth without credentials", gateHostH2, gateHostH2, "/", nil, 401, ""},
		{"direct: Basic Auth with credentials", gateHostH2, gateHostH2, "/", gateAuth(), 200, "Name: b"},
		{"direct: IP allowlist", gateHostH3, gateHostH3, "/", nil, 403, ""},
		{"direct: another host from an unpinned SNI, as today", gateHostH2, gateHostPanel, "/", nil, 200, "panel"},
	} {
		for _, h2 := range []bool{false, true} {
			r := get(g.pub, c.sni, c.authority, c.path, c.hdr, h2)
			if r.status != c.want || (c.body != "" && !strings.HasPrefix(r.body, c.body)) {
				t.Errorf("%s (HTTP/%d): %s, want %d %q", c.name, protoMajor(h2), brief(r), c.want, c.body)
			} else if !h2 {
				t.Logf("%s: %s", c.name, brief(r))
			}
		}
	}

	// An absolute request target: authority from the target, Host header from the SNI's host.
	if r := rawRequest(g.pub.sec, gateHostH1, "GET https://"+gateHostPanel+"/ HTTP/1.1\r\nHost: "+gateHostH1+"\r\nConnection: close\r\n\r\n"); strings.Contains(r, "panel") {
		t.Errorf("absolute request target for the panel reached it: %q", r)
	} else {
		t.Logf("absolute request target for the panel: %s", firstLine(r))
	}

	// Several HTTP/2 streams on one connection.
	c := dialGate(g.pub.sec, gateHostH1, true)
	defer c.close()
	a := c.get(gateHostH1, "/", nil)
	b := c.get(gateHostPanel, "/", nil)
	d := c.get(gateHostH1, "/api", nil)
	if a.proto != "HTTP/2.0" || !b.reused || !d.reused {
		t.Errorf("streams did not share one HTTP/2 connection: proto %q, reused %t %t", a.proto, b.reused, d.reused)
	}
	if a.status != 200 || b.status != 421 || d.status != 200 {
		t.Errorf("HTTP/2 streams on one connection: %s | %s | %s", brief(a), brief(b), brief(d))
	} else {
		t.Logf("HTTP/2, three streams on one connection: %s | %s | %s", brief(a), brief(b), brief(d))
	}
	c.close()

	// Unpinning and pinning arrive with the generation.
	g.waitGeneration("g-pub2")
	if r := get(g.pub, gateHostH1, gateHostPanel, "/", nil, false); r.status != 200 {
		t.Errorf("with h1 unpinned, the panel is still refused: %s", brief(r))
	}
	g.waitGeneration("g-pub3")
	if r := get(g.pub, gateHostH2, gateHostPanel, "/", nil, false); r.status != 421 {
		t.Errorf("with h2 pinned, the panel from an h2 connection is served: %s", brief(r))
	}
	t.Log("pinning follows the generation: unpinned h1 lets the panel through, a newly pinned h2 refuses it")
	g.waitGeneration("g-pub1")
}

func protoMajor(h2 bool) int {
	if h2 {
		return 2
	}
	return 1
}

// rawRequest writes one HTTP/1.1 request over a fresh TLS connection and
// returns the whole response.
func rawRequest(addr, sni, request string) string {
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, &tls.Config{
		ServerName: sni, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12, //nolint:gosec // disposable gateway
	})
	if err != nil {
		return "error: " + err.Error()
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	if _, err := conn.Write([]byte(request)); err != nil {
		return "error: " + err.Error()
	}
	b, err := io.ReadAll(conn)
	if err != nil && len(b) == 0 {
		return "error: " + err.Error()
	}
	return string(b)
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return strings.TrimSpace(s)
}

// ---- G4 ----------------------------------------------------------------------

// g4: what each gateway asked each resolver for, whether an offline validator
// gets through, and what a TLS-ALPN connection can and cannot do.
func (g *gate) g4(t *testing.T) {
	defer g.in(t)()
	g.waitGeneration("g-pub1")
	want := map[string][]string{
		"publisher-alpn": {gateHostH1, gateHostE},
		"publisher":      {gateHostH2, gateHostH3, gateHostR, gateHostPanel, gateHostD},
		"legacy":         {gateHostH1, gateHostH2, gateHostH3, gateHostR, gateHostLegacyOnly},
	}
	g.waitFor("every certificate issued", 240*time.Second, func() bool {
		ev := g.events()
		for acct, hosts := range want {
			for _, host := range hosts {
				if !issued(ev, acct, host) {
					return false
				}
			}
		}
		return true
	})
	ev := g.events()
	for _, acct := range []string{"publisher-alpn", "publisher", "legacy"} {
		t.Logf("%s asked for: %s", acct, strings.Join(domains(ev, acct), ", "))
	}

	// What only an inert Swarm router can have asked the publisher's le
	// resolver for: no router of the publisher's generation names these hosts
	// with that resolver (h1's names le-alpn, legacyonly has no router there).
	asked, fromInert := domains(ev, "publisher"), []string{}
	for _, host := range []string{gateHostH1, gateHostLegacyOnly} {
		if slices.Contains(asked, host) {
			fromInert = append(fromInert, host)
		}
	}
	t.Logf("inert Swarm routers made the publisher's le resolver ask for: %v", fromInert)

	// The label a deploy writes for a relay-eligible host names le-alpn: its
	// inert router registers with the resolver that serves TLS-ALPN on :443.
	if o := outcomes(ev, "publisher-alpn", gateHostE); !slices.Contains(o, "tls-alpn-01:valid") {
		t.Errorf("publisher: the inert router naming le-alpn did not get its TLS-ALPN validation for %s: %v", gateHostE, o)
	} else {
		t.Logf("the inert router naming le-alpn (%s): validated over TLS-ALPN by the publisher alone", gateHostE)
	}

	// Each challenge was validated against the gateway for real.
	for host, kind := range map[string]string{gateHostH2: "http-01", gateHostH3: "http-01", gateHostR: "http-01", gateHostPanel: "http-01", gateHostD: "http-01"} {
		if o := outcomes(ev, "publisher", host); !slices.Contains(o, kind+":valid") {
			t.Errorf("publisher: %s %s not validated: %v", host, kind, o)
		}
	}
	if o := outcomes(ev, "publisher-alpn", gateHostH1); !slices.Contains(o, "tls-alpn-01:valid") {
		t.Errorf("publisher: TLS-ALPN for %s not validated: %v", gateHostH1, o)
	} else {
		t.Log("publisher: the client resolver alone completed a TLS-ALPN validation")
	}
	for _, host := range []string{gateHostH1, gateHostLegacyOnly} {
		if o := outcomes(ev, "legacy", host); !slices.Contains(o, "http-01:valid") {
			t.Errorf("legacy: %s http-01 not validated: %v", host, o)
		}
	}

	// The issued certificates are what the gateways serve.
	for _, c := range []struct {
		addr, sni string
	}{
		{g.pub.sec, gateHostH1}, {g.pub.sec, gateHostH2}, {g.legacy.sec, gateHostLegacyOnly},
	} {
		g.waitFor("the issued certificate for "+c.sni, 60*time.Second, func() bool {
			cert, _, err := servedCert(c.addr, c.sni, nil)
			return err == nil && cert.Issuer.CommonName == gateCAName
		})
		t.Logf("%s: served certificate issued by %s", c.sni, gateCAName)
	}

	// A TLS-ALPN connection with no challenge in flight is refused; the
	// relay's own test checks the passthrough (see ingress_acme_integration_test.go).
	cert, proto, err := servedCert(g.pub.sec, gateHostH1, []string{"acme-tls/1"})
	if err == nil {
		t.Errorf("an acme-tls/1 connection was accepted with no challenge (negotiated %q, issuer %s)", proto, cert.Issuer.CommonName)
	} else {
		t.Logf("acme-tls/1 alone, no challenge in flight: %v", err)
	}

	// A mixed offer negotiates HTTP and is guarded.
	mixed, proto, err := dialMixed(g.pub.sec, gateHostH1)
	if err != nil {
		t.Fatal(err)
	}
	defer mixed.close()
	if r := mixed.get(gateHostPanel, "/", nil); proto == "acme-tls/1" || r.status != http.StatusMisdirectedRequest {
		t.Errorf("a mixed offer negotiated %q and its request answered %s, want an HTTP protocol and 421", proto, brief(r))
	} else {
		t.Logf("a mixed offer negotiated %q; a request for the panel on that h1 connection: %s", proto, brief(r))
	}
}

// dialMixed opens one TLS connection that offers acme-tls/1 beside the HTTP
// protocols, with a transport that speaks what was negotiated.
func dialMixed(addr, sni string) (*gateConn, string, error) {
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, &tls.Config{
		ServerName: sni, NextProtos: []string{"acme-tls/1", "h2", "http/1.1"}, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12, //nolint:gosec // disposable gateway
	})
	if err != nil {
		return nil, "", err
	}
	proto := conn.ConnectionState().NegotiatedProtocol
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetHTTP2(true)
	return &gateConn{tr: &http.Transport{
		Protocols:             &p,
		DialTLSContext:        func(context.Context, string, string) (net.Conn, error) { return conn, nil },
		ResponseHeaderTimeout: 15 * time.Second,
	}}, proto, nil
}

// ---- G5 ----------------------------------------------------------------------

var helloRetryRequestRandom = []byte{
	0xCF, 0x21, 0xAD, 0x74, 0xE5, 0x9A, 0x61, 0x11, 0xBE, 0x1D, 0x8C, 0x02, 0x1E, 0x65, 0xB8, 0x91,
	0xC2, 0xA2, 0x11, 0x16, 0x7A, 0xBB, 0x8C, 0x5E, 0x07, 0x9E, 0x09, 0xE2, 0xC8, 0xA8, 0x33, 0x9C,
}

// g5: the gateway's TLS stack keeps the SNI and the ALPN of the first
// ClientHello through the second one that a HelloRetryRequest asks for. The
// design relies on it: a tunnel connection is pinned by the SNI the relay saw.
func (g *gate) g5(t *testing.T) {
	defer g.in(t)()
	for _, c := range []struct {
		name, sni string
		alpn      []string
	}{
		{"control: the second ClientHello repeats the first", gateHostH1, []string{"h2", "http/1.1"}},
		{"the second ClientHello names another host", gateHostPanel, []string{"h2", "http/1.1"}},
		{"the second ClientHello offers another ALPN", gateHostH1, []string{"acme-tls/1"}},
	} {
		res, err := helloRetry(g.pub.sec, gateHostH1, []string{"h2", "http/1.1"}, c.sni, c.alpn)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		switch {
		case strings.HasPrefix(res, "no HelloRetryRequest"):
			t.Errorf("%s: the probe did not reach a second ClientHello: %s", c.name, res)
		case strings.HasPrefix(c.name, "control"):
			if res != "server-hello" {
				t.Errorf("%s: the gateway answered %s, want a ServerHello", c.name, res)
			}
		case res == "server-hello":
			t.Errorf("%s: the gateway went on with the handshake", c.name)
		}
		t.Logf("%s: %s", c.name, res)
	}
}

// helloRetry sends a ClientHello that makes the gateway answer with a
// HelloRetryRequest, then a second one, and reports what it answered to that:
// "server-hello", "alert <code> <name>", or why nothing could be read.
func helloRetry(addr, sni string, alpn []string, sni2 string, alpn2 []string) (string, error) {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	random, session, key := make([]byte, 32), make([]byte, 32), make([]byte, 32)
	_, _ = rand.Read(random)
	_, _ = rand.Read(session)
	_, _ = rand.Read(key)
	// A key share for a group the gateway does not take makes it ask again.
	if _, err := conn.Write(clientHelloRecord(sni, alpn, 0x0100, random, session, make([]byte, 256))); err != nil {
		return "", err
	}
	typ, payload, err := readRecord(conn)
	if err != nil {
		return "", err
	}
	if typ != 22 || len(payload) < 38 || !bytes.Equal(payload[6:38], helloRetryRequestRandom) {
		return fmt.Sprintf("no HelloRetryRequest (record %d)", typ), nil
	}
	if _, err := conn.Write(clientHelloRecord(sni2, alpn2, 0x001d, random, session, key)); err != nil {
		return "", err
	}
	typ, payload, err = readRecord(conn)
	if err != nil {
		return "nothing after the second ClientHello: " + err.Error(), nil
	}
	switch typ {
	case 21:
		name := alertName(payload[1])
		if name != "" {
			name = " " + name
		}
		return fmt.Sprintf("alert %d%s", payload[1], name), nil
	case 22:
		if bytes.Equal(payload[6:38], helloRetryRequestRandom) {
			return "another HelloRetryRequest", nil
		}
		return "server-hello", nil
	}
	return fmt.Sprintf("record %d", typ), nil
}

// readRecord reads one TLS record, past the change-cipher-spec records that
// stand between the records of a TLS 1.3 handshake.
func readRecord(conn net.Conn) (byte, []byte, error) {
	for {
		head := make([]byte, 5)
		if _, err := io.ReadFull(conn, head); err != nil {
			return 0, nil, err
		}
		body := make([]byte, int(head[3])<<8|int(head[4]))
		if _, err := io.ReadFull(conn, body); err != nil {
			return 0, nil, err
		}
		if head[0] != 20 {
			return head[0], body, nil
		}
	}
}

func alertName(code byte) string {
	switch code {
	case 10:
		return "unexpected_message"
	case 40:
		return "handshake_failure"
	case 47:
		return "illegal_parameter"
	case 50:
		return "decode_error"
	}
	return ""
}

func be16(v int) []byte { return []byte{byte(v >> 8), byte(v)} }

func extension(typ uint16, body []byte) []byte {
	return append(append(be16(int(typ)), be16(len(body))...), body...)
}

// clientHelloRecord is a TLS 1.3 ClientHello with x25519 as its only group and
// one key share, of group and as long as key, in its record. Its signature
// algorithms and cipher suite are ones the gateway takes.
func clientHelloRecord(sni string, alpn []string, group uint16, random, session, key []byte) []byte {
	name := append(append([]byte{0}, be16(len(sni))...), sni...)         // a host_name entry
	entry := append(append(be16(int(group)), be16(len(key))...), key...) // a KeyShareEntry
	var exts [][]byte
	exts = append(exts, extension(0, append(be16(len(name)), name...)))                  // server_name
	exts = append(exts, extension(43, []byte{2, 0x03, 0x04}))                            // supported_versions: TLS 1.3
	exts = append(exts, extension(10, []byte{0, 2, 0x00, 0x1d}))                         // supported_groups: x25519
	exts = append(exts, extension(51, append(be16(len(entry)), entry...)))               // key_share: client_shares holding one entry
	exts = append(exts, extension(13, []byte{0, 6, 0x04, 0x03, 0x08, 0x04, 0x08, 0x07})) // signature_algorithms
	exts = append(exts, extension(45, []byte{1, 1}))                                     // psk_key_exchange_modes
	if len(alpn) > 0 {
		var list []byte
		for _, proto := range alpn {
			list = append(list, byte(len(proto)))
			list = append(list, proto...)
		}
		exts = append(exts, extension(16, append(be16(len(list)), list...))) // application_layer_protocol_negotiation
	}
	var raw []byte
	for _, e := range exts {
		raw = append(raw, e...)
	}
	body := []byte{0x03, 0x03}
	body = append(body, random...)
	body = append(body, byte(len(session)))
	body = append(body, session...)
	body = append(body, 0x00, 0x02, 0x13, 0x01) // cipher_suites: TLS_AES_128_GCM_SHA256
	body = append(body, 0x01, 0x00)             // compression_methods: null
	body = append(body, byte(len(raw)>>8), byte(len(raw)))
	body = append(body, raw...)
	msg := append([]byte{1, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}, body...)
	return append([]byte{22, 0x03, 0x03, byte(len(msg) >> 8), byte(len(msg))}, msg...)
}

// ---- G6 ----------------------------------------------------------------------

// g6 records what a replaced generation does to connections the previous one
// accepted. The design closes the tunnel connection on an invalidation and
// does not rely on this; the numbers say whether it has to.
func (g *gate) g6(t *testing.T) {
	defer g.in(t)()
	for _, h2 := range []bool{false, true} {
		proto := fmt.Sprintf("HTTP/%d", protoMajor(h2))
		// Pinned, then unpinned: the panel was refused on this connection.
		t.Run(proto+"-unpin", func(t *testing.T) {
			g.established(t, h2, "g-pub1", "g-pub2", gateHostH1, gateHostPanel, http.StatusMisdirectedRequest)
		})
		// Unpinned, then pinned: the panel was served on this connection.
		t.Run(proto+"-pin", func(t *testing.T) {
			g.established(t, h2, "g-pub2", "g-pub1", gateHostPanel, gateHostPanel, http.StatusOK)
		})
	}
	g.waitGeneration("g-pub1")
}

// established opens a connection under one generation and asks for first and
// then second, which the old generation answers with was. It switches the
// generation and asks for second again on the same connection, once a second,
// until the connection changes its answer, is not reused, or fails.
func (g *gate) established(t *testing.T, h2 bool, from, to, first, second string, was int) {
	t.Helper()
	defer g.in(t)()
	g.waitGeneration(from)
	c := dialGate(g.pub.sec, gateHostH1, h2)
	defer c.close()
	if r := c.get(first, "/", nil); r.err != nil {
		t.Fatalf("%s: the first request: %v", from, r.err)
	}
	if r := c.get(second, "/", nil); r.err != nil || r.status != was || !r.reused {
		t.Fatalf("%s: before the switch the connection answers %s, want %d on a reused connection", from, brief(r), was)
	}
	switched := time.Now()
	g.waitGeneration(to)
	fresh := get(g.pub, gateHostH1, second, "/", nil, h2)
	if fresh.status == was {
		t.Errorf("%s -> %s: a new connection still answers %d", from, to, was)
	}
	t.Logf("HTTP/%d, %s -> %s: a new connection answers %d", protoMajor(h2), from, to, fresh.status)
	for {
		r := c.get(second, "/", nil)
		switch {
		case r.err != nil:
			t.Logf("HTTP/%d, %s -> %s: the old connection failed %s after the switch: %v",
				protoMajor(h2), from, to, time.Since(switched).Round(time.Second), r.err)
			return
		case !r.reused:
			t.Logf("HTTP/%d, %s -> %s: the old connection was not reused %s after the switch",
				protoMajor(h2), from, to, time.Since(switched).Round(time.Second))
			return
		case r.status != was:
			t.Logf("HTTP/%d, %s -> %s: the old connection answers %d %s after the switch (was %d)",
				protoMajor(h2), from, to, r.status, time.Since(switched).Round(time.Second), was)
			return
		case time.Since(switched) > 30*time.Second:
			t.Logf("HTTP/%d, %s -> %s: the old connection still answers %d 30 s after the switch", protoMajor(h2), from, to, was)
			return
		}
		time.Sleep(time.Second)
	}
}

// ---- G7 ----------------------------------------------------------------------

// g7: the design's one-request probe tells a legacy data plane, an unguarded
// configuration and a guarded one apart, and a gateway whose guard did not
// load serves nothing in its place.
func (g *gate) g7(t *testing.T) {
	defer g.in(t)()
	for _, h2 := range []bool{false, true} {
		proto := fmt.Sprintf("HTTP/%d", protoMajor(h2))
		if r := g.probe(g.legacy, gateHostH1, h2); r.status != http.StatusNotFound {
			t.Errorf("%s: the probe on the legacy gateway: %s, want 404", proto, brief(r))
		}
		g.use("g-empty")
		g.waitFor(proto+" the empty generation on the publisher", 60*time.Second, func() bool {
			return g.probe(g.pub, gateHostH1, false).status == http.StatusNotFound
		})
		if r := g.probe(g.pub, gateHostH1, h2); r.status != http.StatusNotFound {
			t.Errorf("%s: the probe on a gateway with no publisher configuration: %s, want 404", proto, brief(r))
		}
		g.waitGeneration("g-unguarded")
		if r := g.probe(g.pub, gateHostH1, h2); r.status != http.StatusTeapot || r.header.Get("X-Krill-Generation") != "g-unguarded" {
			t.Errorf("%s: the probe on an unguarded configuration: %s, want 418 with the generation", proto, brief(r))
		}
		g.waitGeneration("g-pub1")
		if r := g.probe(g.pub, gateHostH1, h2); r.status != http.StatusMisdirectedRequest {
			t.Errorf("%s: the probe on a guarded configuration: %s, want 421", proto, brief(r))
		}
		if r := g.probe(g.pub, gateHostCanary, h2); r.status != http.StatusTeapot || r.header.Get("X-Krill-Generation") != "g-pub1" {
			t.Errorf("%s: the probe with another SNI: %s, want 418 with the generation", proto, brief(r))
		}
		t.Logf("%s probe: legacy 404 | no configuration 404 | unguarded 418 g-unguarded | guarded 421 | guarded with another SNI 418 g-pub1", proto)
	}

	t.Run("guard-that-did-not-load", func(t *testing.T) {
		defer g.in(t)()
		broken, err := filepath.Abs(filepath.Join("testdata", "ingressgate", "plugins-broken"))
		if err != nil {
			t.Fatal(err)
		}
		bw := g.startTraefik(t, "broken", g.gatewayArgs("broken", gateClientEntry, true),
			[]string{gateDockerSock, broken + ":/plugins-local:ro"}, true)
		last := gateReply{}
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
			for _, host := range []string{gateHostH1, gateHostCanary} {
				if last = g.probe(bw, host, false); last.status == http.StatusTeapot {
					t.Fatalf("the gateway served its canary without the guard: %s", brief(last))
				}
			}
			time.Sleep(time.Second)
		}
		if last.status != http.StatusNotFound {
			t.Errorf("a gateway whose guard did not load answers the probe %s, want 404", brief(last))
		}
		logs, err := bw.c.Logs(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer logs.Close()
		all, _ := io.ReadAll(logs)
		if !bytes.Contains(all, []byte("Plugins are disabled")) {
			t.Errorf("the gateway did not report its disabled plugin; its log ends with:\n%s", tail(string(all), 600))
		}
		t.Logf("a gateway whose guard did not load: the probe answers %s", brief(last))
	})
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}
