//go:build integration

package link

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/swarm"

	"github.com/proshik/krill/internal/traefik"
)

const workerFixtureBinary = "/fixture/lab.test"
const workerFixtureTest = "-test.run=^TestIngressWorkerTLSFixtureProcess$"

func TestIngressWorkerTLSHelper(t *testing.T) {
	runWorkerTLSLab(t, false, false)
}

func TestIngressWorkerTLSRetirement(t *testing.T) {
	runWorkerTLSLab(t, true, false)
}

func TestProductIngressWorkerHelper(t *testing.T) {
	runWorkerTLSLab(t, false, true)
}

func runWorkerTLSLab(t *testing.T, retirement, product bool) {
	label := os.Getenv("KRILL_WORKER_LAB_LABEL")
	if label == "" {
		t.Skip("run with internal/traefik/testdata/ingressgate/run-link-path.sh")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 140*time.Second)
	defer cancel()
	lab := workerTLSLab{
		t: t, ctx: ctx, socket: os.Getenv("KRILL_WORKER_LAB_SOCKET"),
		manager: os.Getenv("KRILL_WORKER_LAB_MANAGER"), worker: os.Getenv("KRILL_WORKER_LAB_WORKER"),
	}
	if !strings.HasPrefix(label, "krill.fixture.link-path=fixture-link-path-") || !strings.HasPrefix(lab.socket, "unix://") ||
		len(lab.manager) != 64 || len(lab.worker) != 64 || lab.manager == lab.worker {
		t.Fatal("missing uniquely identified DinD pair")
	}
	for _, box := range []string{lab.manager, lab.worker} {
		got, err := exec.CommandContext(ctx, "docker", "--host", lab.socket, "inspect", "--format", `{{index .Config.Labels "krill.fixture.link-path"}}`, box).Output()
		pathMust(t, err)
		if strings.TrimSpace(string(got)) != strings.TrimPrefix(label, "krill.fixture.link-path=") {
			t.Fatal("refusing a daemon outside the fixture pair")
		}
	}
	lab.node = lab.docker(lab.worker, "info", "--format", "{{.Swarm.NodeID}} {{.Swarm.ControlAvailable}}")
	nodeID, managerControl, _ := strings.Cut(lab.node, " ")
	if nodeID == "" || managerControl != "false" {
		t.Fatal("selected daemon is not a worker")
	}
	lab.node = nodeID
	t.Log(lab.docker(lab.manager, "node", "ls"))
	membership := lab.docker(lab.manager, "node", "inspect", "--format", "{{.ID}} {{.Spec.Role}} {{.Status.State}}", lab.node)
	if membership != lab.node+" worker ready" {
		t.Fatalf("unexpected worker membership: %s", membership)
	}

	args := []string{"env", "KRILL_WORKER_LAB_ROLE=network", "DOCKER_HOST=unix:///var/run/docker.sock",
		"TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=/var/run/docker.sock", "TESTCONTAINERS_HOST_OVERRIDE=127.0.0.1"}
	if product {
		args = append(args, "KRILL_WORKER_LAB_NETWORK=krill-org-73")
	}
	networkProc := lab.start(lab.manager, append(args, "/lab/link-path.test", "-test.v", workerFixtureTest)...)
	networkInfo := strings.Fields(networkProc.line(t, "LAB NETWORK "))
	if len(networkInfo) != 4 {
		t.Fatal("missing testcontainers overlay identity")
	}
	lab.network = networkInfo[2]
	t.Logf("Ryuk-managed overlay %s %s", lab.network, networkInfo[3])
	lab.must(lab.worker, "cp", "/lab/link-path.test", "/lab/app.test")
	lab.must(lab.worker, "cp", "/lab/link-path.test", "/lab/helper.test")
	lab.must(lab.worker, "chmod", "0555", "/lab/app.test", "/lab/helper.test")
	lab.must(lab.manager, "mkdir", "/lab/gate")
	ca, err := NewCA(time.Now())
	pathMust(t, err)
	lab.ca = ca
	front, err := IssueServer(ca, workerFrontHost, time.Now())
	pathMust(t, err)
	lab.file(lab.manager, "/lab/gate/ca.pem", ca.CertPEM)
	lab.file(lab.manager, "/lab/gate/front.pem", front.CertPEM)
	lab.file(lab.manager, "/lab/gate/front.key", front.KeyPEM)
	if product {
		lab.productHelperGate()
		return
	}

	const oldPort, newPort = "8191", "8192"
	service := lab.docker(lab.manager, "service", "create", "--detach=true", "--quiet", "--no-resolve-image",
		"--name", "fixture-worker-app", "--network", lab.network, "--constraint", "node.id=="+lab.node,
		"--replicas", "2", "--hostname", "{{.Task.ID}}", "--update-order", "stop-first", "--update-parallelism", "2",
		"--mount", "type=bind,src=/lab/app.test,dst="+workerFixtureBinary+",readonly", "--entrypoint", workerFixtureBinary,
		"--env", "KRILL_WORKER_LAB_ROLE=app", "--env", "KRILL_WORKER_LAB_PORT="+oldPort, "traefik:"+traefik.TraefikVersion, "-test.v", workerFixtureTest)
	old := lab.tasks(service, oldPort, 2)
	var original []workerTLSBinding
	var control *workerLabStream
	if retirement {
		original = []workerTLSBinding{lab.bindOne(old[0], oldPort, "explicit"), lab.bindOne(old[1], oldPort, "")}
		t.Cleanup(func() { t.Logf("app peer log:\n%s", lab.cleanupDockerLogs(lab.worker, original[0].container)) })
		control = lab.attach(original[0])
	} else {
		original = lab.bind(old, oldPort)
	}
	oldGraph := lab.graph(original)
	lab.publish(oldGraph)
	lab.gateway = lab.docker(lab.manager, "run", "-d", "--pull=never", "--name", "fixture-worker-traefik", "--network", lab.network,
		"--mount", "type=bind,src=/lab/gate,dst=/gate,readonly", "--mount", "type=bind,src=/lab/link-path.test,dst="+workerFixtureBinary+",readonly",
		"traefik:"+traefik.TraefikVersion, "--entrypoints.websecure.address=:443", "--providers.file.directory=/gate",
		"--providers.providersThrottleDuration=0s", "--global.checknewversion=false", "--log.level=DEBUG", "--accesslog=true")
	t.Cleanup(func() { t.Logf("Traefik fixture log:\n%s", lab.cleanupDockerLogs(lab.manager, lab.gateway)) })
	if ports := lab.docker(lab.manager, "port", lab.gateway); ports != "" {
		t.Fatalf("fixture Traefik published ports: %s", ports)
	}
	if retirement {
		lab.awaitMarker("/r1", original[1])
		lab.grant(control, original[0].epoch)
		lab.retirement(original, oldGraph, control)
		return
	}
	lab.awaitMarker("/r0", original[0])
	lab.awaitMarker("/r1", original[1])
	for _, b := range original {
		lab.assertAppHit(b)
	}
	t.Log("A PASS: two separately authenticated worker namespaces served their own task markers through Traefik :443")

	oldHold := lab.hold("/r0", original[0])
	lab.docker(lab.manager, "service", "update", "--detach=true", "--env-add", "KRILL_WORKER_LAB_PORT="+newPort, service)
	updated := lab.tasks(service, newPort, 2)
	for _, previous := range original {
		if slices.ContainsFunc(updated, func(now swarm.Task) bool { return now.ID == previous.task.ID }) {
			t.Fatal("port update did not replace the old task")
		}
		lab.awaitStopped(previous)
	}
	fresh := lab.bind(updated, newPort)
	lab.assertGraph(oldGraph)
	for i, previous := range original {
		lab.refuse("/r" + strconv.Itoa(i))
		lab.observeRetired(previous)
	}
	for _, b := range fresh {
		if strings.Contains(lab.docker(lab.worker, "logs", b.helper), "HELPER HTTP") ||
			strings.Contains(lab.docker(lab.worker, "logs", b.container), "APP HIT") {
			t.Fatal("stale graph made an HTTP request to a new helper or app")
		}
	}
	oldHold.send(t, "state")
	t.Logf("B old frontend, no request since the update: %s", oldHold.line(t, "LAB STATE "))
	lab.recordReuse(original, fresh)
	newGraph := lab.graph(fresh)
	lab.publish(newGraph)
	lab.awaitMarker("/r0", fresh[0])
	lab.awaitMarker("/r1", fresh[1])
	for _, b := range fresh {
		lab.assertAppHit(b)
	}
	t.Log("B PASS: real port update replaced both worker tasks; new port/identity served only after explicit graph publication")

	held := []*workerLabStream{lab.hold("/r0", fresh[0]), lab.hold("/r1", fresh[1])}
	lab.docker(lab.manager, "service", "scale", "--detach=true", service+"=1")
	remaining := lab.tasks(service, newPort, 1)[0]
	survivor := slices.IndexFunc(fresh, func(b workerTLSBinding) bool { return b.task.ID == remaining.ID })
	if survivor < 0 {
		t.Fatal("scale-down replaced the expected surviving task")
	}
	retired := 1 - survivor
	lab.awaitStopped(fresh[retired])
	lab.assertGraph(newGraph)
	held[retired].send(t, "state")
	t.Logf("C removed replica's frontend, before another request: %s", held[retired].line(t, "LAB STATE "))
	lab.refuse("/r" + strconv.Itoa(retired))
	lab.awaitMarker("/r"+strconv.Itoa(survivor), fresh[survivor])
	lab.observeRetired(fresh[retired])
	t.Log("C PASS: unchanged graph refused new requests to the removed replica while the surviving route still worked; no autonomous revoke asserted")
}

