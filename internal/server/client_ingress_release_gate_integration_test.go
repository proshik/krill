//go:build integration

package server_test

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/swarm"
	dockerclient "github.com/docker/docker/client"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/traefik"
)

const (
	rcAdmin      = "operator@rc.example.test"
	rcPassword   = "fixture-only-login"
	rcStorageKey = "fixture-only-storage-key"
	rcLink       = "link.rc.example.test"
	rcPanel      = "panel.rc.example.test"
	rcPlain      = "plain.rc.example.test"
	rcSite       = "site.rc.example.test"
)

func TestIngressLocalReleaseRelay(t *testing.T) {
	if os.Getenv("KRILL_FIXTURE_RC_ROLE") != "relay" {
		t.Skip("relay is launched only by the isolated release gate")
	}
	ctx, ip := ingressProviderFixture(t)
	signals, stop := signal.NotifyContext(ctx, syscall.SIGTERM)
	defer stop()
	providerMust(t, os.WriteFile("/lab/relay-test.pid", []byte(fmt.Sprintf("%d\n", os.Getpid())), 0600))
	startReleaseBinary(t, ctx, ip, ingressFixtureEngine(t))
	<-signals.Done()
	if ctx.Err() != nil {
		t.Fatalf("relay fixture was not stopped by its runner: %v", ctx.Err())
	}
}

