//go:build integration

package server_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/swarm"
	dockerclient "github.com/docker/docker/client"

	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"
	"github.com/proshik/krill/internal/traefik"
)

func TestClientIngressSnapshotProvider(t *testing.T) {
	ctx, ip := ingressProviderFixture(t)
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	secret, err := panel.EnsureSecret(ctx, q)
	providerMust(t, err)
	tokens := panel.DeriveTokens(secret)
	const host = "panel.publisher.example.test"
	const marker = "fixture panel backend"
	upstreamMux := http.NewServeMux()
	upstreamMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !panel.SecureViaGateway(r, tokens.Forwarded) || r.Host != host {
			http.Error(w, "not via panel", http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, marker)
	})
	upstream := serveIngressFixture(t, ip, upstreamMux)
	pub, err := traefik.NewIngressSnapshotPublisher(host)
	providerMust(t, err)
	srv := server.New(config.Config{}, auth.NewService(q), org.NewService(q), q, nil, nil, nil, nil)
	srv.SetPanelGateway(tokens, "http://"+upstream, nil)
	srv.SetClientIngressPublisher(pool, pub, nil)
	router := srv.Router()
	upstreamMux.Handle(panel.ProviderPath, router)
	addr := serveIngressFixture(t, ip, router)
	endpoint := "http://" + addr + panel.ProviderPath
	client := &http.Client{Timeout: 3 * time.Second}
	poll := func(provider, forwarded string, want int) []byte {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		providerMust(t, err)
		if provider != "" {
			r.Header.Set(panel.ProviderHeader, provider)
		}
		if forwarded != "" {
			r.Header.Set(panel.ForwardedHeader, forwarded)
		}
		resp, err := client.Do(r)
		providerMust(t, err)
		defer resp.Body.Close()
		payload, err := io.ReadAll(io.LimitReader(resp.Body, 65536))
		providerMust(t, err)
		if resp.StatusCode != want {
			t.Fatalf("provider status=%d, want %d", resp.StatusCode, want)
		}
		if want != http.StatusOK {
			if json.Valid(payload) {
				t.Fatal("provider returned a graph on a denied or failed request")
			}
		} else if resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatal("provider graph may be cached")
		}
		return payload
	}
	poll("", "", http.StatusNotFound)
	poll("invalid", "", http.StatusNotFound)
	poll("", tokens.Forwarded, http.StatusNotFound)
	poll(tokens.Provider, tokens.Forwarded, http.StatusNotFound)
	poll(tokens.Provider, "unexpected", http.StatusNotFound)
	poll(tokens.Provider, "", http.StatusInternalServerError)
	providerMust(t, q.SetPanelDomainPending(ctx, host))
	first := poll(tokens.Provider, "", http.StatusOK)
	if again := poll(tokens.Provider, "", http.StatusOK); !bytes.Equal(again, first) {
		t.Fatal("identical provider graph changed between healthy polls")
	}

	ca, err := link.NewCA(time.Now())
	providerMust(t, err)
	leaf, err := link.IssueServer(ca, host, time.Now())
	providerMust(t, err)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(ca.CertPEM)) {
		t.Fatal("cannot load fixture CA")
	}
	fixtureProvider := serveIngressFixture(t, ip, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		var graph map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &graph); err != nil {
			t.Error("fixture received invalid publisher JSON")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		graph["tls"] = map[string]any{"certificates": []map[string]string{{"certFile": leaf.CertPEM, "keyFile": leaf.KeyPEM}}}
		w.Header().Set("Content-Type", rec.Header().Get("Content-Type"))
		w.Header().Set("Cache-Control", rec.Header().Get("Cache-Control"))
		if err := json.NewEncoder(w).Encode(graph); err != nil {
			t.Error("fixture could not attach its certificate")
		}
	}))
	gatewayEndpoint := "http://" + fixtureProvider + panel.ProviderPath
	networkID := ingressDocker(t, ctx, "network", "create", "--driver", "overlay", "fixture-publisher")
	args := []string{"service", "create", "--quiet", "--detach=true", "--no-resolve-image", "--name", "fixture-publisher-gateway",
		"--network", networkID, "--publish", "mode=host,target=80,published=80", "--publish", "mode=host,target=443,published=443",
		"--mount", "type=bind,src=/lab/product-plugins,dst=/plugins-local,readonly", "traefik:" + traefik.TraefikVersion}
	gateway := ingressDocker(t, ctx, append(args, traefik.IngressProviderArgs(gatewayEndpoint, panel.ProviderHeader, tokens.Provider)...)...)
	engine := ingressFixtureEngine(t)
	observe := func() (string, string, error) {
		probeCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		return pub.Observe(probeCtx, engine, gateway, "127.0.0.1:443", host, gatewayEndpoint, panel.ProviderHeader, tokens.Provider, roots)
	}
	waitGeneration := func(previous string) (task, generation string) {
		t.Helper()
		waitIngressFixture(t, ctx, "gateway serving a ready snapshot", func() bool {
			var err error
			task, generation, err = observe()
			return err == nil && task != "" && generation != "" && generation != previous
		})
		return task, generation
	}
	task, generation := waitGeneration("")
	// Multiple Traefik polls must keep the first wire representation and proof.
	if again := poll(tokens.Provider, "", http.StatusOK); !bytes.Equal(again, first) {
		t.Fatal("polled graph was replaced without a policy change")
	}
	gotTask, gotGen, err := observe()
	providerMust(t, err)
	if gotTask != task || gotGen != generation {
		t.Fatal("the same serving task lost its unchanged generation")
	}

	gatewayClient := http.Client{
		Timeout:       2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				_, port, err := net.SplitHostPort(address)
				if err != nil {
					return nil, err
				}
				return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
			}},
	}
	requestPanel := func(url string, want int, body string) {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		providerMust(t, err)
		if want == http.StatusNotFound {
			r.Header.Set(panel.ProviderHeader, tokens.Provider)
		}
		resp, err := gatewayClient.Do(r)
		providerMust(t, err)
		defer resp.Body.Close()
		got, err := io.ReadAll(io.LimitReader(resp.Body, 65536))
		providerMust(t, err)
		if resp.StatusCode != want || (body != "" && string(got) != body) || (want != http.StatusOK && json.Valid(got)) {
			t.Fatalf("gateway response status=%d, want %d", resp.StatusCode, want)
		}
	}
	requestPanel("http://"+host+"/", http.StatusFound, "")
	requestPanel("https://"+host+"/api/status", http.StatusOK, marker)
	requestPanel("https://"+host+panel.ProviderPath, http.StatusNotFound, "")
	providerMust(t, q.SetPanelAllowedIPs(ctx, "192.0.2.0/24"))
	newTask, changed := waitGeneration(generation)
	if newTask != task {
		t.Fatal("policy change also replaced the gateway task")
	}
	requestPanel("https://"+host+"/", http.StatusForbidden, "")
	requestPanel("https://"+host+"/api/status", http.StatusOK, marker)
	t.Log("authenticated snapshot served on :80/:443; identical polls preserved generation and a policy change updated the same task")

	_, err = pool.Exec(ctx, "ALTER TABLE domains RENAME TO fixture_unavailable_domains")
	providerMust(t, err)
	poll(tokens.Provider, "", http.StatusInternalServerError)
	if _, _, err := observe(); err == nil {
		t.Fatal("a failed partial read confirmed the old serving generation")
	}
	requestPanel("https://"+host+"/api/status", http.StatusOK, marker)
	_, err = pool.Exec(ctx, "ALTER TABLE fixture_unavailable_domains RENAME TO domains")
	providerMust(t, err)
	_, recovered := waitGeneration(changed)
	t.Log("partial database read returned 500 and invalidated proof while Traefik retained its direct panel route")

	user, err := q.CreateUser(ctx, db.CreateUserParams{Email: "fixture@example.test", PasswordHash: "fixture"})
	providerMust(t, err)
	o, err := q.CreateOrganization(ctx, db.CreateOrganizationParams{Name: "Fixture", Slug: "fixture", OwnerID: user.ID})
	providerMust(t, err)
	p, err := q.CreateProject(ctx, db.CreateProjectParams{OrganizationID: o.ID, Name: "Fixture", Slug: "fixture"})
	providerMust(t, err)
	env, err := q.CreateEnvironment(ctx, db.CreateEnvironmentParams{ProjectID: p.ID, Name: "Fixture", Slug: "fixture"})
	providerMust(t, err)
	app, err := q.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: env.ID, Name: "Fixture", SourceType: "image", Domain: "app.publisher.example.test", Port: 8192})
	providerMust(t, err)
	domain, err := q.CreateDomain(ctx, db.CreateDomainParams{ApplicationID: app.ID, Host: app.Domain, Tls: true, Exposed: true, ViaRelay: true})
	providerMust(t, err)
	poll(tokens.Provider, "", http.StatusInternalServerError)
	if _, _, err := observe(); err == nil {
		t.Fatal("an unbound app left the old snapshot ready")
	}
	providerMust(t, q.DeleteDomain(ctx, domain.ID))
	waitGeneration(recovered)
	t.Log("an exposed app with no safe binding refused the whole snapshot; removal restored a new generation")
}