type workerTLSLab struct {
	t                                               *testing.T
	ctx                                             context.Context
	socket, manager, worker, node, network, gateway string
	ca                                              KeyPair
}

type workerTLSBinding struct {
	task                                         swarm.Task
	container, helper, ip, name, port, namespace string
	epoch, incarnation                           string
}

func (l workerTLSLab) attach(b workerTLSBinding) *workerLabStream {
	p := l.start(l.worker, "docker", "attach", "--sig-proxy=false", b.helper)
	p.send(l.t, "status")
	if got := p.line(l.t, "FIXTURE STATUS "); got != "FIXTURE STATUS "+b.epoch+" denied" {
		l.t.Fatalf("new helper did not start denied: %s", got)
	}
	l.t.Logf("new helper %s started denied", b.epoch)
	return p
}

func (l workerTLSLab) challenge(p *workerLabStream) string {
	p.send(l.t, "challenge")
	return strings.TrimPrefix(p.line(l.t, "FIXTURE CHALLENGE "), "FIXTURE CHALLENGE ")
}

func (l workerTLSLab) grant(p *workerLabStream, epoch string) {
	p.send(l.t, "grant "+epoch+" "+l.challenge(p))
	l.t.Log(p.line(l.t, "FIXTURE GRANTED "))
}

