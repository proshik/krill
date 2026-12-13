package docker

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"
	"github.com/docker/docker/pkg/stdcopy"
)

const (
	IngressHelperPort   = 8443
	IngressHelperMode   = "--internal-link-ingress-helper"
	ingressHelperBinary = "/usr/local/bin/krill"
)

const (
	ingressAppLabel      = "krill.ingress.app"
	ingressOrgLabel      = "krill.ingress.org"
	ingressPortLabel     = "krill.ingress.port"
	ingressRevisionLabel = "krill.ingress.revision"
	ingressEpochLabel    = "krill.ingress.helper.epoch"
	ingressTaskLabel     = "krill.ingress.helper.task"
)

var errIngressBinding = errors.New("could not verify ingress task binding")

// IngressTaskLabels describes one applied TaskTemplate, not editable service labels.
func IngressTaskLabels(org, app int64, port uint16, revision string) map[string]string {
	return map[string]string{ingressAppLabel: strconv.FormatInt(app, 10), ingressOrgLabel: strconv.FormatInt(org, 10),
		ingressPortLabel: strconv.Itoa(int(port)), ingressRevisionLabel: revision}
}

type IngressTask struct {
	OrgID, AppID                            int64
	ServiceID, TaskID, NodeID, ContainerID  string
	Network, NetworkID, StartedAt, Revision string
	Image                                   string
	IP                                      netip.Addr
	Port                                    uint16
}

type IngressWorker struct {
	engine  *dockerEngine
	standby atomic.Pointer[ingressStandby]
}

type ingressStandby struct {
	app int64
	id  string
}

func (w *IngressWorker) RegisterStandby(app int64, id string) {
	if id == "" {
		w.standby.Store(nil)
		return
	}
	w.standby.Store(&ingressStandby{app: app, id: id})
}

func (w *IngressWorker) ownsIngressService(svc swarm.Service, app int64) bool {
	if svc.Spec.Name == ServiceName(app) {
		return true
	}
	standby := w.standby.Load()
	return standby != nil && standby.app == app && standby.id == svc.ID
}

func NewIngressWorker(manager *client.Client, remote RemoteClientProvider) *IngressWorker {
	return &IngressWorker{engine: &dockerEngine{cli: manager, remoteProvider: func(ctx context.Context, node string) (*client.Client, func() error, error) {
		info, err := manager.Info(ctx)
		if err != nil || info.Swarm.NodeID == "" {
			return nil, nil, errIngressBinding
		}
		if info.Swarm.NodeID == node {
			return nil, nil, nil
		}
		if remote == nil {
			return nil, nil, errors.New("ingress worker is not registered")
		}
		cli, release, err := remote(ctx, node)
		if err != nil || cli == nil {
			if release != nil {
				_ = release()
			}
			return nil, nil, errors.New("could not reach registered ingress worker")
		}
		return cli, release, nil
	}}}
}

func fullContainerID(id string) bool {
	_, err := hex.DecodeString(id)
	return len(id) == 64 && err == nil
}

func ingressTaskRunning(t swarm.Task) bool {
	return t.ID != "" && t.ServiceID != "" && t.NodeID != "" && t.DesiredState == swarm.TaskStateRunning &&
		t.Status.State == swarm.TaskStateRunning && t.Status.ContainerStatus != nil && fullContainerID(t.Status.ContainerStatus.ContainerID) &&
		t.Spec.ContainerSpec != nil
}

