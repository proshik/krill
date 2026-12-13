//go:build integration

package traefik

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"strconv"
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
	mobynetwork "github.com/moby/moby/api/types/network"
	"github.com/testcontainers/testcontainers-go"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	isolationLabel       = "krill.fixture.run"
	isolationLegacyLabel = "krill.fixture.legacy"
	isolationPortLabel   = "krill.fixture.backend-port"
	isolationApp         = "app.publisher.example.test"
	isolationHook        = "hook.publisher.example.test"
	isolationPanel       = "panel.publisher.example.test"
	isolationPlain       = "plain.publisher.example.test"
	isolationObserver    = "isolation-fixture"
	isolationClient      = "isolation-client"
	isolationDocker      = "/var/run/docker.sock"
)

// TestIngressPublisherWithSwarmProviderOff checks route and ACME ownership,
// not Link authorization. The test process stands in for the Krill publisher:
// each snapshot reads running Swarm tasks over the local Docker API and stages
// the result in an isolated HTTP server that Traefik polls. Traefik's legacy
// control reads the same services' old routing labels; the candidate cannot.
func TestIngressPublisherWithSwarmProviderOff(t *testing.T) {
	l := newIsolationLab(t)
	appID := l.createService("app", "fixture-app-v1", 8191, true)
	hookID := l.createService("hook", "fixture-hook", 8192, false)
	app := l.waitBackend(appID, "", 8191)
	hook := l.waitBackend(hookID, "", 8192)
	l.publish(app, hook, false)

	candidate := l.gateway(isolationClient, []string{
		"--entrypoints.web.address=:80", "--entrypoints.websecure.address=:443",
		"--providers.http.endpoint=http://" + isolationObserver + ":8080/candidate.json",
		"--providers.http.pollInterval=1s",
	}, "candidate", true, "80/tcp", "443/tcp", "8080/tcp")
	legacy := l.gateway("isolation-legacy", []string{
		"--entrypoints.web.address=:80", "--entrypoints.websecure.address=:443",
		"--providers.swarm.endpoint=unix://" + isolationDocker,
		"--providers.swarm.exposedByDefault=true",
		"--providers.swarm.constraints=Label(`" + isolationLegacyLabel + "`, `" + l.run + "`)",
		"--providers.swarm.network=" + l.overlayName,
		"--providers.swarm.refreshSeconds=1s",
	}, "legacy", true, "443/tcp", "8080/tcp")
	relay := l.gateway("isolation-relay", []string{
		"--entrypoints.websecure.address=:443",
		"--providers.http.endpoint=http://" + isolationObserver + ":8080/relay.json",
		"--providers.http.pollInterval=1s",
	}, "", false, "443/tcp", "8080/tcp")

	direct := l.waitReply(candidate, true, isolationHook, http.StatusOK, "Name: fixture-hook\n")
	forwarded := l.waitReply(relay, true, isolationHook, http.StatusOK, "Name: fixture-hook\n")
	if len(direct.cert) == 0 || !bytes.Equal(direct.cert, forwarded.cert) {
		t.Fatal("relay and direct requests did not receive the same client certificate")
	}
	l.checkInventory(relay, "/api/tcp/routers", map[string]string{"relay-hook@http": isolationHook})
	l.checkInventory(relay, "/api/http/routers", nil)
	t.Log("PASS: relay has just the hook TCP route; the allowed request returned the client's identical leaf certificate and expected backend marker")

	l.checkStage(candidate, legacy, false)
	l.replaceApp(appID)
	changed := l.waitBackend(appID, app.task, 8193)
	l.publish(changed, hook, true)
	l.checkStage(candidate, legacy, true)
	t.Log("PASS: republishing the discovered replacement task on its new port served fixture-app-v2 over HTTPS and HTTP")
}

type isolationLab struct {
	t           *testing.T
	ctx         context.Context
	docker      *client.Client
	run         string
	bridge      *testcontainers.DockerNetwork
	overlay     string // network ID, not a guessed subnet or interface
	overlayName string
	fixture     testcontainers.Container
	ca          []byte
}