func TestIngressLocalReleaseCandidate(t *testing.T) {
	if os.Getenv("KRILL_FIXTURE_RC_ROLE") != "client" {
		t.Skip("run with internal/traefik/testdata/ingressgate/run-link-path.sh")
	}
	ctx, ip := ingressProviderFixture(t)
	relayIP := os.Getenv("KRILL_FIXTURE_RELAY_IP")
	if addr := net.ParseIP(relayIP); !addr.IsPrivate() || relayIP == ip || relayIP == os.Getenv("KRILL_FIXTURE_WORKER_IP") {
		t.Fatal("relay is not in a separate private fixture namespace")
	}
	manager := ingressFixtureEngine(t)
	stock := startReleaseBinary(t, ctx, ip, manager)
	remote, node := lifecycleWorker(t)
	worker, closeWorker, err := remote(ctx, node)
	providerMust(t, err)
	defer closeWorker()
	platform, err := deliveryNodePlatform(ctx, manager, worker, node)
	providerMust(t, err)
	t.Logf("PASS fixture worker joined: manager assignment and remote daemon agree (%s, %s/%s)", node, platform.OS, platform.Architecture)

	client := releaseLogin(t, ctx, ip)
	relay := releaseLogin(t, ctx, relayIP)
	client.form("/link/role", url.Values{"role": {"client"}})
	relay.form("/link/role", url.Values{"role": {"relay"}, "link_host": {rcLink}})
	if client.status().Role != "client" || relay.status().LinkHost != rcLink {
		t.Fatal("normal Link role settings did not persist")
	}
	waitIngressFixture(t, ctx, "stock relay's TLS passthrough on :443", func() bool {
		c, err := (&tls.Dialer{NetDialer: &net.Dialer{Timeout: time.Second}, Config: &tls.Config{
			ServerName: rcLink, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12,
		}}).DialContext(ctx, "tcp", net.JoinHostPort(relayIP, "443"))
		if err != nil {
			return false
		}
		defer c.Close()
		peer := c.(*tls.Conn).ConnectionState().PeerCertificates[0]
		return peer.VerifyHostname(rcLink) == nil
	})
	code := releaseCookie(t, relay.form("/link/codes", url.Values{"peer": {"fixture-client"}, "addr": {net.JoinHostPort(relayIP, "443")}}), "krill_flash_link_code")
	client.form("/link/pair", url.Values{"code": {code}})
	waitIngressFixture(t, ctx, "authenticated Link connection visible on both real stock processes", func() bool {
		c, r := client.status(), relay.status()
		return c.Client != nil && c.Client.State == "connected" && c.Client.RelaySNI == rcLink && c.Client.RelayCASHA256 != "" &&
			len(r.Peers) == 1 && r.Peers[0].Name == "fixture-client" && r.Peers[0].Connected
	})
	t.Log("PASS stock paired Link: UI pairing code used relay :443, both authenticated status APIs report connected")

	const network = "krill-net"
	img, _, err := manager.ImageInspectWithRaw(ctx, "traefik/whoami:v1.12.0")
	providerMust(t, err)
	const service = "fixture-rc-ordinary"
	args := []string{"service", "create", "--quiet", "--detach=true", "--no-resolve-image", "--name", service,
		"--network", network, "--constraint", "node.id==" + node}
	for k, v := range traefik.AppLabels(service, []traefik.Domain{
		{Host: rcPlain, Exposed: true}, {Host: rcSite, Exposed: true, TLS: true},
	}, 8191, network, nil) {
		args = append(args, "--label", k+"="+v)
	}
	ingressDocker(t, ctx, append(args, img.ID, "--port=8191", "--name=fixture-rc-ordinary")...)
	client.form("/panel-domain", url.Values{"host": {rcPanel}})
	assertBaseline := func() {
		t.Helper()
		for _, c := range []struct{ scheme, host, path, marker string }{
			{"http", rcPlain, "/", service}, {"https", rcSite, "/", service}, {"https", rcPanel, "/login", "/login"},
		} {
			waitIngressFixture(t, ctx, "ordinary "+c.scheme+" route "+c.host, func() bool {
				status, body, err := releaseGatewayRequest(ctx, ip, c.scheme, c.host, c.path, http.MethodGet, true)
				return err == nil && status == http.StatusOK && strings.Contains(body, c.marker)
			})
		}
		for _, host := range []string{rcSite, rcPanel} {
			_, _, err := releaseGatewayRequest(ctx, ip, "https", host, "/login", http.MethodGet, false)
			var certErr *tls.CertificateVerificationError
			if !errors.As(err, &certErr) {
				t.Fatalf("expected untrusted fixture fallback certificate on %s, got %v", host, err)
			}
		}
	}
	assertBaseline()
	row, err := stock.q.GetPanelGateway(ctx)
	providerMust(t, err)
	if row.State != panel.StatePending || row.Host != rcPanel {
		t.Fatal("the stock panel is not pending the real certificate confirmation")
	}
	t.Log("PASS baseline routes: direct HTTP/HTTPS app marker and pending panel login over TLS; trusted certificate was not present")

	secret.Init(rcStorageKey)
	plain, err := secret.Dec(row.Secret)
	secret.Init("")
	providerMust(t, err)
	graph := client.graph(panel.DeriveTokens(plain).Provider)
	if !strings.Contains(graph, rcPanel) || strings.Contains(graph, service) || strings.Contains(graph, "krillingressguard") {
		t.Fatal("expected the authenticated stock publisher to expose only its legacy panel HTTP routes")
	}
	gateway := inspectReleaseGateway(t, ctx, manager)
	if !gateway.swarmProvider || gateway.ingressPlugin || gateway.alpnResolver || gateway != stock.gateway {
		t.Fatalf("stock :443 gateway was not the same legacy task: %+v", gateway)
	}
	for _, scheme := range []string{"https", "http"} {
		status, _, err := releaseGatewayRequest(ctx, relayIP, scheme, rcSite, "/fixture-webhook", http.MethodPost, true)
		providerMust(t, err)
		if status != http.StatusNotFound {
			t.Fatalf("unpublished host on stock relay %s: status=%d, want 404", scheme, status)
		}
		t.Logf("stock relay POST without an ingress route: %s status=%d", scheme, status)
	}
	t.Logf("FAIL release activation (%s): no installed ingress activation; stock gateway still Swarm+panel HTTP provider, no ingress guard or le-alpn", stock.version)

	workerLab := "FAIL"
	if t.Run("worker-delivery-lab", TestIngressHelperImageDelivery) {
		workerLab = "PASS"
	}
	assertBaseline()
	st := client.status().Client
	if got := inspectReleaseGateway(t, ctx, manager); got != gateway || st == nil || st.State != "connected" {
		t.Fatal("the independent worker lab changed the stock gateway or the base Link connection")
	}
	manifest := fmt.Sprintf("release=NO-GO\nversion=%s\nfirst_blocker=no installed ingress activation or preflight\n"+
		"fresh_stock_postgres_binary_gateway=PASS schema=%d\nworker_join=PASS fixture_only\nworker_image_delivery=%s fixture_only\nproduct_worker_preflight=UNVERIFIED not_wired\n"+
		"stock_paired_link=PASS\nexplicit_ingress_activation=FAIL stock_legacy_gateway_only\nrelay_unpublished_post=404 on_80_and_443\n"+
		"authorized_https_webhook=UNVERIFIED\ntls_alpn_issuance_and_renewal=UNVERIFIED\nmanual_and_emergency_return=UNVERIFIED\n"+
		"ordinary_http_https_and_pending_panel=PASS fallback_tls_only\ntrusted_site_and_panel_certificate=UNVERIFIED\n",
		stock.version, stock.schema, workerLab)
	providerMust(t, os.WriteFile("/lab/release-gate-manifest.txt", []byte(manifest), 0600))
	t.Log("release=NO-GO; test PASS means the blocker reproduced and the independent checks passed")
}