func appliedIngressTask(org, app int64, netName, netID string, task swarm.Task, c container.InspectResponse) (IngressTask, error) {
	if !ingressTaskRunning(task) || c.ContainerJSONBase == nil || c.ID != task.Status.ContainerStatus.ContainerID || c.Config == nil ||
		c.State == nil || !c.State.Running || c.State.Paused || c.State.Restarting || c.State.Pid < 2 || c.NetworkSettings == nil {
		return IngressTask{}, errIngressBinding
	}
	started, err := time.Parse(time.RFC3339Nano, c.State.StartedAt)
	if err != nil || started.IsZero() {
		return IngressTask{}, errIngressBinding
	}
	labels := task.Spec.ContainerSpec.Labels
	port, err := strconv.ParseUint(labels[ingressPortLabel], 10, 16)
	rev := labels[ingressRevisionLabel]
	if err != nil || port == 0 || port == IngressHelperPort || rev == "" || len(rev) > 128 {
		return IngressTask{}, errIngressBinding
	}
	for key, val := range IngressTaskLabels(org, app, uint16(port), rev) {
		if labels[key] != val || c.Config.Labels[key] != val {
			return IngressTask{}, errIngressBinding
		}
	}
	if c.Config.Labels["com.docker.swarm.task.id"] != task.ID || c.Config.Labels["com.docker.swarm.service.id"] != task.ServiceID ||
		c.Config.Labels["com.docker.swarm.node.id"] != task.NodeID {
		return IngressTask{}, errIngressBinding
	}
	ep := c.NetworkSettings.Networks[netName]
	if ep == nil || ep.NetworkID != netID {
		return IngressTask{}, errIngressBinding
	}
	ip, err := netip.ParseAddr(ep.IPAddress)
	if err != nil || !ip.Is4() || !ip.IsPrivate() {
		return IngressTask{}, errIngressBinding
	}
	for _, attachment := range task.NetworksAttachments {
		if attachment.Network.ID == netID && slices.ContainsFunc(attachment.Addresses, func(addr string) bool {
			p, err := netip.ParsePrefix(addr)
			return err == nil && p.Addr() == ip
		}) {
			return IngressTask{OrgID: org, AppID: app, ServiceID: task.ServiceID, TaskID: task.ID, NodeID: task.NodeID, ContainerID: c.ID,
				Network: netName, NetworkID: netID, StartedAt: c.State.StartedAt, Revision: rev, Image: task.Spec.ContainerSpec.Image, IP: ip, Port: uint16(port)}, nil
		}
	}
	return IngressTask{}, errIngressBinding
}

func (w *IngressWorker) InspectTask(ctx context.Context, org, app int64, netName, taskID string) (IngressTask, error) {
	if app < 1 || org < 1 || netName == "" || taskID == "" {
		return IngressTask{}, errIngressBinding
	}
	m := w.engine.cli
	t, _, err := m.TaskInspectWithRaw(ctx, taskID)
	if err != nil || t.ID != taskID || !ingressTaskRunning(t) {
		return IngressTask{}, errIngressBinding
	}
	svc, _, err := m.ServiceInspectWithRaw(ctx, t.ServiceID, swarm.ServiceInspectOptions{})
	if err != nil || svc.ID != t.ServiceID || !w.ownsIngressService(svc, app) || !sameIngressTemplate(svc.Spec.TaskTemplate, t.Spec) {
		return IngressTask{}, errIngressBinding
	}
	netID, err := w.ingressNetwork(ctx, netName)
	if err != nil {
		return IngressTask{}, err
	}
	return w.inspectIngressTask(ctx, org, app, netName, netID, t)
}

func (w *IngressWorker) ingressNetwork(ctx context.Context, netName string) (string, error) {
	nw, err := w.engine.cli.NetworkInspect(ctx, netName, network.InspectOptions{})
	if err != nil || nw.Name != netName || nw.ID == "" || nw.Driver != "overlay" || nw.Scope != "swarm" {
		return "", errIngressBinding
	}
	return nw.ID, nil
}

func sameIngressTemplate(current, applied swarm.TaskSpec) bool {
	a, b := current.ContainerSpec, applied.ContainerSpec
	if a == nil || b == nil || a.Image != b.Image {
		return false
	}
	for _, key := range []string{ingressAppLabel, ingressOrgLabel, ingressPortLabel, ingressRevisionLabel} {
		if a.Labels[key] == "" || a.Labels[key] != b.Labels[key] {
			return false
		}
	}
	return true
}

func (w *IngressWorker) inspectIngressTask(ctx context.Context, org, app int64, netName, netID string, t swarm.Task) (IngressTask, error) {
	cli, release, err := w.engine.verifiedNodeClient(ctx, t.NodeID)
	if err != nil {
		return IngressTask{}, err
	}
	defer release()
	c, err := cli.ContainerInspect(ctx, t.Status.ContainerStatus.ContainerID)
	if err != nil {
		return IngressTask{}, errIngressBinding
	}
	return appliedIngressTask(org, app, netName, netID, t, c)
}