func (l workerTLSLab) retirement(original []workerTLSBinding, graph []byte, control *workerLabStream) {
	t := l.t
	old, independent := original[0], original[1]
	l.assertGraph(graph)
	probe, idle := l.openRetirementFlows(old, false)
	control.send(t, "revoke "+old.epoch)
	l.observeRetirement(control, probe, idle, old, independent, "revoke", graph)
	t.Log("A PASS: explicit revoke closed both legs and the listener with the app still live, before any fixture stop")

	next := l.bindOne(old.task, old.port, "expiry")
	if old.helper == next.helper || old.name == next.name || old.incarnation != next.incarnation || old.ip != next.ip {
		t.Fatal("expected a new helper identity on the same still-running app incarnation and address")
	}
	nextControl := l.attach(next)
	l.assertNoRetirementListener(next)
	ticket := l.challenge(nextControl)
	nextControl.send(t, "grant "+old.epoch+" "+ticket)
	t.Log(nextControl.line(t, "FIXTURE REJECT wrong-epoch"))
	nextControl.send(t, "grant "+next.epoch+" "+ticket)
	t.Log(nextControl.line(t, "FIXTURE GRANTED "))
	l.refuse("/r0")
	l.assertGraph(graph)
	eventually(t, "old graph rejected the replacement TLS identity", 3*time.Second, func() bool {
		return strings.Contains(l.docker(l.manager, "logs", l.gateway), "x509: certificate is valid for "+next.name+", not "+old.name)
	})
	nextGraph := l.graph([]workerTLSBinding{next, independent})
	l.publish(nextGraph)
	l.awaitMarker("/r0", next)
	nextControl.send(t, "revoke "+old.epoch)
	t.Log(nextControl.line(t, "FIXTURE REJECT wrong-epoch"))
	l.removeRetiredHelper(old)
	l.awaitMarker("/r0", next)
	l.assertSameApp(next)

	l.grant(nextControl, next.epoch)
	probe, idle = l.openRetirementFlows(next, false)
	late := l.challenge(nextControl)
	t.Log("withholding all further control grants; app, overlay and existing data connections left running")
	l.observeRetirement(nextControl, probe, idle, next, independent, "expiry", nextGraph)
	t.Log("B PASS: helper-local deadline closed both live legs without another client request or control grant")
	nextControl.send(t, "grant "+next.epoch+" "+late)
	t.Log(nextControl.line(t, "FIXTURE REJECT terminal"))
	l.assertNoRetirementListener(next)
	l.refuse("/r0")
	t.Log("C PASS: late and wrong-epoch grants did not open a listener; exact old revoke/cleanup left a fresh helper serving")
}

func (l workerTLSLab) openRetirementFlows(b workerTLSBinding, product bool) (*workerLabStream, *workerLabStream) {
	t := l.t
	probe := l.start(l.manager, l.probeArgs()...)
	probe.line(t, "LAB PROBE READY")
	probe.send(t, "stream /r0?retire=stream&epoch="+b.epoch)
	started := probe.line(t, "LAB STREAM START ")
	if started != "LAB STREAM START task="+b.task.ID+" port="+b.port {
		t.Fatalf("wrong running HTTP/2 stream: %s", started)
	}
	workerTLSLabRetireArgs := []string{"docker", "exec", "-i", "-e", "KRILL_WORKER_LAB_ROLE=retirement-idle",
		"-e", "KRILL_WORKER_LAB_OVERLAY_IP=" + b.ip, "-e", "KRILL_WORKER_LAB_IDENTITY=" + b.name, "-e", "KRILL_WORKER_LAB_EPOCH=" + b.epoch}
	if product {
		workerTLSLabRetireArgs = append(workerTLSLabRetireArgs, "-e", "KRILL_WORKER_LAB_CLIENT_CERT=1")
	}
	idle := l.start(l.manager, append(workerTLSLabRetireArgs, l.gateway, workerFixtureBinary, "-test.v", workerFixtureTest)...)
	if got := idle.line(t, "LAB IDLE LIVE "); got != "LAB IDLE LIVE task="+b.task.ID+" port="+b.port {
		t.Fatalf("wrong TLS keep-alive peer: %s", got)
	}
	t.Logf("%s; idle TLS/loopback keep-alive opened for %s", started, b.epoch)
	return probe, idle
}