type releaseStock struct {
	q       *db.Queries
	version string
	schema  int
	gateway releaseGateway
}

func startReleaseBinary(t *testing.T, ctx context.Context, ip string, cli *dockerclient.Client) releaseStock {
	t.Helper()
	if os.Getenv("TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE") != "/var/run/docker.sock" || os.Getenv("TESTCONTAINERS_RYUK_DISABLED") != "" {
		t.Fatal("release fixture requires both nested socket settings and Ryuk")
	}
	for _, ref := range []string{"postgres:16-alpine", "testcontainers/ryuk:0.13.0", "traefik:" + traefik.TraefikVersion} {
		_, _, err := cli.ImageInspectWithRaw(ctx, ref)
		providerMust(t, err)
	}
	pg, err := postgres.Run(ctx, "postgres:16-alpine", postgres.WithDatabase("krill"), postgres.WithUsername("krill"), postgres.WithPassword("fixture-db"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(30*time.Second)))
	if pg != nil {
		t.Cleanup(func() { providerMust(t, testcontainers.TerminateContainer(pg)) })
	}
	providerMust(t, err)
	ps, err := cli.ContainerList(ctx, container.ListOptions{Filters: filters.NewArgs(filters.Arg("label", "org.testcontainers.ryuk=true"))})
	providerMust(t, err)
	if len(ps) != 1 {
		t.Fatal("expected one nested Ryuk reaper")
	}
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable")
	providerMust(t, err)
	pool, err := pgxpool.New(ctx, dsn)
	providerMust(t, err)
	t.Cleanup(pool.Close)
	var fresh bool
	providerMust(t, pool.QueryRow(ctx, "SELECT to_regclass('schema_migrations') IS NULL").Scan(&fresh))
	if !fresh {
		t.Fatal("fixture DB was migrated before starting Krill")
	}
	before, err := cli.ServiceList(ctx, swarm.ServiceListOptions{})
	providerMust(t, err)
	if len(before) != 0 {
		t.Fatal("expected clean Swarm before stock start")
	}
	binary := "/lab/krill"
	out, err := exec.CommandContext(ctx, binary, "--version").Output()
	providerMust(t, err)
	version := strings.TrimSpace(string(out))
	if version != "krill fixture-current" {
		t.Fatalf("unexpected stock binary version=%q", version)
	}
	cmd := exec.Command(binary)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "DOCKER_HOST=unix:///var/run/docker.sock", "KRILL_DOCKER_HOST=unix:///var/run/docker.sock",
		"KRILL_LISTEN_ADDR=:18080", "KRILL_ADVERTISE_ADDR=" + ip, "KRILL_DATABASE_URL=" + dsn,
		"KRILL_ADMIN_EMAIL=" + rcAdmin, "KRILL_ADMIN_PASSWORD=" + rcPassword, "KRILL_BASE_DOMAIN=rc.example.test",
		"KRILL_SECRET_KEY=" + rcStorageKey, "KRILL_UPDATE_CHECK_INTERVAL=0", "KRILL_BUILD_PRUNE_INTERVAL=0"}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	providerMust(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("stock process exit: %v", err)
			} else {
				t.Log("stock process exit=0")
			}
		case <-time.After(15 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			t.Error("stock process did not stop within the fixture budget")
		}
	})
	waitReleaseLoginPage(t, ctx, ip)
	var schema int
	var dirty, viaRelay bool
	providerMust(t, pool.QueryRow(ctx, "SELECT version, dirty FROM schema_migrations").Scan(&schema, &dirty))
	providerMust(t, pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema='public' AND table_name='domains' AND column_name='via_relay')").Scan(&viaRelay))
	if dirty || !viaRelay {
		t.Fatal("fresh stock startup did not finish the ingress schema migration")
	}
	q := db.New(pool)
	a, err := q.GetUserByEmail(ctx, rcAdmin)
	providerMust(t, err)
	if !a.IsAdmin {
		t.Fatal("fresh stock startup did not seed the instance operator")
	}
	gateway := inspectReleaseGateway(t, ctx, cli)
	t.Logf("PASS fresh stock binary boot: version=%q schema=%d dirty=%t Traefik=%s task=%s host ports=80,443 Ryuk=running",
		version, schema, dirty, traefik.TraefikVersion, gateway.task)
	return releaseStock{q, version, schema, gateway}
}