// IngressReplicas gives the candidate a complete, rechecked view or an error;
// a partial observation cannot be used to remove or renew a replica.
func (w *IngressWorker) IngressReplicas(ctx context.Context, org, app int64, netName string) ([]IngressTask, error) {
	svc, found, err := w.engine.findService(ctx, ServiceName(app))
	if err != nil || !found {
		return nil, err
	}
	return w.ingressReplicas(ctx, org, app, netName, svc)
}

func (w *IngressWorker) IngressServiceReplicas(ctx context.Context, org, app int64, netName, serviceID string) ([]IngressTask, error) {
	svc, _, err := w.engine.cli.ServiceInspectWithRaw(ctx, serviceID, swarm.ServiceInspectOptions{})
	if err != nil || svc.ID != serviceID || !w.ownsIngressService(svc, app) {
		return nil, errIngressBinding
	}
	return w.ingressReplicas(ctx, org, app, netName, svc)
}

func (w *IngressWorker) ingressReplicas(ctx context.Context, org, app int64, netName string, svc swarm.Service) ([]IngressTask, error) {
	r := svc.Spec.Mode.Replicated
	if r == nil || r.Replicas == nil {
		return nil, errIngressBinding
	}
	list := func() ([]swarm.Task, error) {
		return w.engine.cli.TaskList(ctx, swarm.TaskListOptions{Filters: filters.NewArgs(
			filters.Arg("service", svc.ID), filters.Arg("desired-state", "running"),
		)})
	}
	tasks, err := list()
	if err != nil || uint64(len(tasks)) != *r.Replicas {
		return nil, errIngressBinding
	}
	bindings := make([]IngressTask, 0, len(tasks))
	if len(tasks) != 0 {
		netID, err := w.ingressNetwork(ctx, netName)
		if err != nil {
			return nil, err
		}
		for _, task := range tasks {
			if task.ServiceID != svc.ID || !ingressTaskRunning(task) || !sameIngressTemplate(svc.Spec.TaskTemplate, task.Spec) {
				return nil, errIngressBinding
			}
			b, err := w.inspectIngressTask(ctx, org, app, netName, netID, task)
			if err != nil {
				return nil, err
			}
			bindings = append(bindings, b)
		}
	}
	after, err := list()
	if err != nil || len(after) != len(tasks) {
		return nil, errIngressBinding
	}
	versions := make(map[string]uint64, len(tasks))
	for _, t := range tasks {
		versions[t.ID] = t.Version.Index
	}
	for _, t := range after {
		if v, ok := versions[t.ID]; !ok || v != t.Version.Index {
			return nil, errIngressBinding
		}
	}
	current, _, err := w.engine.cli.ServiceInspectWithRaw(ctx, svc.ID, swarm.ServiceInspectOptions{})
	if err != nil || current.ID != svc.ID || current.Version != svc.Version {
		return nil, errIngressBinding
	}
	return bindings, nil
}

type IngressHelperAttach struct {
	reader    *io.PipeReader
	att       types.HijackedResponse
	clipDone  chan struct{}
	closeConn func()
	closeOnce sync.Once
	id, epoch string
	startedAt string
	binding   IngressTask
	worker    *IngressWorker
}

func (a *IngressHelperAttach) ID() string                    { return a.id }
func (a *IngressHelperAttach) Read(p []byte) (int, error)    { return a.reader.Read(p) }
func (a *IngressHelperAttach) Write(p []byte) (int, error)   { return a.att.Conn.Write(p) }
func (a *IngressHelperAttach) SetDeadline(t time.Time) error { return a.att.Conn.SetDeadline(t) }

func (a *IngressHelperAttach) Close() error {
	a.closeOnce.Do(func() {
		_ = a.reader.Close()
		a.att.Close()
		a.closeConn()
		<-a.clipDone
	})
	return nil
}

