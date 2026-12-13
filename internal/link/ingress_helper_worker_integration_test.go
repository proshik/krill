//go:build integration

package link

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/client"

	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/traefik"
)

const productWorkerOrg, productWorkerApp = 73, 509
const productWorkerAppliedPort = 8191

func (l workerTLSLab) productHelperGate() {
	t := l.t
	secret.Init("disposable worker issuer key")
	t.Cleanup(func() { secret.Init("") })
	gatewayClient, _ := helperTestGateway(t)
	authority, err := NewIngressHelperAuthority(gatewayClient.CertPEM)
	pathMust(t, err)
	l.file(l.manager, "/lab/gate/helper-ca.pem", authority.RootCA())
	l.file(l.manager, "/lab/gate/helper-gateway.pem", gatewayClient.CertPEM)
	l.file(l.manager, "/lab/gate/helper-gateway.key", gatewayClient.KeyPEM)
	applied := strconv.Itoa(productWorkerAppliedPort)
	name := docker.ServiceName(productWorkerApp)
	args := []string{"service", "create", "--quiet", "--detach=true", "--no-resolve-image", "--name", name,
		"--constraint", "node.id==" + l.node, "--network", l.network, "--replicas", "2", "--hostname", "{{.Task.ID}}",
		"--mount", "type=bind,src=/lab/app.test,dst=" + workerFixtureBinary + ",readonly", "--entrypoint", workerFixtureBinary,
		"--env", "KRILL_WORKER_LAB_ROLE=app", "--env", "KRILL_WORKER_LAB_PORT=" + applied,
		"--label", "traefik.http.services." + name + ".loadbalancer.server.port=8192"}
	for k, v := range docker.IngressTaskLabels(productWorkerOrg, productWorkerApp, productWorkerAppliedPort, "fixture-applied-1") {
		args = append(args, "--container-label", k+"="+v)
	}
	service := l.docker(l.manager, append(args, "traefik:"+traefik.TraefikVersion, "-test.v", workerFixtureTest)...)
	tasks := l.tasks(service, applied, 2)
	t.Cleanup(func() {
		t.Logf("app peer log:\n%s", l.cleanupDockerLogs(l.worker, tasks[0].Status.ContainerStatus.ContainerID))
	})
	independent := l.bindOne(tasks[1], applied, "")
	image := l.docker(l.worker, "image", "inspect", "--format", "{{.ID}}", "fixture-krill:local")
	manager := l.fixtureSDK(l.manager)
	t.Cleanup(func() { _ = manager.Close() })
	if _, err := docker.NewIngressWorker(manager, nil).InspectTask(l.ctx, productWorkerOrg, productWorkerApp, "krill-org-73", tasks[0].ID); err == nil {
		t.Fatal("missing worker mapping accepted the manager as the worker")
	}
	worker := docker.NewIngressWorker(manager, func(_ context.Context, id string) (*client.Client, func() error, error) {
		if id != l.node {
			return nil, nil, errors.New("unknown fixture worker")
		}
		cli := l.fixtureSDK(l.worker)
		return cli, cli.Close, nil
	})
	if _, err := worker.InspectTask(l.ctx, productWorkerOrg, productWorkerApp+1, "krill-org-73", tasks[0].ID); err == nil {
		t.Fatal("task from another app was accepted")
	}
	if _, err := worker.InspectTask(l.ctx, productWorkerOrg+1, productWorkerApp, "krill-org-73", tasks[0].ID); err == nil {
		t.Fatal("task from another org was accepted")
	}
	start := func(mark string) (*IngressHelper, IngressHelperEndpoint, workerTLSBinding) {
		t.Helper()
		var authorized bool
		h, err := StartIngressHelper(l.ctx, worker, authority, IngressHelperStart{
			OrgID: productWorkerOrg, AppID: productWorkerApp, TaskID: tasks[0].ID, ImageID: image,
			Authorize: func(_ context.Context, b docker.IngressTask) error {
				if b.ServiceID != service || b.NodeID != l.node || b.TaskID != tasks[0].ID || b.NetworkID != l.network ||
					b.ContainerID != tasks[0].Status.ContainerStatus.ContainerID || b.Port != productWorkerAppliedPort || b.Revision != "fixture-applied-1" {
					return errors.New("unexpected runtime binding")
				}
				authorized = true
				return nil
			},
		})
		pathMust(t, err)
		t.Cleanup(func() { _ = h.Close() })
		ep, err := h.Endpoint(l.ctx, productWorkerOrg, productWorkerApp)
		pathMust(t, err)
		if !authorized || ep.Binding.Port == 8192 || ep.ServerName == "" {
			t.Fatal("helper endpoint did not use attested applied port and TLS identity")
		}
		if _, err := h.Endpoint(l.ctx, productWorkerOrg, productWorkerApp+1); err == nil {
			t.Fatal("helper publication crossed the app binding")
		}
		b := workerTLSBinding{task: tasks[0], container: ep.Binding.ContainerID, helper: h.ContainerID(), ip: ep.Addr.Addr().String(),
			port: applied, name: ep.ServerName, incarnation: ep.Binding.StartedAt, epoch: mark}
		l.checkNamespaces(b, "")
		return h, ep, b
	}
	old, endpoint, oldBinding := start("product-revoke")
	graph := l.productWorkerGraph(endpoint, independent)
	l.publish(graph)
	l.gateway = l.docker(l.manager, "run", "-d", "--pull=never", "--name", "fixture-worker-traefik", "--network", l.network,
		"--mount", "type=bind,src=/lab/gate,dst=/gate,readonly", "--mount", "type=bind,src=/lab/link-path.test,dst="+workerFixtureBinary+",readonly",
		"traefik:"+traefik.TraefikVersion, "--entrypoints.websecure.address=:443", "--providers.file.directory=/gate",
		"--providers.providersThrottleDuration=0s", "--global.checknewversion=false", "--log.level=DEBUG", "--accesslog=true")
	t.Cleanup(func() { t.Logf("Traefik fixture log:\n%s", l.cleanupDockerLogs(l.manager, l.gateway)) })
	if l.docker(l.manager, "port", l.gateway) != "" {
		t.Fatal("fixture gateway published ports")
	}
	l.awaitMarker("/r0", oldBinding)
	l.awaitMarker("/r1", independent)
	countHits := func() int { return strings.Count(l.docker(l.worker, "logs", oldBinding.container), "APP HIT ") }
	before := countHits()
	denied := l.docker(l.manager, "exec", "-e", "KRILL_WORKER_LAB_ROLE=product-overlay-probe", "-e", "KRILL_WORKER_LAB_OVERLAY_IP="+oldBinding.ip,
		"-e", "KRILL_WORKER_LAB_IDENTITY="+oldBinding.name, l.gateway, workerFixtureBinary, "-test.v", workerFixtureTest)
	if !strings.Contains(denied, "LAB OVERLAY DENIED") || countHits() != before {
		t.Fatalf("untrusted overlay client reached HTTP: %s", denied)
	}
	t.Log("PASS exact worker binding: applied 8191 over editable 8192; unsigned overlay client refused before HTTP")
	pathMust(t, old.Renew(l.ctx))
	probe, idle := l.openRetirementFlows(oldBinding, true)
	pathMust(t, old.Revoke(l.ctx))
	if _, err := old.Endpoint(l.ctx, productWorkerOrg, productWorkerApp); err == nil {
		t.Fatal("revoked endpoint still eligible for publication")
	}
	l.checkProductRetirement(probe, idle, oldBinding, independent, graph)
	t.Log("PASS exact runtime ACK: both legs closed; independent route remained on the same HTTP/2 connection")

	next, newEndpoint, newBinding := start("product-expiry")
	if oldBinding.helper == newBinding.helper || oldBinding.ip != newBinding.ip || oldBinding.name == newBinding.name || oldBinding.incarnation != newBinding.incarnation {
		t.Fatal("replacement did not keep the app binding and change helper identity")
	}
	l.assertGraph(graph)
	l.refuse("/r0")
	eventually(t, "old Traefik transport rejected new SAN on the same address", 3*time.Second, func() bool {
		return strings.Contains(l.docker(l.manager, "logs", l.gateway), "x509: certificate is valid for "+newBinding.name+", not "+oldBinding.name)
	})
	graph = l.productWorkerGraph(newEndpoint, independent)
	l.publish(graph)
	l.awaitMarker("/r0", newBinding)
	pathMust(t, old.Cleanup(l.ctx))
	if out, err := l.output(l.worker, "docker", "inspect", oldBinding.helper); err == nil || !strings.Contains(out, "No such") {
		t.Fatalf("exact-ID cleanup did not remove the retired helper: %s (%v)", out, err)
	}
	l.awaitMarker("/r0", newBinding)
	t.Log("PASS stale graph TLS verification and exact old container cleanup; replacement and app still serving")

	begin := time.Now()
	pathMust(t, next.Renew(l.ctx))
	var late helperMessage
	pathMust(t, next.withControl(l.ctx, func() error {
		var err error
		late, err = next.exchange(helperMessage{Type: "challenge"}, "challenge")
		return err
	}))
	probe, idle = l.openRetirementFlows(newBinding, true)
	t.Log("withholding grants with active and idle connections still open")
	t.Log(probe.line(t, "LAB STREAM END "), idle.line(t, "LAB IDLE CLOSED "))
	timeToClose := time.Since(begin)
	if timeToClose < ingressHelperLease-time.Second || timeToClose > ingressHelperLease+2*time.Second {
		t.Fatalf("did not observe both closures within the fixture deadline window: %v", timeToClose)
	}
	l.checkProductRetirementPeers(probe, newBinding, independent, graph)
	pathMust(t, next.withControl(l.ctx, func() error {
		_, err := next.exchange(helperMessage{Type: "grant", Ticket: late.Ticket}, "denied")
		return err
	}))
	if _, err := next.Endpoint(l.ctx, productWorkerOrg, productWorkerApp); err == nil {
		t.Fatal("expired helper publication reopened on a late grant")
	}
	l.assertNoRetirementListener(newBinding)
	pathMust(t, next.Revoke(l.ctx))
	pathMust(t, next.Cleanup(l.ctx))
	t.Logf("PASS product local expiry after %s observed at both frontend peers; late grant denied before any fixture teardown", timeToClose)
}