type releaseGateway struct {
	service, task, box                         string
	version                                    uint64
	swarmProvider, ingressPlugin, alpnResolver bool
}

func inspectReleaseGateway(t *testing.T, ctx context.Context, cli *dockerclient.Client) releaseGateway {
	t.Helper()
	svc, _, err := cli.ServiceInspectWithRaw(ctx, traefik.ServiceName, swarm.ServiceInspectOptions{})
	providerMust(t, err)
	spec := svc.Spec.TaskTemplate.ContainerSpec
	if spec == nil || strings.Split(spec.Image, "@")[0] != "traefik:"+traefik.TraefikVersion || svc.Spec.EndpointSpec == nil {
		t.Fatal("the stock binary did not create the pinned gateway")
	}
	for _, port := range []uint32{80, 443} {
		if !slices.ContainsFunc(svc.Spec.EndpointSpec.Ports, func(p swarm.PortConfig) bool {
			return p.PublishMode == "host" && p.PublishedPort == port && p.TargetPort == port
		}) {
			t.Fatalf("stock gateway missing host-mode %d", port)
		}
	}
	tasks, err := cli.TaskList(ctx, swarm.TaskListOptions{Filters: filters.NewArgs(filters.Arg("service", svc.ID), filters.Arg("desired-state", "running"))})
	providerMust(t, err)
	if len(tasks) != 1 || tasks[0].Status.State != swarm.TaskStateRunning || tasks[0].Status.ContainerStatus == nil {
		t.Fatal("expected exactly one running stock gateway task")
	}
	box, err := cli.ContainerInspect(ctx, tasks[0].Status.ContainerStatus.ContainerID)
	providerMust(t, err)
	if !box.State.Running {
		t.Fatal("stock gateway container is not running")
	}
	for _, source := range box.HostConfig.DNS {
		if source != "127.0.0.1" {
			t.Fatalf("non-fixture DNS configured on nested gateway: %s", source)
		}
	}
	args := strings.Join(spec.Args, " ")
	return releaseGateway{svc.ID, tasks[0].ID, box.ID, svc.Version.Index, strings.Contains(args, "--providers.swarm.endpoint="),
		strings.Contains(args, "krillingressguard"), strings.Contains(args, "--certificatesresolvers.le-alpn.")}
}