func newIsolationLab(t *testing.T) *isolationLab {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
	t.Cleanup(cancel)
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	l := &isolationLab{t: t, ctx: ctx, docker: cli, run: "publisher-" + strings.ToLower(rand.Text()[:10])}
	t.Logf("fixture inventory label: %s=%s", isolationLabel, l.run)
	t.Cleanup(func() {
		defer cli.Close()
		l.checkCleanup()
	})
	// Do not pull images or initialize a swarm as a side effect of the gate.
	for _, image := range []string{"traefik:" + TraefikVersion, gateWhoami, "nginx:alpine", testcontainers.ReaperDefaultImage} {
		if _, err := cli.ImageInspect(ctx, image); err != nil {
			t.Fatalf("cached fixture image %s: %v", image, err)
		}
	}
	info, err := cli.Info(ctx)
	if err != nil || !info.Swarm.ControlAvailable || info.Swarm.Nodes != 1 {
		t.Fatalf("need the local single-node Swarm manager: state=%s nodes=%d err=%v", info.Swarm.LocalNodeState, info.Swarm.Nodes, err)
	}
	overlay, err := cli.NetworkCreate(ctx, l.run+"-overlay", network.CreateOptions{
		Driver: "overlay", Attachable: true, Labels: l.labels(),
	})
	if err != nil {
		t.Fatal(err)
	}
	l.overlay, l.overlayName = overlay.ID, l.run+"-overlay"
	t.Cleanup(func() { l.removeNetwork(l.overlay) })
	l.bridge, err = tcnetwork.New(ctx, tcnetwork.WithLabels(l.labels()))
	if l.bridge != nil {
		t.Cleanup(func() { l.removeNetwork(l.bridge.ID) })
	}
	if err != nil {
		t.Fatal(err)
	}
	l.startObserver()
	return l
}

func (l *isolationLab) labels() map[string]string { return map[string]string{isolationLabel: l.run} }