func (l workerTLSLab) observeRetirement(control, probe, idle *workerLabStream, b, independent workerTLSBinding, reason string, graph []byte) {
	t := l.t
	ack := control.line(t, "FIXTURE ACK ")
	t.Log(ack)
	var epoch, why string
	var trigger, deadline, forwarded, frontClosed, loopbackClosed int64
	var front, loopback int
	n, err := fmt.Sscanf(ack, "FIXTURE ACK epoch=%s reason=%s trigger_us=%d deadline_us=%d forwarded_us=%d front_us=%d loopback_us=%d front=%d loopback=%d",
		&epoch, &why, &trigger, &deadline, &forwarded, &frontClosed, &loopbackClosed, &front, &loopback)
	if err != nil || n != 9 || epoch != b.epoch || reason != why || (reason == "revoke" && trigger >= deadline) ||
		(reason == "expiry" && trigger < deadline) || forwarded <= 0 || forwarded > frontClosed || trigger-forwarded > time.Second.Microseconds() ||
		front < 2 || loopback < 2 || frontClosed < trigger || loopbackClosed < trigger ||
		max(frontClosed, loopbackClosed)-min(trigger, deadline) > time.Second.Microseconds() {
		t.Fatalf("missing or unbounded same-clock retirement evidence: %s (%v)", ack, err)
	}
	t.Log(probe.line(t, "LAB STREAM END "))
	t.Log(idle.line(t, "LAB IDLE CLOSED "))
	probe.send(t, "/r1")
	if got := probe.line(t, "LAB HTTP "); got != independent.response() {
		t.Fatalf("independent route failed on the same HTTP/2 connection: %s", got)
	} else {
		t.Logf("independent route on the same HTTP/2 connection: %s", got)
	}
	l.assertRetirementAppPeersClosed(b)
	l.assertNoRetirementListener(b)
	l.assertGraph(graph)
	l.refuse("/r0")
	l.assertSameApp(b)
}

func (l workerTLSLab) assertRetirementAppPeersClosed(b workerTLSBinding) {
	l.t.Helper()
	eventually(l.t, "both specific app peers closed after "+b.epoch, 3*time.Second, func() bool {
		log := l.docker(l.worker, "logs", b.container)
		for _, kind := range []string{"stream", "idle"} {
			_, after, ok := strings.Cut(log, "APP "+kind+" peer "+b.epoch+" conn=")
			id, _, _ := strings.Cut(after, "\n")
			if _, err := strconv.Atoi(id); !ok || err != nil || !slices.Contains(strings.Split(log, "\n"), "APP CLOSED conn="+id) {
				return false
			}
		}
		l.t.Logf("same worker app observed both connections close:\n%s", log)
		return true
	})
}

func (l workerTLSLab) assertNoRetirementListener(b workerTLSBinding) {
	l.t.Helper()
	out := l.docker(l.worker, "exec", "-e", "KRILL_WORKER_LAB_ROLE=sockets", b.container, workerFixtureBinary, "-test.v", workerFixtureTest)
	if !strings.Contains(out, "LAB HELPER SOCKETS listen=0 established=0") {
		l.t.Fatalf("helper kept its listener or established socket: %s", out)
	}
	l.t.Logf("epoch=%s: zero listening/established sockets on %s", b.epoch, workerTLSListen)
}

func (l workerTLSLab) assertSameApp(b workerTLSBinding) {
	l.t.Helper()
	inspect := l.docker(l.worker, "inspect", "--format", "{{.ID}} {{.State.Running}} {{.State.StartedAt}}", b.container)
	if inspect != b.container+" true "+b.incarnation {
		l.t.Fatalf("fixture app incarnation changed during helper retirement: %s", inspect)
	}
	out := l.docker(l.worker, "exec", "-e", "KRILL_WORKER_LAB_ROLE=retirement-app-probe", b.container, workerFixtureBinary, "-test.v", workerFixtureTest)
	if !strings.Contains(out, "APP PROBE task="+b.task.ID+" port="+b.port+"\n") {
		l.t.Fatalf("app stopped serving its loopback marker: %s", out)
	}
	l.t.Logf("app %s kept serving with startup %s", b.container, b.incarnation)
}