func TestSwarmBackendAddressLifetime(t *testing.T) {
	ctx, _ := ingressProviderFixture(t)
	engine := ingressFixtureEngine(t)
	networkID := ingressDocker(t, ctx, "network", "create", "--driver", "overlay", "--internal", "--subnet", "10.119.27.0/29", "fixture-address-lifetime")
	create := func(name string) string {
		return ingressDocker(t, ctx, "service", "create", "--quiet", "--detach=true", "--no-resolve-image",
			"--name", name, "--network", networkID, "traefik/whoami:v1.12.0", "--port=8191")
	}
	inspect := func(id string) swarm.Service {
		t.Helper()
		svc, _, err := engine.ServiceInspectWithRaw(ctx, id, swarm.ServiceInspectOptions{})
		providerMust(t, err)
		if svc.ID != id {
			t.Fatal("inspect did not resolve the exact service")
		}
		return svc
	}
	vip := func(svc swarm.Service) netip.Addr {
		t.Helper()
		if len(svc.Spec.TaskTemplate.Networks) != 1 || svc.Spec.TaskTemplate.Networks[0].Target != networkID || len(svc.Endpoint.Ports) != 0 {
			t.Fatal("unexpected backend fixture networks or ports")
		}
		for _, v := range svc.Endpoint.VirtualIPs {
			if v.NetworkID == networkID {
				address, err := netip.ParsePrefix(v.Addr)
				providerMust(t, err)
				return address.Addr()
			}
		}
		t.Fatal("service has no VIP on its fixture network")
		return netip.Addr{}
	}
	tasks := func(id string) []swarm.Task {
		t.Helper()
		running, err := engine.TaskList(ctx, swarm.TaskListOptions{Filters: filters.NewArgs(filters.Arg("service", id))})
		providerMust(t, err)
		return running
	}
	waitTask := func(id, prior string) (string, netip.Addr) {
		t.Helper()
		var taskID string
		var addr netip.Addr
		waitIngressFixture(t, ctx, "running fixture backend with an overlay allocation", func() bool {
			for _, task := range tasks(id) {
				if task.ServiceID != id || task.ID == prior || task.DesiredState != swarm.TaskStateRunning || task.Status.State != swarm.TaskStateRunning {
					continue
				}
				for _, net := range task.NetworksAttachments {
					if net.Network.ID == networkID && len(net.Addresses) == 1 {
						a, err := netip.ParsePrefix(net.Addresses[0])
						providerMust(t, err)
						taskID, addr = task.ID, a.Addr()
						return true
					}
				}
			}
			return false
		})
		return taskID, addr
	}

	id := create("fixture-allocation-first")
	initialTask, firstIP := waitTask(id, "")
	firstVIP := vip(inspect(id))
	ingressDocker(t, ctx, "service", "update", "--detach=true", "--force", id)
	replacedTask, secondIP := waitTask(id, initialTask)
	if got := vip(inspect(id)); got != firstVIP {
		t.Fatalf("same service changed VIP on task replacement: %s → %s", firstVIP, got)
	}
	t.Logf("service %s network %s: task %s (%s) → %s (%s); VIP stayed %s", id, networkID, initialTask, firstIP, replacedTask, secondIP, firstVIP)
	ingressDocker(t, ctx, "service", "scale", "--detach=true", id+"=0")
	waitIngressFixture(t, ctx, "scale-to-zero drain", func() bool {
		for _, task := range tasks(id) {
			if task.DesiredState == swarm.TaskStateRunning || task.Status.State == swarm.TaskStateRunning {
				return false
			}
		}
		return true
	})
	if got := vip(inspect(id)); got != firstVIP {
		t.Fatalf("scale-to-zero released the live service VIP: %s → %s", firstVIP, got)
	}
	t.Logf("scale-to-zero: no running tasks, VIP still %s", firstVIP)
	ingressDocker(t, ctx, "service", "rm", id)
	waitIngressFixture(t, ctx, "original service deleted", func() bool {
		_, _, err := engine.ServiceInspectWithRaw(ctx, id, swarm.ServiceInspectOptions{})
		return dockerclient.IsErrNotFound(err)
	})

	var reusedVIP, reusedTask bool
	for i := 0; i < 5 && (!reusedVIP || !reusedTask); i++ {
		next := create(fmt.Sprintf("fixture-allocation-%d", i))
		if next == id {
			t.Fatal("new service reused the old ID")
		}
		_, ip := waitTask(next, "")
		currentVIP := vip(inspect(next))
		t.Logf("next service %s on same overlay: VIP %s, task IP %s", next, currentVIP, ip)
		reusedVIP = reusedVIP || currentVIP == firstVIP || ip == firstVIP
		reusedTask = reusedTask || ip == firstIP || ip == secondIP || currentVIP == firstIP || currentVIP == secondIP
		ingressDocker(t, ctx, "service", "rm", next)
	}
	if !reusedVIP || !reusedTask {
		t.Fatalf("allocator evidence incomplete: prior VIP reused=%v, prior task address reused=%v", reusedVIP, reusedTask)
	}
	t.Log("both locator kinds were reallocated after deletion; no traffic was sent to any retired address")
}