func (l *isolationLab) checkCleanup() {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	f := filters.NewArgs(filters.Arg("label", isolationLabel+"="+l.run))
	for {
		services, se := l.docker.ServiceList(ctx, swarm.ServiceListOptions{Filters: f})
		containers, ce := l.docker.ContainerList(ctx, dockercontainer.ListOptions{All: true, Filters: f})
		networks, ne := l.docker.NetworkList(ctx, network.ListOptions{Filters: f})
		if err := errors.Join(se, ce, ne); err != nil {
			l.t.Errorf("inspect fixture cleanup: %v", err)
			return
		}
		if len(services)+len(containers)+len(networks) == 0 {
			l.t.Log("cleanup: zero fixture services, containers (including tasks), and networks by run label")
			return
		}
		select {
		case <-ctx.Done():
			l.t.Errorf("fixture cleanup left %d services, %d containers, %d networks", len(services), len(containers), len(networks))
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func (l *isolationLab) removeNetwork(id string) {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	for {
		err := l.docker.NetworkRemove(ctx, id)
		if err == nil || errdefs.IsNotFound(err) {
			return
		}
		select {
		case <-ctx.Done():
			l.t.Errorf("remove fixture network %s: %v", id, err)
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func (l *isolationLab) startObserver() {
	l.t.Helper()
	// A throwaway server certificate for the local observer only. It never
	// issues a certificate: HTTPS directory requests get 503 and are logged.
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		l.t.Fatal(err)
	}
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: isolationObserver}, DNSNames: []string{isolationObserver},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if err != nil {
		l.t.Fatal(err)
	}
	pk, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		l.t.Fatal(err)
	}
	l.ca = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk})
	const nginx = `events {} http {
	log_format acme 'acme $request_method $uri $status';
	server {
		listen 8080;
		access_log off;
		root /usr/share/nginx/html;
		location = /panel { return 200 "fixture-panel"; }
	}
	server {
		listen 8443 ssl;
		ssl_certificate /etc/nginx/observer.pem;
		ssl_certificate_key /etc/nginx/observer.key;
		access_log /dev/stdout acme;
		return 503;
	}
}`
	const relay = `{"tcp":{"routers":{"relay-hook":{"rule":"HostSNI(` + "`" + isolationHook + "`" + `)","entryPoints":["websecure"],"service":"client","tls":{"passthrough":true}}},"services":{"client":{"loadBalancer":{"servers":[{"address":"` + isolationClient + `:443"}]}}}}}`
	l.fixture, err = testcontainers.Run(l.ctx, "nginx:alpine",
		testcontainers.WithName(l.run+"-fixture"), tcnetwork.WithNetwork([]string{isolationObserver}, l.bridge),
		testcontainers.WithLabels(l.labels()), testcontainers.WithFiles(
			isolationFile("/etc/nginx/nginx.conf", []byte(nginx), 0644),
			isolationFile("/etc/nginx/observer.pem", l.ca, 0644),
			isolationFile("/etc/nginx/observer.key", keyPEM, 0600),
			isolationFile("/usr/share/nginx/html/relay.json", []byte(relay), 0644),
		), testcontainers.WithWaitStrategy(wait.ForLog("Configuration complete").WithStartupTimeout(15*time.Second)))
	l.cleanupContainer(l.fixture)
	if err != nil {
		l.t.Fatal(err)
	}
}

func isolationFile(path string, data []byte, mode int64) testcontainers.ContainerFile {
	return testcontainers.ContainerFile{Reader: bytes.NewReader(data), ContainerFilePath: path, FileMode: mode}
}

func (l *isolationLab) cleanupContainer(c testcontainers.Container) {
	if c == nil {
		return
	}
	l.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		if err := c.Terminate(ctx, testcontainers.StopTimeout(3*time.Second)); err != nil {
			l.t.Errorf("terminate fixture container: %v", err)
		}
	})
}

func (l *isolationLab) gateway(alias string, args []string, caName string, attachOverlay bool, ports ...string) testcontainers.Container {
	l.t.Helper()
	// The inventory API is mapped to loopback in this lab only.
	args = append(args, "--log.format=json", "--log.level=ERROR", "--api.insecure=true")
	opts := []testcontainers.ContainerCustomizer{
		testcontainers.WithName(l.run + "-" + alias), tcnetwork.WithNetwork([]string{alias}, l.bridge),
		testcontainers.WithLabels(l.labels()),
		testcontainers.WithExposedPorts(ports...),
		testcontainers.WithHostConfigModifier(func(hc *container.HostConfig) {
			hc.PortBindings = make(mobynetwork.PortMap, len(ports))
			for _, port := range ports {
				hc.PortBindings[mobynetwork.MustParsePort(port)] = []mobynetwork.PortBinding{{HostIP: netip.MustParseAddr("127.0.0.1")}}
			}
			if caName == "legacy" {
				hc.Binds = append(hc.Binds, isolationDocker+":"+isolationDocker+":ro")
			}
		}),
		testcontainers.WithWaitStrategy(wait.ForListeningPort("443/tcp").WithStartupTimeout(15 * time.Second)),
	}
	if caName != "" {
		opts = append(opts, testcontainers.WithFiles(isolationFile("/observer.pem", l.ca, 0644)))
		for _, resolver := range []string{"le", "le-alpn"} {
			p := "--certificatesresolvers." + resolver + ".acme."
			args = append(args, p+"email=observer@example.test", p+"storage=/"+resolver+".json",
				p+"caserver=https://"+isolationObserver+":8443/"+caName+"-"+resolver+"/directory",
				p+"cacertificates=/observer.pem")
			if resolver == "le" {
				args = append(args, p+"httpchallenge=true", p+"httpchallenge.entrypoint=web")
			} else {
				args = append(args, p+"tlschallenge=true")
			}
		}
	}
	c, err := testcontainers.Run(l.ctx, "traefik:"+TraefikVersion, append(opts, testcontainers.WithCmd(args...))...)
	l.cleanupContainer(c)
	if err != nil {
		l.t.Fatalf("start %s: %v", alias, err)
	}
	if attachOverlay {
		if err := l.docker.NetworkConnect(l.ctx, l.overlay, c.GetContainerID(), nil); err != nil {
			l.t.Fatalf("attach %s to fixture overlay: %v", alias, err)
		}
	}
	return c
}