func (l workerTLSLab) removeRetiredHelper(b workerTLSBinding) {
	l.t.Helper()
	if l.docker(l.worker, "info", "--format", "{{.Swarm.NodeID}}") != b.task.NodeID || len(b.helper) != 64 || b.helper == b.container {
		l.t.Fatal("refusing cleanup outside the exact worker binding")
	}
	inspect := l.docker(l.worker, "inspect", "--type", "container", "--format", `{{.ID}} {{.HostConfig.NetworkMode}} {{index .Config.Labels "krill.fixture.epoch"}}`, b.helper)
	if inspect != b.helper+" container:"+b.container+" "+b.epoch {
		l.t.Fatalf("refusing cleanup of an unowned helper: %s", inspect)
	}
	l.t.Logf("retired helper %s log:\n%s", b.helper, l.docker(l.worker, "logs", b.helper))
	if removed := l.docker(l.worker, "rm", "-f", b.helper); removed != b.helper {
		l.t.Fatalf("unexpected exact-ID cleanup result: %s", removed)
	}
	if out, err := l.output(l.worker, "docker", "inspect", "--type", "container", b.helper); err == nil || !strings.Contains(out, "No such") {
		l.t.Fatalf("old helper remained after exact cleanup: %s (%v)", out, err)
	}
	l.t.Logf("cleaned only the terminal helper by exact ID %s", b.helper)
}

func (l workerTLSLab) command(ctx context.Context, box string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "docker", append([]string{"--host", l.socket, "exec", "-i", box}, args...)...)
}