type releaseSession struct {
	t                   *testing.T
	ctx                 context.Context
	client              *http.Client
	base, org, operator string
}

func waitReleaseLoginPage(t *testing.T, ctx context.Context, ip string) {
	t.Helper()
	httpc := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	waitIngressFixture(t, ctx, "stock HTTP router after startup", func() bool {
		resp, err := httpc.Get("http://" + net.JoinHostPort(ip, "18080") + "/login")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
}

func releaseLogin(t *testing.T, ctx context.Context, ip string) releaseSession {
	t.Helper()
	waitReleaseLoginPage(t, ctx, ip)
	jar, err := cookiejar.New(nil)
	providerMust(t, err)
	c := releaseSession{t: t, ctx: ctx, base: "http://" + net.JoinHostPort(ip, "18080"), client: &http.Client{
		Jar: jar, Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	login := c.send(http.MethodPost, "/login", url.Values{"email": {rcAdmin}, "password": {rcPassword}}, "", "")
	_ = releaseCookie(t, login, auth.CookieName)
	home := c.send(http.MethodGet, "/", nil, "", "")
	_ = home.Body.Close()
	loc := home.Header.Get("Location")
	parts := strings.Split(strings.Trim(loc, "/"), "/")
	if home.StatusCode < 300 || home.StatusCode >= 400 || len(parts) < 2 || parts[0] != "orgs" {
		t.Fatal("stock login did not reach the fresh default organization")
	}
	c.org = "/orgs/" + parts[1]
	c.operator = releaseCookie(t, c.form("/api-tokens", url.Values{"name": {"gate-operator"}, "level": {"operator"}, "expires": {"never"}}), "krill_flash_token")
	return c
}

func (c releaseSession) form(path string, values url.Values) *http.Response {
	c.t.Helper()
	resp := c.send(http.MethodPost, c.org+path, values, "", "")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		c.t.Fatalf("operator form %s returned %d", path, resp.StatusCode)
	}
	return resp
}

func (c releaseSession) status() api.LinkStatus {
	c.t.Helper()
	resp := c.send(http.MethodGet, "/api/v1/link", nil, c.operator, "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		c.t.Fatalf("stock Link status returned %d", resp.StatusCode)
	}
	var status api.LinkStatus
	providerMust(c.t, json.NewDecoder(resp.Body).Decode(&status))
	return status
}

func (c releaseSession) graph(token string) string {
	c.t.Helper()
	resp := c.send(http.MethodGet, panel.ProviderPath, nil, "", token)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		c.t.Fatalf("authenticated stock provider returned %d", resp.StatusCode)
	}
	p, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	providerMust(c.t, err)
	return string(p)
}

func (c releaseSession) send(method, path string, form url.Values, bearer, provider string) *http.Response {
	c.t.Helper()
	r, err := http.NewRequestWithContext(c.ctx, method, c.base+path, strings.NewReader(form.Encode()))
	providerMust(c.t, err)
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	if provider != "" {
		r.Header.Set(panel.ProviderHeader, provider)
	}
	resp, err := c.client.Do(r)
	providerMust(c.t, err)
	return resp
}

func releaseCookie(t *testing.T, resp *http.Response, name string) string {
	t.Helper()
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusSeeOther {
		for _, c := range resp.Cookies() {
			if c.Name == name && c.Value != "" {
				return c.Value
			}
		}
	}
	t.Fatalf("stock endpoint did not provide the expected %s cookie (status %d)", name, resp.StatusCode)
	return ""
}

func releaseGatewayRequest(ctx context.Context, ip, scheme, host, path, method string, fallback bool) (int, string, error) {
	tr := &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: fallback, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(ip, port))
		}}
	httpc := &http.Client{Transport: tr, Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	r, err := http.NewRequestWithContext(ctx, method, scheme+"://"+host+path, nil)
	if err != nil {
		return 0, "", err
	}
	resp, err := httpc.Do(r)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, string(body), err
}