func (l *isolationLab) containerSpec(body string, port int) *swarm.ContainerSpec {
	labels := l.labels()
	labels[isolationPortLabel] = strconv.Itoa(port)
	return &swarm.ContainerSpec{Image: gateWhoami, Labels: labels, Args: []string{"--name=" + body, "--port=" + strconv.Itoa(port)}}
}

func (l *isolationLab) createService(name, body string, port int, oldRoutes bool) string {
	l.t.Helper()
	labels, name := l.labels(), l.run+"-"+name
	if oldRoutes {
		labels[isolationLegacyLabel] = l.run
		l.legacyLabels(labels, name, port, "")
	}
	one := uint64(1)
	svc, err := l.docker.ServiceCreate(l.ctx, swarm.ServiceSpec{
		Annotations: swarm.Annotations{Name: name, Labels: labels},
		TaskTemplate: swarm.TaskSpec{ContainerSpec: l.containerSpec(body, port),
			Networks: []swarm.NetworkAttachmentConfig{{Target: l.overlay}}},
		Mode: swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &one}},
	}, types.ServiceCreateOptions{})
	if err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		if err := l.docker.ServiceRemove(ctx, svc.ID); err != nil && !errdefs.IsNotFound(err) {
			l.t.Errorf("remove fixture service %s: %v", name, err)
		}
	})
	return svc.ID
}

func (l *isolationLab) legacyLabels(labels map[string]string, service string, port int, suffix string) {
	// No traefik.enable label: the installed Krill gateway uses exposedByDefault=false.
	labels["traefik.docker.network"] = l.overlayName
	labels["traefik.http.services."+service+".loadbalancer.server.port"] = strconv.Itoa(port)
	for name, resolver := range map[string]string{"explicit": "le", "implicit": "le-alpn"} {
		p := "traefik.http.routers.old-" + name + suffix + "."
		labels[p+"rule"] = "Host(`" + name + suffix + ".legacy.example.test`)"
		labels[p+"service"] = service
		labels[p+"tls.certresolver"] = resolver
		if name == "explicit" {
			labels[p+"entrypoints"] = "websecure"
		}
	}
}

func (l *isolationLab) replaceApp(id string) {
	l.t.Helper()
	s, _, err := l.docker.ServiceInspectWithRaw(l.ctx, id, swarm.ServiceInspectOptions{})
	if err != nil {
		l.t.Fatal(err)
	}
	s.Spec.TaskTemplate.ContainerSpec = l.containerSpec("fixture-app-v2", 8193)
	l.legacyLabels(s.Spec.Labels, s.Spec.Name, 8193, "-next") // preserve both originals
	if _, err := l.docker.ServiceUpdate(l.ctx, s.ID, s.Version, s.Spec, swarm.ServiceUpdateOptions{}); err != nil {
		l.t.Fatal(err)
	}
}

type isolationBackend struct{ task, url string }