func (l workerTLSLab) output(box string, args ...string) (string, error) {
	out, err := l.command(l.ctx, box, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (l workerTLSLab) must(box string, args ...string) string {
	l.t.Helper()
	out, err := l.output(box, args...)
	if err != nil {
		l.t.Fatalf("nested exec %v: %v: %s", args, err, out)
	}
	return out
}

func (l workerTLSLab) docker(box string, args ...string) string {
	l.t.Helper()
	return l.must(box, append([]string{"docker"}, args...)...)
}

func (l workerTLSLab) cleanupDockerLogs(box, id string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	out, err := l.command(ctx, box, "docker", "logs", id).CombinedOutput()
	if err != nil {
		l.t.Errorf("collect fixture logs for %s: %v", id, err)
	}
	return string(out)
}

func (l workerTLSLab) file(box, file, body string) {
	l.t.Helper()
	cmd := l.command(l.ctx, box, "sh", "-ec", `umask 077; tee "$1" >/dev/null`, "fixture", file)
	cmd.Stdin = strings.NewReader(body)
	out, err := cmd.CombinedOutput()
	if err != nil {
		l.t.Fatalf("stage private fixture file %s: %v: %s", file, err, out)
	}
}

func (l workerTLSLab) tasks(service, port string, count int) []swarm.Task {
	l.t.Helper()
	var tasks []swarm.Task
	eventually(l.t, fmt.Sprintf("%d local worker tasks with applied fixture port %s", count, port), 22*time.Second, func() bool {
		ids := strings.Fields(l.docker(l.manager, "service", "ps", "--no-trunc", "--filter", "desired-state=running", "-q", service))
		if len(ids) != count {
			return false
		}
		data, err := l.output(l.manager, append([]string{"docker", "inspect", "--type", "task"}, ids...)...)
		if err != nil || json.Unmarshal([]byte(data), &tasks) != nil || len(tasks) != count {
			return false
		}
		for _, t := range tasks {
			if t.ServiceID != service || t.NodeID != l.node || t.DesiredState != swarm.TaskStateRunning || t.Status.State != swarm.TaskStateRunning ||
				t.Status.ContainerStatus == nil || len(t.Status.ContainerStatus.ContainerID) != 64 || t.Spec.ContainerSpec == nil ||
				!slices.Contains(t.Spec.ContainerSpec.Env, "KRILL_WORKER_LAB_PORT="+port) {
				return false
			}
		}
		return true
	})
	slices.SortFunc(tasks, func(a, b swarm.Task) int { return a.Slot - b.Slot })
	return tasks
}

func (l workerTLSLab) bind(tasks []swarm.Task, port string) []workerTLSBinding {
	l.t.Helper()
	bindings := make([]workerTLSBinding, 0, len(tasks))
	for _, task := range tasks {
		bindings = append(bindings, l.bindOne(task, port, ""))
	}
	return bindings
}

func (l workerTLSLab) bindOne(task swarm.Task, port, epoch string) workerTLSBinding {
	l.t.Helper()
	id := task.Status.ContainerStatus.ContainerID
	actual := l.docker(l.worker, "inspect", "--format", `{{.ID}} {{index .Config.Labels "com.docker.swarm.task.id"}} {{.State.Running}} {{.State.StartedAt}}`, id)
	incarnation, matches := strings.CutPrefix(actual, id+" "+task.ID+" true ")
	if !matches || incarnation == "" {
		l.t.Fatalf("worker container does not match task: %s", actual)
	}
	ip := l.docker(l.worker, "inspect", "--format", `{{range .NetworkSettings.Networks}}{{if eq .NetworkID "`+l.network+`"}}{{.IPAddress}}{{end}}{{end}}`, id)
	addr, err := netip.ParseAddr(ip)
	pathMust(l.t, err)
	if !addr.Is4() || !addr.IsPrivate() {
		l.t.Fatalf("unexpected worker overlay address: %s", ip)
	}
	instance, role := task.ID, "helper"
	args := []string{"run", "-d", "--pull=never"}
	if epoch != "" {
		instance += "-" + epoch
		role = "retirement-helper"
		args = append(args, "-i", "--label", "krill.fixture.epoch="+epoch, "--env", "KRILL_WORKER_LAB_EPOCH="+epoch)
	}
	name := "task-" + instance + ".worker.example.test"
	keyDir := "/lab/helper-" + instance
	l.must(l.worker, "mkdir", keyDir)
	pair, err := IssueServer(l.ca, name, time.Now())
	pathMust(l.t, err)
	l.file(l.worker, path.Join(keyDir, "leaf.pem"), pair.CertPEM)
	l.file(l.worker, path.Join(keyDir, "leaf.key"), pair.KeyPEM)
	l.file(l.worker, path.Join(keyDir, "ca.pem"), l.ca.CertPEM)
	l.must(l.worker, "chown", "-R", "65532:65532", keyDir)
	l.must(l.worker, "chmod", "0700", keyDir)
	helper := l.docker(l.worker, append(args, "--name", "fixture-helper-"+instance, "--network", "container:"+id,
		"--user", "65532:65532", "--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges=true", "--ipc=private",
		"--mount", "type=bind,src=/lab/helper.test,dst="+workerFixtureBinary+",readonly", "--mount", "type=bind,src="+keyDir+",dst=/keys,readonly",
		"--env", "KRILL_WORKER_LAB_ROLE="+role, "--env", "KRILL_WORKER_LAB_PORT="+port, "--env", "KRILL_WORKER_LAB_OVERLAY_IP="+ip,
		"--env", "KRILL_WORKER_LAB_IDENTITY="+name, "--entrypoint", workerFixtureBinary, "traefik:"+traefik.TraefikVersion, "-test.v", workerFixtureTest)...)
	l.t.Cleanup(func() {
		if epoch == "explicit" {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			if out, err := l.command(ctx, l.worker, "docker", "logs", helper).CombinedOutput(); err == nil || !strings.Contains(string(out), "No such container") {
				l.t.Logf("helper %s log (%v):\n%s", helper, err, out)
			}
			return
		}
		l.t.Logf("helper %s log:\n%s", helper, l.cleanupDockerLogs(l.worker, helper))
	})
	b := workerTLSBinding{task: task, container: id, helper: helper, ip: ip, port: port, name: name, epoch: epoch, incarnation: incarnation}
	b.namespace = l.checkNamespaces(b, keyDir)
	return b
}

func (l workerTLSLab) checkNamespaces(b workerTLSBinding, keyDir string) string {
	l.t.Helper()
	var inspect struct {
		Config     struct{ User string }
		HostConfig struct {
			NetworkMode, PidMode, IpcMode               string
			Privileged, ReadonlyRootfs, PublishAllPorts bool
			CapAdd, CapDrop                             []string
			PortBindings                                map[string]any
		}
		Mounts []struct {
			Source, Destination string
			RW                  bool
		}
	}
	pathMust(l.t, json.Unmarshal([]byte(l.docker(l.worker, "inspect", "--format", "{{json .}}", b.helper)), &inspect))
	h := inspect.HostConfig
	if h.NetworkMode != "container:"+b.container || h.Privileged || !h.ReadonlyRootfs || h.PublishAllPorts || len(h.PortBindings) != 0 ||
		h.PidMode != "" || h.IpcMode != "private" || len(h.CapAdd) != 0 || !slices.Equal(h.CapDrop, []string{"ALL"}) || inspect.Config.User != "65532:65532" ||
		l.docker(l.worker, "port", b.helper) != "" {
		l.t.Fatalf("helper violated the isolated container spec: %+v", h)
	}
	want := map[string]string{}
	if keyDir != "" {
		want = map[string]string{workerFixtureBinary: "/lab/helper.test", "/keys": keyDir}
	}
	if len(inspect.Mounts) != len(want) {
		l.t.Fatalf("unexpected helper mounts: %+v", inspect.Mounts)
	}
	for _, mount := range inspect.Mounts {
		if mount.RW || want[mount.Destination] != mount.Source {
			l.t.Fatalf("unexpected helper mount: %+v", mount)
		}
		delete(want, mount.Destination)
	}
	pid := func(id string) string {
		p := l.docker(l.worker, "inspect", "--format", "{{.State.Pid}}", id)
		n, err := strconv.Atoi(p)
		if err != nil || n < 2 {
			l.t.Fatalf("no live worker PID for %s: %s", id, p)
		}
		return p
	}
	appPID, helperPID := pid(b.container), pid(b.helper)
	var netNS string
	for _, ns := range []string{"net", "pid", "mnt", "ipc", "uts", "cgroup", "user", "time"} {
		app := l.must(l.worker, "readlink", "/proc/"+appPID+"/ns/"+ns)
		helper := l.must(l.worker, "readlink", "/proc/"+helperPID+"/ns/"+ns)
		host := l.must(l.worker, "readlink", "/proc/1/ns/"+ns)
		switch ns {
		case "net":
			if app != helper || helper == host {
				l.t.Fatalf("helper network namespace did not join the task: %s %s %s", app, helper, host)
			}
			netNS = app
		case "user", "time":
			// These are daemon defaults, not joined via the target container.
		default:
			if app == helper || helper == host {
				l.t.Fatalf("helper unexpectedly shares %s: %s %s %s", ns, app, helper, host)
			}
		}
		l.t.Logf("task=%s %s app=%s helper=%s DinD=%s", b.task.ID, ns, app, helper, host)
	}
	status := l.must(l.worker, "grep", "-E", "^(CapEff|CapBnd|CapAmb|NoNewPrivs|Uid):", "/proc/"+helperPID+"/status")
	for _, row := range []string{"CapEff:\t0000000000000000", "CapBnd:\t0000000000000000", "CapAmb:\t0000000000000000", "NoNewPrivs:\t1", "Uid:\t65532\t65532\t65532\t65532"} {
		if !strings.Contains(status, row) {
			l.t.Fatalf("unexpected kernel credentials: %s", status)
		}
	}
	l.t.Logf("verified task=%s container=%s helper=%s IP=%s port=%s; %+v; %s", b.task.ID, b.container, b.helper, b.ip, b.port, inspect, strings.ReplaceAll(status, "\n", "; "))
	return netNS
}

func (l workerTLSLab) graph(bindings []workerTLSBinding) []byte {
	l.t.Helper()
	routers, services, transports := pathConfig{}, pathConfig{}, pathConfig{}
	for i, b := range bindings {
		key := "r" + strconv.Itoa(i)
		routers[key] = pathConfig{"rule": "Host(`" + workerFrontHost + "`) && Path(`/" + key + "`)", "entryPoints": []string{"websecure"}, "service": key, "tls": pathConfig{}}
		services[key] = pathConfig{"loadBalancer": pathConfig{"serversTransport": key, "servers": []pathConfig{{"url": "https://" + net.JoinHostPort(b.ip, workerTLSListen)}}}}
		transports[key] = pathConfig{"serverName": b.name, "rootCAs": []string{"/gate/ca.pem"}, "forwardingTimeouts": pathConfig{"dialTimeout": "2s", "responseHeaderTimeout": "3s"}}
	}
	graph, err := json.Marshal(pathConfig{
		"http": pathConfig{"routers": routers, "services": services, "serversTransports": transports},
		"tls":  pathConfig{"certificates": []pathConfig{{"certFile": "/gate/front.pem", "keyFile": "/gate/front.key"}}},
	})
	pathMust(l.t, err)
	return graph
}

func (l workerTLSLab) publish(graph []byte) {
	l.file(l.manager, "/lab/gate/next.tmp", string(graph))
	l.must(l.manager, "mv", "/lab/gate/next.tmp", "/lab/gate/routes.yaml")
	l.t.Logf("fixture published graph sha256=%x", sha256.Sum256(graph))
}

func (l workerTLSLab) assertGraph(graph []byte) {
	l.t.Helper()
	view := l.docker(l.manager, "exec", l.gateway, "sha256sum", "/gate/routes.yaml")
	if !strings.HasPrefix(view, fmt.Sprintf("%x ", sha256.Sum256(graph))) {
		l.t.Fatalf("stale graph changed during the lifecycle check: %s", view)
	}
	l.t.Logf("unchanged candidate graph: %s", view)
}

func (l workerTLSLab) probeArgs() []string {
	return []string{"docker", "exec", "-i", "-e", "KRILL_WORKER_LAB_ROLE=probe", l.gateway, workerFixtureBinary, "-test.v", workerFixtureTest}
}

func (l workerTLSLab) request(route string) (string, error) {
	cmd := l.command(l.ctx, l.manager, l.probeArgs()...)
	cmd.Stdin = strings.NewReader(route + "\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("probe %s: %w: %s", route, err, out)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "LAB HTTP ") {
			return line, nil
		}
	}
	return "", fmt.Errorf("probe %s did not return an HTTP observation: %s", route, out)
}

func (b workerTLSBinding) response() string {
	return fmt.Sprintf("LAB HTTP 200 %q", "task="+b.task.ID+" port="+b.port)
}

func (l workerTLSLab) awaitMarker(route string, b workerTLSBinding) {
	l.t.Helper()
	var last string
	var err error
	defer func() { l.t.Logf("%s expected=%s observed=%s err=%v", route, b.response(), last, err) }()
	eventually(l.t, "expected worker marker on "+route, 12*time.Second, func() bool {
		last, err = l.request(route)
		return err == nil && last == b.response()
	})
}

func (l workerTLSLab) refuse(route string) {
	l.t.Helper()
	r, err := l.request(route)
	pathMust(l.t, err)
	if !strings.HasPrefix(r, "LAB HTTP 5") || strings.Contains(r, "task=") {
		l.t.Fatalf("stale %s did not refuse the request: %s", route, r)
	}
	l.t.Logf("stale %s on new frontend connection: %s", route, r)
}

func (l workerTLSLab) assertAppHit(b workerTLSBinding) {
	l.t.Helper()
	out := l.docker(l.worker, "logs", b.container)
	if !strings.Contains(out, "APP HIT task="+b.task.ID+" port="+b.port) {
		l.t.Fatalf("missing expected worker HTTP hit: %s", out)
	}
	l.t.Logf("worker HTTP evidence: %s", out)
}

func (l workerTLSLab) awaitStopped(b workerTLSBinding) {
	l.t.Helper()
	eventually(l.t, "old app stopped on worker "+b.task.ID, 14*time.Second, func() bool {
		s, err := l.output(l.worker, "docker", "inspect", "--format", "{{.State.Running}}", b.container)
		return (err == nil && s == "false") || (err != nil && strings.Contains(s, "No such"))
	})
}

func (l workerTLSLab) observeRetired(b workerTLSBinding) {
	l.t.Helper()
	app, _ := l.output(l.worker, "docker", "inspect", "--format", "app running={{.State.Running}}", b.container)
	pid, err := l.output(l.worker, "docker", "inspect", "--format", "{{.State.Pid}}", b.helper)
	if err != nil || pid == "0" {
		l.t.Logf("retired task=%s: %s, helper not running: %s", b.task.ID, app, pid)
		return
	}
	ns := l.must(l.worker, "readlink", "/proc/"+pid+"/ns/net")
	if ns != b.namespace {
		l.t.Fatal("old helper moved to a different network namespace")
	}
	l.t.Logf("retired task=%s: %s, helper still running in old netns %s", b.task.ID, app, ns)
	l.t.Logf("retired loopback/TLS observation: %s", l.docker(l.worker, "exec", "-e", "KRILL_WORKER_LAB_ROLE=retired", b.helper, workerFixtureBinary, "-test.v", workerFixtureTest))
}

func (l workerTLSLab) recordReuse(previous, next []workerTLSBinding) {
	l.t.Helper()
	for _, old := range previous {
		for _, current := range next {
			if old.ip != current.ip {
				continue
			}
			logs := l.docker(l.manager, "logs", l.gateway)
			if !strings.Contains(logs, "x509: certificate is valid for "+current.name+", not "+old.name) {
				l.t.Errorf("address reuse %s did not yield a verified SAN rejection", old.ip)
			} else {
				l.t.Logf("actual reuse %s: fresh TLS rejected the replacement SAN before HTTP", old.ip)
			}
			return
		}
	}
	l.t.Log("UNVERIFIED allocator reuse: old and new worker task IPs differed; unreachability is not a SAN test")
}

func (l workerTLSLab) hold(route string, b workerTLSBinding) *workerLabStream {
	l.t.Helper()
	p := l.start(l.manager, l.probeArgs()...)
	p.line(l.t, "LAB PROBE READY")
	p.send(l.t, route)
	if got := p.line(l.t, "LAB HTTP "); got != b.response() {
		l.t.Fatalf("could not hold expected HTTP/2 connection: %s", got)
	}
	l.t.Logf("before change task=%s: %s", b.task.ID, l.docker(l.worker, "exec", "-e", "KRILL_WORKER_LAB_ROLE=sockets", b.helper, workerFixtureBinary, "-test.v", workerFixtureTest))
	return p
}

type workerLabStream struct {
	input  io.WriteCloser
	lines  *bufio.Scanner
	cancel context.CancelFunc
}

func (l workerTLSLab) start(box string, args ...string) *workerLabStream {
	l.t.Helper()
	ctx, cancel := context.WithCancel(l.ctx)
	cmd := l.command(ctx, box, args...)
	in, err := cmd.StdinPipe()
	pathMust(l.t, err)
	out, err := cmd.StdoutPipe()
	pathMust(l.t, err)
	cmd.Stderr = os.Stderr
	pathMust(l.t, cmd.Start())
	p := &workerLabStream{input: in, lines: bufio.NewScanner(out), cancel: cancel}
	l.t.Cleanup(func() {
		_ = in.Close()
		p.cancel()
		_ = cmd.Wait()
	})
	return p
}

func (p *workerLabStream) line(t *testing.T, prefix string) string {
	t.Helper()
	var output bytes.Buffer
	for p.lines.Scan() {
		v := p.lines.Text()
		if strings.HasPrefix(v, "LAB FAIL ") {
			t.Fatal(v)
		}
		if strings.HasPrefix(v, prefix) {
			return v
		}
		_, _ = fmt.Fprintln(&output, v)
	}
	t.Fatalf("missing %q in fixture stream: %v\n%s", prefix, p.lines.Err(), output.String())
	return ""
}

func (p *workerLabStream) send(t *testing.T, line string) {
	t.Helper()
	_, err := fmt.Fprintln(p.input, line)
	pathMust(t, err)
}