func (w *IngressWorker) Start(ctx context.Context, binding IngressTask, image, epoch string) (_ *IngressHelperAttach, retErr error) {
	imgID, isID := strings.CutPrefix(image, "sha256:")
	if !isID || !fullContainerID(imgID) || epoch == "" {
		return nil, errors.New("ingress helper requires a local immutable runtime image")
	}
	if current, err := w.InspectTask(ctx, binding.OrgID, binding.AppID, binding.Network, binding.TaskID); err != nil || current != binding {
		return nil, errIngressBinding
	}
	cli, release, err := w.engine.verifiedNodeClient(ctx, binding.NodeID)
	if err != nil {
		return nil, err
	}
	kept := false
	defer func() {
		if !kept {
			release()
		}
	}()
	name := "krill-ingress-" + epoch
	a := &IngressHelperAttach{epoch: epoch, binding: binding, worker: w}
	im, _, err := cli.ImageInspectWithRaw(ctx, image)
	if err != nil || im.ID != image || im.Os != "linux" || im.Config == nil || len(im.Config.Volumes) != 0 {
		return nil, errors.New("ingress helper image not available on verified node")
	}
	resp, err := cli.ContainerCreate(ctx, &container.Config{
		Image: image, Entrypoint: []string{ingressHelperBinary}, Cmd: []string{IngressHelperMode}, User: "65532:65532",
		AttachStdin: true, AttachStdout: true, OpenStdin: true, Healthcheck: &container.HealthConfig{Test: []string{"NONE"}},
		Labels: map[string]string{ingressEpochLabel: epoch, ingressTaskLabel: binding.TaskID},
	}, &container.HostConfig{
		NetworkMode: "container:" + container.NetworkMode(binding.ContainerID), IpcMode: "private", ReadonlyRootfs: true,
		CapDrop: []string{"ALL"}, SecurityOpt: []string{"no-new-privileges=true"}, RestartPolicy: container.RestartPolicy{Name: "no"},
		LogConfig: container.LogConfig{Type: "none"},
	}, nil, nil, name)
	if err != nil {
		return nil, fmt.Errorf("create ingress helper: %w", err)
	}
	a.id = resp.ID
	defer func() {
		if !kept {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			retErr = errors.Join(retErr, a.Remove(cleanup))
		}
	}()
	lifetime, cancel := context.WithCancel(context.Background())
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	defer func() {
		if !kept {
			cancel()
		}
	}()
	attachClient, err := cancelableAttachClient(lifetime, cli)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !kept {
			_ = attachClient.Close()
		}
	}()
	a.att, err = attachClient.ContainerAttach(ctx, a.id, container.AttachOptions{Stream: true, Stdin: true, Stdout: true})
	if err != nil {
		return nil, err
	}
	defer func() {
		if !kept {
			a.att.Close()
		}
	}()
	if err := cli.ContainerStart(ctx, a.id, container.StartOptions{}); err != nil {
		return nil, err
	}
	info, err := cli.ContainerInspect(ctx, a.id)
	if err != nil || !a.owns(info) || !helperIsolated(info, image) || !info.State.Running || info.State.Pid <= 1 || info.State.StartedAt == "" || !stop() {
		return nil, errors.New("ingress helper did not start with verified isolation")
	}
	a.startedAt = info.State.StartedAt
	var sink *io.PipeWriter
	a.reader, sink = io.Pipe()
	a.clipDone = make(chan struct{})
	go func() {
		defer close(a.clipDone)
		_, err := stdcopy.StdCopy(sink, io.Discard, a.att.Reader)
		_ = sink.CloseWithError(err)
	}()
	a.closeConn = func() { cancel(); _ = attachClient.Close(); release() }
	kept = true
	return a, nil
}

func helperIsolated(c container.InspectResponse, image string) bool {
	h, cfg := c.HostConfig, c.Config
	return c.Image == image && c.State != nil && !c.State.Paused && !c.State.Restarting && cfg != nil && h != nil &&
		cfg.User == "65532:65532" && !cfg.Tty && slices.Equal(cfg.Entrypoint, []string{ingressHelperBinary}) && slices.Equal(cfg.Cmd, []string{IngressHelperMode}) &&
		!h.Privileged && h.ReadonlyRootfs && h.PidMode == "" && h.IpcMode == "private" && len(h.CapAdd) == 0 && slices.Equal(h.CapDrop, []string{"ALL"}) &&
		slices.Contains(h.SecurityOpt, "no-new-privileges=true") && !h.PublishAllPorts && len(h.PortBindings) == 0 && len(c.Mounts) == 0 &&
		h.RestartPolicy.Name == "no" && h.LogConfig.Type == "none"
}