func (l *isolationLab) waitBackend(service, before string, wantPort int) isolationBackend {
	l.t.Helper()
	var found isolationBackend
	l.wait("Swarm task with the requested running port", func(ctx context.Context) error {
		tasks, err := l.docker.TaskList(ctx, swarm.TaskListOptions{Filters: filters.NewArgs(
			filters.Arg("service", service), filters.Arg("desired-state", "running"))})
		if err != nil {
			return err
		}
		if len(tasks) != 1 || tasks[0].Status.State != swarm.TaskStateRunning || tasks[0].ID == before {
			return fmt.Errorf("waiting for a single running task different from %q (task count %d)", before, len(tasks))
		}
		task := tasks[0]
		spec := task.Spec.ContainerSpec
		if spec == nil || spec.Labels[isolationLabel] != l.run {
			return errors.New("task is not owned by this fixture")
		}
		port, err := strconv.Atoi(spec.Labels[isolationPortLabel])
		if err != nil || port < 1 || port > 65535 || port != wantPort {
			return fmt.Errorf("unexpected task port metadata: %d", port)
		}
		for _, attachment := range task.NetworksAttachments {
			if attachment.Network.ID == l.overlay && len(attachment.Addresses) == 1 {
				prefix, err := netip.ParsePrefix(attachment.Addresses[0])
				if err != nil {
					return err
				}
				found = isolationBackend{task.ID, "http://" + net.JoinHostPort(prefix.Addr().String(), strconv.Itoa(port))}
				return nil
			}
		}
		return errors.New("no single task address on the fixture overlay")
	})
	l.t.Logf("Swarm task %s -> %s (task overlay address, task port metadata)", found.task, found.url)
	return found
}

func (l *isolationLab) publish(app, hook isolationBackend, next bool) {
	l.t.Helper()
	services := map[string]any{}
	for name, url := range map[string]string{"app": app.url, "hook": hook.url, "panel": "http://" + isolationObserver + ":8080"} {
		services[name] = map[string]any{"loadBalancer": map[string]any{"servers": []map[string]string{{"url": url}}}}
	}
	routers := map[string]any{}
	add := func(name, host, service, resolver string) {
		entry := "websecure"
		if resolver == "" || strings.HasSuffix(name, "-redirect") {
			entry = "web"
		}
		r := map[string]any{"rule": "Host(`" + host + "`)", "entryPoints": []string{entry}, "service": service}
		switch {
		case strings.HasSuffix(name, "-redirect"):
			r["middlewares"] = []string{"redirect-https"}
		case resolver != "":
			r["tls"] = map[string]string{"certResolver": resolver}
		}
		routers[name] = r
	}
	add("app", isolationApp, "app", "le")
	add("hook", isolationHook, "hook", "le-alpn")
	add("panel", isolationPanel, "panel", "le")
	add("plain", isolationPlain, "app", "")
	add("app-redirect", isolationApp, "app", "le")
	add("panel-redirect", isolationPanel, "panel", "le")
	if next {
		add("app-next", "next."+isolationApp, "app", "le")
		add("hook-next", "next."+isolationHook, "hook", "le-alpn")
	}
	b, err := json.Marshal(map[string]any{"http": map[string]any{
		"routers": routers, "services": services,
		"middlewares": map[string]any{"redirect-https": map[string]any{"redirectScheme": map[string]string{"scheme": "https"}}},
	}})
	if err != nil {
		l.t.Fatal(err)
	}
	const path = "/usr/share/nginx/html/candidate.json"
	if err := l.fixture.CopyToContainer(l.ctx, b, path+".next", 0644); err != nil {
		l.t.Fatal(err)
	}
	code, out, err := l.fixture.Exec(l.ctx, []string{"mv", path + ".next", path})
	if err != nil || code != 0 {
		l.t.Fatalf("publish provider snapshot: exit=%d err=%v", code, err)
	}
	if _, err := io.Copy(io.Discard, out); err != nil {
		l.t.Fatal(err)
	}
}

type isolationReply struct {
	status         int
	body, location string
	cert           []byte
}