func ingressFixtureEngine(t *testing.T) *dockerclient.Client {
	t.Helper()
	engine, err := dockerclient.NewClientWithOpts(dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation())
	providerMust(t, err)
	t.Cleanup(func() { _ = engine.Close() })
	return engine
}

func ingressDocker(t *testing.T, ctx context.Context, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(ctx, "docker", args...).Output()
	if err != nil {
		t.Fatalf("fixture Docker %s %s: %v", args[0], args[1], err)
	}
	return strings.TrimSpace(string(out))
}

func waitIngressFixture(t *testing.T, ctx context.Context, what string, ready func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	timer := time.NewTicker(100 * time.Millisecond)
	defer timer.Stop()
	for !ready() {
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", what, ctx.Err())
		case <-timer.C:
		}
	}
}

func ingressProviderFixture(t *testing.T) (context.Context, string) {
	t.Helper()
	if os.Getenv("KRILL_INGRESS_FIXTURE") != "isolated-dind" {
		t.Skip("run with internal/traefik/testdata/ingressgate/run-link-path.sh")
	}
	if _, err := os.Stat("/.dockerenv"); err != nil || os.Getenv("DOCKER_HOST") != "unix:///var/run/docker.sock" {
		t.Fatal("fixture requires its nested Docker daemon")
	}
	ip := os.Getenv("KRILL_FIXTURE_IP")
	if p := net.ParseIP(ip); !p.IsPrivate() {
		t.Fatal("fixture requires a private namespace IP")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 95*time.Second)
	t.Cleanup(cancel)
	return ctx, ip
}

func serveIngressFixture(t *testing.T, ip string, handler http.Handler) string {
	t.Helper()
	listener, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	providerMust(t, err)
	s := &http.Server{Handler: handler, ReadHeaderTimeout: 3 * time.Second}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := s.Serve(listener); err != nil && err != http.ErrServerClosed {
			t.Errorf("fixture server: %v", err)
		}
	}()
	t.Cleanup(func() {
		_ = s.Close()
		<-done
	})
	return listener.Addr().String()
}

func providerMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