// ReapDetached must run under the installed operator lock before opening any new helper session.
func (w *IngressWorker) ReapDetached(ctx context.Context, image string, bindings ...IngressTask) error {
	cli := w.engine.cli
	boxes, err := cli.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(filters.Arg("label", ingressEpochLabel))})
	if err != nil {
		return errIngressBinding
	}
	for _, box := range boxes {
		info, err := cli.ContainerInspect(ctx, box.ID)
		if errdefs.IsNotFound(err) {
			continue
		}
		if err != nil || info.ContainerJSONBase == nil || !helperIsolated(info, image) {
			return errIngressBinding
		}
		epoch := info.Config.Labels[ingressEpochLabel]
		if len(epoch) < 26 || len(epoch) > 48 || strings.Trim(epoch, "abcdefghijklmnopqrstuvwxyz234567") != "" || info.Name != "/krill-ingress-"+epoch {
			return errIngressBinding
		}
		i := slices.IndexFunc(bindings, func(b IngressTask) bool {
			a := IngressHelperAttach{id: box.ID, epoch: epoch, binding: b}
			return b.TaskID != "" && a.owns(info)
		})
		if i < 0 {
			return errIngressBinding
		}
		// Docker can leave stdin open after an attach disconnect, even after the lease expires.
		a := IngressHelperAttach{id: box.ID, epoch: epoch, startedAt: info.State.StartedAt, binding: bindings[i], worker: w}
		if err := a.StopAndRemove(ctx); err != nil {
			return errors.New("detached ingress helper stop or removal was not confirmed")
		}
	}
	return nil
}

func (a *IngressHelperAttach) owns(info container.InspectResponse) bool {
	return fullContainerID(a.id) && info.ContainerJSONBase != nil && info.ID == a.id && info.ID != a.binding.ContainerID &&
		info.Config != nil && info.Config.Labels[ingressEpochLabel] == a.epoch && info.Config.Labels[ingressTaskLabel] == a.binding.TaskID &&
		info.HostConfig != nil && info.HostConfig.NetworkMode == "container:"+container.NetworkMode(a.binding.ContainerID)
}

func (a *IngressHelperAttach) Recheck(ctx context.Context) error {
	b := a.binding
	if current, err := a.worker.InspectTask(ctx, b.OrgID, b.AppID, b.Network, b.TaskID); err != nil || current != b {
		return errIngressBinding
	}
	cli, release, err := a.worker.engine.verifiedNodeClient(ctx, b.NodeID)
	if err != nil {
		return err
	}
	defer release()
	info, err := cli.ContainerInspect(ctx, a.id)
	if err != nil || !a.owns(info) || info.State == nil || !info.State.Running || info.State.Paused || info.State.Restarting || info.State.StartedAt != a.startedAt {
		return errIngressBinding
	}
	return nil
}

func (a *IngressHelperAttach) Remove(ctx context.Context) error {
	return a.remove(ctx, false)
}

// StopAndRemove is used after an unacknowledged revoke. A timeout is never
// treated as a stopped helper: the same incarnation must be observed down.
func (a *IngressHelperAttach) StopAndRemove(ctx context.Context) error {
	return a.remove(ctx, true)
}

func (a *IngressHelperAttach) remove(ctx context.Context, requireStop bool) error {
	cli, release, err := a.worker.engine.verifiedNodeClient(ctx, a.binding.NodeID)
	if err != nil {
		return err
	}
	defer release()
	info, err := cli.ContainerInspect(ctx, a.id)
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil || !a.owns(info) || (a.startedAt != "" && (info.State == nil || info.State.StartedAt != a.startedAt)) {
		return errors.New("refusing cleanup of an unverified ingress helper")
	}
	if requireStop && (info.State == nil || info.State.Running || info.State.Restarting) {
		if err := cli.ContainerStop(ctx, a.id, container.StopOptions{Timeout: new(0)}); err != nil && !errdefs.IsNotFound(err) {
			return err
		}
		info, err = cli.ContainerInspect(ctx, a.id)
		if errdefs.IsNotFound(err) {
			return nil
		}
		if err != nil || !a.owns(info) || info.State == nil || info.State.Running || info.State.Restarting || info.State.StartedAt != a.startedAt {
			return errors.New("exact ingress helper stop not confirmed")
		}
	}
	if err := cli.ContainerRemove(ctx, a.id, container.RemoveOptions{Force: !requireStop}); err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	return nil
}