func (l *isolationLab) request(ctx context.Context, gateway testcontainers.Container, port, scheme, host, path string) (isolationReply, error) {
	mapped, err := gateway.MappedPort(ctx, port+"/tcp")
	if err != nil {
		return isolationReply{}, err
	}
	addr := net.JoinHostPort("127.0.0.1", mapped.Port())
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}, //nolint:gosec // only loopback fixture ports; inspect the leaf, not public trust
	}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr, Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+host+path, nil)
	if err != nil {
		return isolationReply{}, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return isolationReply{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	reply := isolationReply{status: resp.StatusCode, body: string(b), location: resp.Header.Get("Location")}
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		reply.cert = resp.TLS.PeerCertificates[0].Raw
	}
	return reply, err
}

func (l *isolationLab) waitReply(gw testcontainers.Container, secure bool, host string, code int, body string) isolationReply {
	l.t.Helper()
	port, scheme, path := "80", "http", "/webhook"
	if secure {
		port, scheme = "443", "https"
	}
	if host == isolationPanel {
		path = "/panel"
	}
	var got isolationReply
	l.wait(scheme+"://"+host+path, func(ctx context.Context) error {
		var err error
		got, err = l.request(ctx, gw, port, scheme, host, path)
		if err != nil {
			return err
		}
		if got.status != code || !strings.Contains(got.body, body) {
			return fmt.Errorf("got HTTP %d %.200q, want %d containing %q", got.status, got.body, code, body)
		}
		return nil
	})
	return got
}