func (l workerTLSLab) checkProductRetirement(probe, idle *workerLabStream, b, independent workerTLSBinding, graph []byte) {
	l.t.Log(probe.line(l.t, "LAB STREAM END "), idle.line(l.t, "LAB IDLE CLOSED "))
	l.checkProductRetirementPeers(probe, b, independent, graph)
}

func (l workerTLSLab) checkProductRetirementPeers(probe *workerLabStream, b, independent workerTLSBinding, graph []byte) {
	t := l.t
	probe.send(t, "/r1")
	if got := probe.line(t, "LAB HTTP "); got != independent.response() {
		t.Fatalf("independent route on the same HTTP/2 connection failed: %s", got)
	}
	l.assertRetirementAppPeersClosed(b)
	l.assertNoRetirementListener(b)
	l.assertGraph(graph)
	l.refuse("/r0")
	l.assertSameApp(b)
}

func (l workerTLSLab) productWorkerGraph(e IngressHelperEndpoint, independent workerTLSBinding) []byte {
	l.t.Helper()
	backend := e.HTTPBackend("/gate/helper-gateway.pem", "/gate/helper-gateway.key")
	app := traefik.HTTPApp{Name: docker.ServiceName(e.Binding.AppID), ServiceID: e.Binding.ServiceID, NetworkID: e.Binding.NetworkID, Port: 8192,
		Domains: []traefik.Domain{{Host: workerFrontHost, TLS: true, Exposed: true, Paths: []string{"/r0"}}}, Backends: []traefik.HTTPBackend{backend}}
	g, err := traefik.ClientHTTPGraph([]traefik.HTTPApp{app}, nil)
	pathMust(l.t, err)
	var fixture pathConfig
	pathMust(l.t, json.Unmarshal(l.graph([]workerTLSBinding{{}, independent}), &fixture))
	http := g["http"].(map[string]any)
	fixtureHTTP := fixture["http"].(map[string]any)
	for _, section := range []string{"routers", "services", "serversTransports"} {
		http[section].(map[string]any)["r1"] = fixtureHTTP[section].(map[string]any)["r1"]
	}
	http["routers"].(map[string]any)[app.Name+"-d0s"].(map[string]any)["tls"] = map[string]any{}
	g["tls"] = fixture["tls"]
	body, err := json.Marshal(g)
	pathMust(l.t, err)
	return body
}

type fixtureDockerConn struct {
	net.Conn
	proc *os.Process
}

func (c fixtureDockerConn) Close() error {
	_ = c.proc.Kill()
	return c.Conn.Close()
}

func (l workerTLSLab) fixtureSDK(box string) *client.Client {
	l.t.Helper()
	cli, err := docker.NewRemoteClient(func(ctx context.Context, _, _ string) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		conn, peer := net.Pipe()
		cmd := exec.Command("docker", "--host", l.socket, "exec", "-i", box, "docker", "--host", "unix:///var/run/docker.sock", "system", "dial-stdio")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = peer, peer, os.Stderr
		if err := cmd.Start(); err != nil {
			_ = conn.Close()
			_ = peer.Close()
			return nil, fmt.Errorf("start inner daemon stream: %w", err)
		}
		go func() { _ = cmd.Wait(); _ = peer.Close() }()
		return fixtureDockerConn{Conn: conn, proc: cmd.Process}, nil
	})
	pathMust(l.t, err)
	return cli
}