func (l *isolationLab) wait(label string, check func(context.Context) error) {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(l.ctx, 20*time.Second)
	defer cancel()
	for {
		err := check(ctx)
		if err == nil {
			return
		}
		select {
		case <-ctx.Done():
			l.t.Fatalf("%s: %v (deadline: %v)", label, err, ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (l *isolationLab) checkInventory(gw testcontainers.Container, path string, want map[string]string) {
	l.t.Helper()
	l.wait("router inventory "+path, func(ctx context.Context) error {
		r, err := l.request(ctx, gw, "8080", "http", "localhost", path)
		if err != nil {
			return err
		}
		if r.status != 200 {
			return fmt.Errorf("inventory returned %d: %.200q", r.status, r.body)
		}
		var routers []struct{ Name, Rule, Status string }
		if err := json.Unmarshal([]byte(r.body), &routers); err != nil {
			return err
		}
		seen := 0
		for _, r := range routers {
			if strings.HasSuffix(r.Name, "@internal") {
				continue
			}
			host, ok := want[r.Name]
			if !ok || !strings.Contains(r.Rule, "`"+host+"`") || r.Status != "enabled" {
				return fmt.Errorf("unexpected router %s: %s (%s)", r.Name, r.Rule, r.Status)
			}
			seen++
		}
		if seen != len(want) {
			return fmt.Errorf("have %d non-internal routes, want %d", seen, len(want))
		}
		return nil
	})
}

type isolationAttempt struct {
	router, resolver, host string
}

func (l *isolationLab) checkStage(candidate, legacy testcontainers.Container, next bool) {
	l.t.Helper()
	stage, body := "startup", "Name: fixture-app-v1\n"
	if next {
		stage, body = "updated", "Name: fixture-app-v2\n"
	}
	l.waitReply(candidate, true, isolationApp, 200, body)
	l.waitReply(candidate, true, isolationPanel, 200, "fixture-panel")
	l.waitReply(candidate, false, isolationPlain, 200, body)
	for host, path := range map[string]string{isolationApp: "/webhook", isolationPanel: "/panel"} {
		r := l.waitReply(candidate, false, host, 302, "")
		if r.location != "https://"+host+path {
			l.t.Fatalf("redirect %s: %q", host, r.location)
		}
	}
	l.t.Logf("%s PASS: ordinary app HTTPS, separate panel HTTPS, plain HTTP and HTTPS redirects", stage)

	appRouters := map[string]string{
		"app@http": isolationApp, "hook@http": isolationHook, "panel@http": isolationPanel, "plain@http": isolationPlain,
		"app-redirect@http": isolationApp, "panel-redirect@http": isolationPanel,
	}
	candidateExpected := []isolationAttempt{
		{"app@http", "le", isolationApp}, {"hook@http", "le-alpn", isolationHook}, {"panel@http", "le", isolationPanel},
	}
	legacyRouters := map[string]string{}
	var legacyExpected []isolationAttempt
	suffixes := []string{""}
	if next {
		suffixes = append(suffixes, "-next")
		appRouters["app-next@http"], appRouters["hook-next@http"] = "next."+isolationApp, "next."+isolationHook
		candidateExpected = append(candidateExpected,
			isolationAttempt{"app-next@http", "le", "next." + isolationApp}, isolationAttempt{"hook-next@http", "le-alpn", "next." + isolationHook})
	}
	for _, suffix := range suffixes {
		for name, resolver := range map[string]string{"explicit": "le", "implicit": "le-alpn"} {
			host := name + suffix + ".legacy.example.test"
			router := "old-" + name + suffix + "@swarm"
			legacyRouters[router] = host
			legacyExpected = append(legacyExpected, isolationAttempt{router, resolver, host})
			l.waitReply(legacy, true, host, 200, body)
			l.waitReply(candidate, true, host, 404, "404 page not found")
		}
	}
	l.checkInventory(candidate, "/api/http/routers", appRouters)
	l.checkInventory(candidate, "/api/tcp/routers", nil)
	l.checkInventory(legacy, "/api/http/routers", legacyRouters)
	l.t.Logf("%s PASS: both old label styles are live on legacy, absent from candidate inventory and return 404 on candidate", stage)

	l.checkAttempts(candidate, candidateExpected)
	l.checkAttempts(legacy, legacyExpected)
	l.wait("local ACME directory observations", func(ctx context.Context) error {
		log, err := isolationLogs(ctx, l.fixture)
		if err != nil {
			return err
		}
		for _, path := range []string{"candidate-le", "candidate-le-alpn", "legacy-le", "legacy-le-alpn"} {
			if !strings.Contains(log, "acme GET /"+path+"/directory 503") {
				return fmt.Errorf("observer has no HTTPS directory GET for %s", path)
			}
		}
		return nil
	})
	l.t.Logf("%s PASS: local ACME attempts only from the expected HTTP-provider routers on candidate; old Swarm routers attempted both resolvers on legacy", stage)
}

func (l *isolationLab) checkAttempts(gw testcontainers.Container, expected []isolationAttempt) {
	l.t.Helper()
	l.wait("ACME attribution", func(ctx context.Context) error {
		log, err := isolationLogs(ctx, gw)
		if err != nil {
			return err
		}
		s := bufio.NewScanner(strings.NewReader(log))
		seen := make(map[isolationAttempt]bool)
		for s.Scan() {
			var e struct {
				RouterName, ProviderName, Message, Error string
				Domains                                  []string
			}
			if err := json.Unmarshal(s.Bytes(), &e); err != nil {
				return fmt.Errorf("decode Traefik log: %w", err)
			}
			if !strings.HasSuffix(e.ProviderName, ".acme") || len(e.Domains) == 0 {
				continue
			}
			for _, host := range e.Domains {
				a := isolationAttempt{e.RouterName, strings.TrimSuffix(e.ProviderName, ".acme"), host}
				if !strings.Contains(e.Error, "503") {
					return fmt.Errorf("ACME did not reach the observer: %+v: %s", a, e.Error)
				}
				seen[a] = true
			}
		}
		if err := s.Err(); err != nil {
			return err
		}
		if len(seen) != len(expected) {
			return fmt.Errorf("got ACME attempts %v, want %v", seen, expected)
		}
		for _, a := range expected {
			if !seen[a] {
				return fmt.Errorf("missing %+v; got %v", a, seen)
			}
		}
		return nil
	})
	l.t.Logf("ACME attempts (router, resolver, host): %v", expected)
}

func isolationLogs(ctx context.Context, c testcontainers.Container) (string, error) {
	r, err := c.Logs(ctx)
	if err != nil {
		return "", err
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	return string(b), err
}
