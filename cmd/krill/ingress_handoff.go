package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/orgnet"
	"github.com/proshik/krill/internal/traefik"
)

const ingressStandbyLabel = "krill.ingress.standby"

type fixedIngressHandoff struct {
	ctx        context.Context
	api        *client.Client
	pool       *pgxpool.Pool
	trial      *traefik.InstalledIngressTrial
	view       traefik.InstalledIngressView
	publisher  *traefik.IngressSnapshotPublisher
	prep       *link.IngressReplicaPreparation
	worker     *docker.IngressWorker
	authority  *link.IngressHelperAuthority
	credential [32]byte

	mu        sync.Mutex
	closing   bool
	active    *fixedIngressSlot
	candidate *fixedIngressSlot
	slots     map[*fixedIngressSlot]struct{}
	jobs      sync.WaitGroup
}

type fixedIngressSlot struct {
	binding    docker.IngressTask
	credential [32]byte
	helper     *link.IngressHelper
	endpoint   link.IngressHelperEndpoint
	until      time.Time
	cancel     context.CancelFunc
	done       chan struct{}
}

func (h *fixedIngressHandoff) openSlot(ctx context.Context, binding docker.IngressTask) (*fixedIngressSlot, error) {
	helper, err := link.StartIngressHelper(ctx, h.worker, h.authority, link.IngressHelperStart{
		OrgID: binding.OrgID, AppID: binding.AppID, TaskID: binding.TaskID, ImageID: h.view.Plan.App.ImageID,
		Authorize: func(ctx context.Context, got docker.IngressTask) error {
			if got != binding {
				return errors.New("installed ingress replica changed")
			}
			return h.prep.AuthorizeReplica(ctx, got)
		},
	})
	if err != nil {
		return nil, err
	}
	local, cancel := context.WithCancel(h.ctx)
	endpoint, until, _ := helper.LeaseEndpoint()
	slot := &fixedIngressSlot{binding: binding, credential: h.credential, helper: helper, endpoint: endpoint, until: until, cancel: cancel, done: make(chan struct{})}
	h.mu.Lock()
	h.slots[slot] = struct{}{}
	h.mu.Unlock()
	go h.renewSlot(local, slot)
	return slot, nil
}

func (h *fixedIngressHandoff) renewSlot(ctx context.Context, slot *fixedIngressSlot) {
	defer close(slot.done)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := slot.helper.Renew(probe)
		cancel()
		_, until, live := slot.helper.LeaseEndpoint()
		h.mu.Lock()
		if err == nil && live {
			slot.until = until
			switch {
			case h.active == slot:
				err = h.writeTarget("active", slot)
			case h.candidate == slot:
				err = h.writeTarget("candidate", slot)
			}
		} else {
			slot.until = time.Time{}
		}
		h.mu.Unlock()
		if err != nil && ctx.Err() == nil {
			slog.Warn("fixed ingress replica lease not renewed", "task", slot.binding.TaskID, "err", err)
		}
	}
}

func (h *fixedIngressHandoff) writeTarget(name string, slot *fixedIngressSlot) error {
	if time.Until(slot.until) < time.Second {
		return errors.New("fixed ingress replica does not have a fresh lease")
	}
	return h.trial.WriteAppTarget(h.view, name, slot.endpoint.HTTPBackend("", ""), slot.until, slot.credential)
}

func (h *fixedIngressHandoff) selectTarget(name string, slot *fixedIngressSlot) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.writeTarget(name, slot); err != nil {
		return err
	}
	if name == "active" {
		h.active, h.candidate = slot, nil
	} else {
		h.candidate = slot
	}
	return nil
}

func (h *fixedIngressHandoff) retireSlot(ctx context.Context, slot *fixedIngressSlot) error {
	h.mu.Lock()
	if h.candidate == slot {
		h.candidate = nil
	}
	h.mu.Unlock()
	slot.cancel()
	select {
	case <-slot.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := slot.helper.Retire(ctx); err != nil {
		return err
	}
	h.mu.Lock()
	delete(h.slots, slot)
	h.mu.Unlock()
	return nil
}

func (h *fixedIngressHandoff) rotateGateway(v traefik.InstalledIngressView) error {
	lock, err := h.trial.LockOperator()
	if err != nil {
		return nil
	}
	defer lock.Close()
	v, err = h.trial.View(h.ctx)
	if err != nil || v.Rotation == nil {
		return err
	}
	r := *v.Rotation
	ctx, cancel := context.WithDeadline(h.ctx, r.Until)
	defer cancel()
	err = h.executeGatewayRotation(ctx, v)
	if err == nil {
		return nil
	}
	slog.Warn("installed gateway client rotation did not settle", "err", err)
	recoverCtx, stop := context.WithTimeout(h.ctx, 8*time.Second)
	defer stop()
	return errors.Join(err, h.recoverGatewayRotation(recoverCtx))
}

func (h *fixedIngressHandoff) executeGatewayRotation(ctx context.Context, v traefik.InstalledIngressView) error {
	r := *v.Rotation
	h.mu.Lock()
	slot := h.active
	ready := slot != nil && slot.credential == r.Old && slot.binding == v.Plan.App.Binding && time.Until(slot.until) > time.Second
	h.mu.Unlock()
	if !ready || r.Committed {
		return errors.New("gateway rotation has no live predecessor")
	}
	proof := func(ctx context.Context, op string, id [32]byte) error {
		return h.trial.WitnessAppHandoff(ctx, v, h.publisher, fmt.Sprintf("credential-%s:%s:%x", op, slot.endpoint.ServerName, id))
	}
	if err := proof(ctx, "current", r.Old); err != nil {
		return err
	}
	leaf, _, _, err := ingressAppCredential(r.Next)
	if err != nil {
		return err
	}
	authority, err := link.NewIngressHelperAuthority(leaf)
	if err != nil {
		return err
	}
	if err := slot.helper.RotateGateway(ctx, "stage", leaf, r.Until); err != nil {
		return err
	}
	if err := awaitIngress(ctx, func(probe context.Context) error {
		h.mu.Lock()
		err := h.trial.WriteAppTarget(v, "candidate", slot.endpoint.HTTPBackend("", ""), slot.until, r.Next)
		h.mu.Unlock()
		if err != nil {
			return err
		}
		return proof(probe, "candidate", r.Next)
	}); err != nil {
		return err
	}
	if err := h.trial.CommitGatewayRotation(ctx, v); err != nil {
		return err
	}
	v, err = h.trial.View(ctx)
	if err != nil {
		return err
	}
	h.mu.Lock()
	slot.credential = r.Next
	err = h.writeTarget("active", slot)
	h.mu.Unlock()
	if err != nil {
		return err
	}
	if err := awaitIngress(ctx, func(probe context.Context) error { return proof(probe, "active", r.Next) }); err != nil {
		return err
	}
	// The client can finish TLS just before the helper receives its final handshake message.
	timer := time.NewTimer(link.IngressGatewayHandshakeLimit)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}
	if err := slot.helper.RotateGateway(ctx, "finalize", leaf, r.Until); err != nil {
		return err
	}
	h.authority, h.credential = authority, r.Next
	if err := proof(ctx, "active", r.Next); err != nil {
		return err
	}
	return h.trial.FinishGatewayRotation(ctx, v)
}

func (h *fixedIngressHandoff) recoverGatewayRotation(ctx context.Context) error {
	h.mu.Lock()
	old := h.active
	h.active = nil
	err := h.trial.CloseAppTarget(h.view)
	h.mu.Unlock()
	if old != nil {
		if retireErr := h.retireSlot(ctx, old); retireErr != nil {
			return errors.Join(err, retireErr)
		}
	}
	if err != nil {
		return err
	}
	v, err := h.trial.View(ctx)
	if err != nil || v.Rotation == nil {
		return err
	}
	if err := h.worker.ReapDetached(ctx, v.Plan.App.ImageID, v.Plan.App.Binding); err != nil {
		return err
	}
	leaf, _, _, err := ingressAppCredential(v.Plan.App.GatewayCert)
	if err != nil {
		return err
	}
	authority, err := link.NewIngressHelperAuthority(leaf)
	if err != nil {
		return err
	}
	h.authority, h.credential = authority, v.Plan.App.GatewayCert
	return h.trial.FinishGatewayRotation(ctx, v)
}

func (h *fixedIngressHandoff) reopenExpiredSlot() error {
	lock, err := h.trial.LockOperator()
	if err != nil {
		return nil
	}
	defer lock.Close()
	ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
	defer cancel()
	v, err := h.trial.View(ctx)
	if err != nil || v.Epoch != h.view.Epoch || v.Plan.App == nil || v.Phase != traefik.InstalledIngressConfirmed || v.Released || v.Draining || v.Handoff != "" || v.Deploy != nil {
		return err
	}
	h.mu.Lock()
	old := h.active
	h.mu.Unlock()
	if old != nil {
		if _, _, live := old.helper.LeaseEndpoint(); live {
			return nil
		}
	}
	b := v.Plan.App.Binding
	_, manager, err := verifySingleIngressManager(ctx, h.api)
	if err != nil || manager != b.NodeID {
		return errors.New("cannot restore helper on an unverified manager")
	}
	got, err := h.worker.InspectTask(ctx, b.OrgID, b.AppID, b.Network, b.TaskID)
	if err != nil || got != b {
		return errors.New("cannot restore a changed ingress task")
	}
	if err := h.prep.AuthorizeReplica(ctx, b); err != nil {
		return err
	}
	if err := h.trial.CloseAppTarget(v); err != nil {
		return err
	}
	if old != nil {
		if err := h.retireSlot(ctx, old); err != nil {
			return err
		}
		h.mu.Lock()
		h.active = nil
		h.mu.Unlock()
	}
	if err := h.worker.ReapDetached(ctx, v.Plan.App.ImageID, b); err != nil {
		return err
	}
	slot, err := h.openSlot(ctx, b)
	if err != nil {
		return err
	}
	if err = h.selectTarget("candidate", slot); err == nil {
		err = h.trial.WitnessAppHandoff(ctx, v, h.publisher, "candidate:"+slot.endpoint.ServerName)
	}
	if err == nil {
		err = h.selectTarget("active", slot)
	}
	if err != nil {
		cleanup, stop := context.WithTimeout(h.ctx, 3*time.Second)
		defer stop()
		return errors.Join(err, h.retireSlot(cleanup, slot))
	}
	return nil
}

func (h *fixedIngressHandoff) close() {
	h.mu.Lock()
	h.closing = true
	h.mu.Unlock()
	h.jobs.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for slot := range maps.Clone(h.slots) {
		if err := h.retireSlot(ctx, slot); err != nil {
			slog.Error("fixed ingress helper retirement unconfirmed", "task", slot.binding.TaskID, "err", err)
		}
	}
}

func (h *fixedIngressHandoff) steadyHelper() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ctx.Err() == nil && h.active != nil && time.Until(h.active.until) > 2*time.Second
}

func (h *fixedIngressHandoff) enqueue(ctx context.Context, app db.Application, tag string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	lock, err := h.trial.LockOperator()
	if err != nil {
		return 0, api.Conflict("the installed ingress gateway is busy")
	}
	var accepted bool
	defer func() {
		if !accepted {
			_ = lock.Close()
		}
	}()
	view, err := h.trial.View(ctx)
	if err != nil || view.Epoch != h.view.Epoch || view.Plan.App == nil || view.Phase != traefik.InstalledIngressConfirmed || view.Draining || view.Handoff != "" {
		return 0, api.Conflict("Deploy requires a settled, confirmed installed ingress route")
	}
	if _, _, err := h.trial.ObserveApp(ctx, view.Epoch, view.Plan.App.Address, view.Plan.Host, h.publisher, h.steadyHelper); err != nil {
		return 0, api.Conflict("Deploy requires a live confirmation of the installed ingress gateway")
	}
	b := view.Plan.App.Binding
	if app.ID != b.AppID || app.SourceType != "image" || app.Image == "" || tag == "" || tag == app.Tag {
		return 0, api.Invalid("fixed ingress Deploy requires an explicit, different local tag of the selected image application")
	}
	if strings.TrimSpace(app.PredeployCommand) != "" {
		return 0, api.Invalid("fixed ingress Deploy does not support a pre-deploy command")
	}
	if err := h.prep.AuthorizeReplica(ctx, b); err != nil {
		return 0, api.Conflict("the installed ingress route no longer owns the application grant")
	}
	svc, _, err := h.api.ServiceInspectWithRaw(ctx, b.ServiceID, swarm.ServiceInspectOptions{})
	if err != nil || svc.ID != b.ServiceID || svc.Spec.Name != docker.ServiceName(app.ID) ||
		(svc.UpdateStatus != nil && !docker.UpdateSettled(string(svc.UpdateStatus.State))) {
		return 0, api.Conflict("fixed ingress Deploy requires its settled canonical service")
	}
	volumeName, err := fixedIngressDeployVolume(ctx, svc.Spec, view.Plan.ACME, b, h.api.NetworkInspect)
	if err != nil {
		return 0, err
	}
	bindings, err := h.worker.IngressServiceReplicas(ctx, b.OrgID, b.AppID, b.Network, b.ServiceID)
	if err != nil || len(bindings) != 1 || bindings[0] != b {
		return 0, api.Conflict("the installed ingress application task changed")
	}
	task, _, err := h.api.TaskInspectWithRaw(ctx, b.TaskID)
	if err != nil || task.ID != b.TaskID || task.ServiceID != svc.ID || task.Spec.ContainerSpec == nil ||
		!slices.Equal(task.Spec.ContainerSpec.Env, svc.Spec.TaskTemplate.ContainerSpec.Env) {
		return 0, api.Conflict("the installed ingress task's applied environment does not match the service")
	}
	// Swarm evaluates template actions in the replacement task's context.
	if slices.ContainsFunc(task.Spec.ContainerSpec.Env, func(entry string) bool { return strings.Contains(entry, "{{") }) {
		return 0, api.Conflict("fixed ingress Deploy cannot preserve templated environment entries")
	}
	ref := app.Image + ":" + tag
	im, err := h.api.ImageInspect(ctx, ref)
	if err != nil || !docker.IsImmutableImage(im.ID) || im.Os != "linux" || im.Architecture != runtime.GOARCH || im.Config == nil ||
		!fixedIngressImageVolumes(im.Config.Volumes, volumeName != "") {
		return 0, api.Invalid("fixed ingress Deploy requires a preloaded native image with exactly the supported declared volumes")
	}
	j := traefik.InstalledIngressDeploy{Name: "krill-standby-" + strings.ToLower(rand.Text()), Phase: handoffPlanned,
		Repository: app.Image, OldTag: app.Tag, Tag: tag, Image: im.ID, Version: svc.Version.Index}
	if volumeName != "" {
		j.VolumeName = volumeName
		if err := h.verifySerialTaskNetworks(ctx, b, svc.Spec); err != nil {
			return 0, api.Conflict("the named volume writer's network attachments are unverified")
		}
		if err := h.acceptSerialVolume(ctx, b, task.Spec.ContainerSpec.Env, &j); err != nil {
			return 0, api.Conflict("fixed ingress could not prove exclusive ownership of the named /data volume and compatible image layout")
		}
	} else {
		if !h.fixedManagerPlacement(ctx, svc.Spec, b) {
			return 0, api.Conflict("mount-free fixed ingress Deploy requires placement only on the verified manager")
		}
		old, err := h.api.ContainerInspect(ctx, b.ContainerID)
		if err != nil || old.ContainerJSONBase == nil || old.ID != b.ContainerID || old.State == nil || !old.State.Running || old.State.Paused ||
			len(old.Mounts) != 0 || !docker.IsImmutableImage(old.Image) {
			return 0, api.Conflict("fixed ingress could not verify a mount-free predecessor")
		}
		j.OldImage = old.Image
	}
	h.mu.Lock()
	old := h.active
	if h.closing || old == nil || old.binding != b || time.Until(old.until) < time.Second {
		h.mu.Unlock()
		return 0, api.Conflict("the current ingress replica is not ready")
	}
	h.jobs.Add(1)
	h.mu.Unlock()
	journalAttempted := false
	savePlan := func() error {
		var err error
		journalAttempted, err = h.trial.BeginAppHandoff(ctx, view, j, h.publisher, h.steadyHelper)
		if err != nil && !journalAttempted {
			return api.Conflict("Deploy requires a live confirmation of the installed ingress gateway")
		}
		return err
	}
	err = withFixedDeployFence(ctx, h.pool, app.ID, func(tx pgx.Tx) error {
		q := db.New(tx)
		current, err := q.GetApplication(ctx, app.ID)
		if err != nil {
			return err
		}
		if current.Image != app.Image || current.Tag != app.Tag || current.SourceType != "image" {
			return api.Conflict("the selected application changed before Deploy")
		}
		if strings.TrimSpace(current.PredeployCommand) != "" {
			return api.Invalid("fixed ingress Deploy does not support a pre-deploy command")
		}
		row, err := q.CreateDeployment(ctx, db.CreateDeploymentParams{ApplicationID: app.ID, Trigger: deploy.TriggerManual})
		if err != nil {
			return err
		}
		prepare, err := h.prep.PrepareInTransaction(ctx, tx)
		if err != nil {
			return err
		}
		j.ID = row.ID
		if j.VolumeName != "" {
			if err := h.sealSerialSpecs(ctx, view, svc.Spec, &j, prepare); err != nil {
				return err
			}
			return savePlan()
		}
		next, standby, err := h.replacementSpecs(ctx, b, svc.Spec, j, prepare)
		if err != nil {
			return err
		}
		for dst, spec := range map[*[32]byte]swarm.ServiceSpec{&j.Before: svc.Spec, &j.After: next, &j.StandbySpec: standby} {
			if *dst, err = view.AppSpecSeal(spec); err != nil {
				return err
			}
		}
		return savePlan()
	})
	if err != nil {
		var state string
		if journalAttempted {
			resolve, cancel := context.WithTimeout(h.ctx, 5*time.Second)
			defer cancel()
			err = withFixedDeployFence(resolve, h.pool, app.ID, func(tx pgx.Tx) error {
				live, err := h.trial.View(resolve)
				if err != nil || live.Epoch != view.Epoch || live.Deploy == nil || *live.Deploy != j {
					return errors.New("installed ingress deployment journal was not verified")
				}
				state, err = fixedDeployState(resolve, db.New(tx), app.ID, j)
				if err == nil && state == "unaccepted" {
					return h.trial.FinishAppHandoff(resolve, live, j, b)
				}
				return err
			})
		}
		if err != nil || state != "running" {
			h.jobs.Done()
			var refusal *api.Error
			if !journalAttempted && errors.As(err, &refusal) {
				return 0, refusal
			}
			if journalAttempted && err != nil {
				slog.Error("fixed ingress deploy acceptance outcome unverified", "deployment", j.ID, "err", err)
			}
			return 0, errors.New("fixed ingress deploy acceptance could not be confirmed")
		}
	}
	accepted = true
	go func() {
		defer h.jobs.Done()
		defer lock.Close()
		h.runDeploy(view, j, old)
	}()
	return j.ID, nil
}

func (h *fixedIngressHandoff) fixedManagerPlacement(ctx context.Context, spec swarm.ServiceSpec, b docker.IngressTask) bool {
	if spec.TaskTemplate.Placement == nil {
		return false
	}
	constraints := spec.TaskTemplate.Placement.Constraints
	if slices.Contains(constraints, "node.id=="+b.NodeID) {
		return true
	}
	label := fmt.Sprintf("krill.place.%d", b.AppID)
	if !slices.Contains(constraints, "node.labels."+label+"==1") {
		return false
	}
	nodes, err := h.api.NodeList(ctx, swarm.NodeListOptions{})
	if err != nil {
		return false
	}
	found := false
	for _, node := range nodes {
		if node.Spec.Labels[label] == "1" {
			if node.ID != b.NodeID {
				return false
			}
			found = true
		}
	}
	return found
}

func fixedIngressDeployVolume(ctx context.Context, spec swarm.ServiceSpec, acme *traefik.InstalledIngressACME, b docker.IngressTask, inspect ingressNetworkInspect) (string, error) {
	if fixedStartFirst(spec) {
		return "", nil
	}
	volumeName := singleIngressVolume(spec)
	if volumeName == "" || acme == nil {
		return "", api.Conflict("fixed ingress Deploy requires a mount-free StartFirst task or a single named /data volume in an ACME-backed trial")
	}
	if _, err := serialIngressNetworks(ctx, spec, b, inspect); err != nil {
		return "", api.Conflict("named volume Deploy requires the verified organization overlay and optionally this application's Link egress overlay")
	}
	return volumeName, nil
}

type ingressNetworkInspect func(context.Context, string, network.InspectOptions) (network.Inspect, error)

func serialIngressNetworks(ctx context.Context, spec swarm.ServiceSpec, b docker.IngressTask, inspect ingressNetworkInspect) (map[string]string, error) {
	unknown := errors.New("named volume network attachments are unverified")
	attachments := spec.TaskTemplate.Networks
	if b.AppID <= 0 || b.OrgID <= 0 || b.NetworkID == "" || b.Network != orgnet.Name(b.OrgID) ||
		len(attachments) < 1 || len(attachments) > 2 || len(spec.Networks) != 0 {
		return nil, unknown
	}
	ids := make(map[string]string, len(attachments))
	for _, attachment := range attachments {
		if attachment.Target == "" || len(attachment.Aliases) != 0 || len(attachment.DriverOpts) != 0 {
			return nil, unknown
		}
		nw, err := inspect(ctx, attachment.Target, network.InspectOptions{})
		if err != nil || nw.ID != attachment.Target || nw.Driver != "overlay" || nw.Scope != "swarm" || ids[nw.Name] != "" {
			return nil, unknown
		}
		if nw.Name != b.Network && nw.Name != link.EgressNetwork(b.AppID) {
			return nil, unknown
		}
		ids[nw.Name] = nw.ID
	}
	if ids[b.Network] != b.NetworkID {
		return nil, unknown
	}
	return ids, nil
}

func fixedStartFirst(spec swarm.ServiceSpec) bool {
	replicated, task := spec.Mode.Replicated, spec.TaskTemplate
	if spec.UpdateConfig == nil || spec.UpdateConfig.Order != swarm.UpdateOrderStartFirst || replicated == nil || replicated.Replicas == nil ||
		*replicated.Replicas != 1 || len(task.Networks) != 1 || (spec.EndpointSpec != nil && len(spec.EndpointSpec.Ports) != 0) || task.ContainerSpec == nil {
		return false
	}
	c := task.ContainerSpec
	return len(c.Mounts) == 0 && len(c.Secrets) == 0 && len(c.Configs) == 0
}

func fixedIngressImageVolumes(volumes map[string]struct{}, stateful bool) bool {
	if !stateful {
		return len(volumes) == 0
	}
	_, data := volumes["/data"]
	return data && len(volumes) == 1
}

func singleIngressVolume(spec swarm.ServiceSpec) string {
	task := spec.TaskTemplate
	replicas, c := spec.Mode.Replicated, task.ContainerSpec
	if replicas == nil || replicas.Replicas == nil || *replicas.Replicas != 1 ||
		c == nil || len(c.Mounts) != 1 || len(c.Secrets) != 0 || len(c.Configs) != 0 ||
		(spec.EndpointSpec != nil && len(spec.EndpointSpec.Ports) != 0) {
		return ""
	}
	m := c.Mounts[0]
	if m.Type != mount.TypeVolume || m.Target != "/data" || m.Source == "" || m.ReadOnly || m.Consistency != "" ||
		m.BindOptions != nil || m.ImageOptions != nil || m.TmpfsOptions != nil || m.ClusterOptions != nil ||
		(m.VolumeOptions != nil && (m.VolumeOptions.Subpath != "" || m.VolumeOptions.DriverConfig != nil || len(m.VolumeOptions.Labels) != 0)) {
		return ""
	}
	return m.Source
}

func (h *fixedIngressHandoff) verifySerialTaskNetworks(ctx context.Context, b docker.IngressTask, spec swarm.ServiceSpec) error {
	ids, err := serialIngressNetworks(ctx, spec, b, h.api.NetworkInspect)
	if err != nil {
		return err
	}
	unknown := errors.New("named volume writer's network attachments are unverified")
	task, _, err := h.api.TaskInspectWithRaw(ctx, b.TaskID)
	if err != nil || task.ID != b.TaskID || task.ServiceID != b.ServiceID || task.NodeID != b.NodeID ||
		task.Status.ContainerStatus == nil || task.Status.ContainerStatus.ContainerID != b.ContainerID ||
		!slices.EqualFunc(task.Spec.Networks, spec.TaskTemplate.Networks, func(a, b swarm.NetworkAttachmentConfig) bool {
			return a.Target == b.Target && slices.Equal(a.Aliases, b.Aliases) && maps.Equal(a.DriverOpts, b.DriverOpts)
		}) || len(task.NetworksAttachments) != len(ids) {
		return unknown
	}
	box, err := h.api.ContainerInspect(ctx, b.ContainerID)
	if err != nil || box.ContainerJSONBase == nil || box.ID != b.ContainerID || box.NetworkSettings == nil || len(box.NetworkSettings.Networks) != len(ids) {
		return unknown
	}
	for _, attachment := range task.NetworksAttachments {
		name := attachment.Network.Spec.Name
		ep := box.NetworkSettings.Networks[name]
		if ids[name] == "" || ids[name] != attachment.Network.ID || ep == nil || ep.NetworkID != ids[name] {
			return unknown
		}
		delete(ids, name)
	}
	return nil
}

func (h *fixedIngressHandoff) acceptSerialVolume(ctx context.Context, b docker.IngressTask, env []string, j *traefik.InstalledIngressDeploy) error {
	vols, err := db.New(h.pool).ListVolumesByApplication(ctx, b.AppID)
	if err != nil || len(vols) != 1 || vols[0].MountPath != "/data" || docker.VolumeName(b.AppID, vols[0].Name) != j.VolumeName {
		return errors.New("named /data volume does not belong to the selected application")
	}
	for _, entry := range env {
		if strings.HasPrefix(entry, "DB_PATH=") && entry != "DB_PATH=/data/pacer.db" {
			return errors.New("unexpected SQLite path override")
		}
	}
	j.VolumeIdentity, err = h.ingressVolumeIdentity(ctx, j.VolumeName)
	if err != nil {
		return err
	}
	j.OldImage, err = h.checkIngressVolumeWriter(ctx, *j, b.ContainerID)
	if err != nil {
		return err
	}
	im, err := h.api.ImageInspect(ctx, j.OldImage)
	if err != nil || im.ID != j.OldImage || im.Config == nil || !fixedIngressImageVolumes(im.Config.Volumes, true) {
		return errors.New("previous immutable image is not available for rollback")
	}
	return nil
}

func (h *fixedIngressHandoff) ingressVolumeIdentity(ctx context.Context, name string) (string, error) {
	v, err := h.api.VolumeInspect(ctx, name)
	if err != nil || v.Name != name || v.Driver != "local" || v.Scope != "local" || len(v.Options) != 0 ||
		v.CreatedAt == "" || !filepath.IsAbs(v.Mountpoint) {
		return "", errors.New("expected a plain local named volume on the verified manager")
	}
	info, err := os.Lstat(v.Mountpoint)
	if err != nil || !info.IsDir() {
		return "", errors.New("named volume mountpoint is not a local directory")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", errors.New("named volume filesystem identity is unavailable")
	}
	return fmt.Sprintf("%s|%s|%d:%d", v.CreatedAt, v.Mountpoint, st.Dev, st.Ino), nil
}

func (h *fixedIngressHandoff) checkIngressVolumeWriter(ctx context.Context, j traefik.InstalledIngressDeploy, expected string) (string, error) {
	identity, err := h.ingressVolumeIdentity(ctx, j.VolumeName)
	if err != nil || identity != j.VolumeIdentity {
		return "", errors.New("named volume identity changed")
	}
	boxes, err := h.api.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(filters.Arg("volume", j.VolumeName))})
	if err != nil {
		return "", err
	}
	var image string
	for _, box := range boxes {
		if box.State == "exited" || box.State == "dead" {
			continue
		}
		if box.ID != expected || box.State != "running" || image != "" {
			return "", errors.New("a different or unverified task can still access the named volume")
		}
		c, err := h.api.ContainerInspect(ctx, box.ID)
		if err != nil || c.ID != expected || c.State == nil || !c.State.Running || c.State.Paused || !docker.IsImmutableImage(c.Image) ||
			len(c.Mounts) != 1 || c.Mounts[0].Type != mount.TypeVolume || c.Mounts[0].Name != j.VolumeName || !c.Mounts[0].RW || c.Mounts[0].Destination != "/data" {
			return "", errors.New("live task does not have the exact writable /data volume")
		}
		image = c.Image
	}
	if expected != "" && image == "" {
		return "", errors.New("expected sole named volume writer is missing")
	}
	return image, nil
}

const (
	handoffPlanned  = "planned-v1"
	handoffCreating = "creating"
	handoffWarming  = "warming"
	handoffPromote  = "promote"
	handoffApply    = "apply"
	handoffCleanup  = "cleanup"
	handoffRollback = "rollback-completed"
	handoffAbort    = "abort"
)

func (h *fixedIngressHandoff) replacementSpecs(ctx context.Context, b docker.IngressTask, next swarm.ServiceSpec, j traefik.InstalledIngressDeploy, prepare link.IngressTaskPreparation) (swarm.ServiceSpec, swarm.ServiceSpec, error) {
	if prepare == nil {
		var err error
		prepare, err = h.prep.Prepare(ctx)
		if err != nil {
			return next, next, errors.New("cannot verify the ingress deploy scope")
		}
	}
	labels, err := prepare(ctx, b.OrgID, b.AppID, j.ID, int32(b.Port), docker.ServiceSpec{Image: j.Image, Network: b.Network})
	if err != nil || len(labels) == 0 {
		return next, next, errors.New("cannot sign the replacement revision")
	}
	c := *next.TaskTemplate.ContainerSpec
	c.Image = j.Image
	c.Labels = maps.Clone(c.Labels)
	maps.Copy(c.Labels, labels)
	next.TaskTemplate.ContainerSpec = &c
	if j.VolumeName == "" {
		next.TaskTemplate.Placement = pinIngressManager(next.TaskTemplate.Placement, b.NodeID)
	}
	standby := next
	standby.Annotations = swarm.Annotations{Name: j.Name, Labels: map[string]string{ingressStandbyLabel: j.Name}}
	return next, standby, nil
}

const (
	serialStopOld = traefik.InstalledSerialStopOld
	serialStart   = "volume-start"
	serialStopNew = traefik.InstalledSerialStopNew
	serialRestore = "volume-restore"
	serialDone    = "volume-done"
	serialAborted = "volume-aborted"
)

func pinIngressManager(p *swarm.Placement, node string) *swarm.Placement {
	placement := swarm.Placement{}
	if p != nil {
		placement = *p
	}
	pin := "node.id==" + node
	if !slices.Contains(placement.Constraints, pin) {
		placement.Constraints = append(slices.Clone(placement.Constraints), pin)
	}
	return &placement
}

func serialReplicas(s swarm.ServiceSpec, count uint64) swarm.ServiceSpec {
	s.Mode.Replicated = &swarm.ReplicatedService{Replicas: &count}
	return s
}

func (h *fixedIngressHandoff) serialImageSpec(ctx context.Context, v traefik.InstalledIngressView, source swarm.ServiceSpec, j traefik.InstalledIngressDeploy, image string, prepare link.IngressTaskPreparation) (swarm.ServiceSpec, error) {
	j.Image = image
	b := v.Plan.App.Binding
	next, _, err := h.replacementSpecs(ctx, b, source, j, prepare)
	if err != nil {
		return swarm.ServiceSpec{}, err
	}
	next = serialReplicas(next, 1)
	next.TaskTemplate.Placement = pinIngressManager(next.TaskTemplate.Placement, b.NodeID)
	// Only the journal can authorize a restart of the previous writer.
	update := swarm.UpdateConfig{Parallelism: 1, Order: swarm.UpdateOrderStopFirst, FailureAction: swarm.UpdateFailureActionPause}
	if next.UpdateConfig != nil {
		update.Monitor = next.UpdateConfig.Monitor
	}
	next.UpdateConfig = &update
	return next, nil
}

func (h *fixedIngressHandoff) sealSerialSpecs(ctx context.Context, v traefik.InstalledIngressView, before swarm.ServiceSpec, j *traefik.InstalledIngressDeploy, prepare link.IngressTaskPreparation) error {
	after, err := h.serialImageSpec(ctx, v, before, *j, j.Image, prepare)
	if err != nil {
		return err
	}
	restored, err := h.serialImageSpec(ctx, v, after, *j, j.OldImage, prepare)
	if err != nil {
		return err
	}
	for dst, spec := range map[*[32]byte]swarm.ServiceSpec{&j.Before: before, &j.After: after, &j.PausedBefore: serialReplicas(before, 0),
		&j.PausedAfter: serialReplicas(after, 0), &j.Restored: restored} {
		if *dst, err = v.AppSpecSeal(spec); err != nil {
			return err
		}
	}
	return nil
}

func (h *fixedIngressHandoff) serialService(ctx context.Context, v traefik.InstalledIngressView, j traefik.InstalledIngressDeploy) (swarm.Service, [32]byte, error) {
	b := v.Plan.App.Binding
	svc, _, err := h.api.ServiceInspectWithRaw(ctx, b.ServiceID, swarm.ServiceInspectOptions{})
	if err != nil || svc.ID != b.ServiceID || svc.Spec.Name != docker.ServiceName(b.AppID) {
		return svc, [32]byte{}, errors.Join(errors.New("named volume service is unverified"), err)
	}
	if _, err := serialIngressNetworks(ctx, svc.Spec, b, h.api.NetworkInspect); err != nil {
		return svc, [32]byte{}, err
	}
	seal, err := v.AppSpecSeal(svc.Spec)
	if err != nil {
		return svc, seal, err
	}
	var source, dest [32]byte
	switch j.Phase {
	case handoffPlanned:
		source, dest = j.Before, j.Before
	case serialStopOld:
		source, dest = j.Before, j.PausedBefore
	case serialStart:
		source, dest = j.PausedBefore, j.After
	case serialStopNew:
		source, dest = j.After, j.PausedAfter
	case serialRestore:
		source, dest = j.PausedAfter, j.Restored
	case serialDone:
		source, dest = j.After, j.After
	case serialAborted:
		source, dest = j.Restored, j.Restored
	default:
		return svc, seal, errors.New("unknown named volume deployment phase")
	}
	if (seal != source && seal != dest) || (j.Phase == handoffPlanned && svc.Version.Index != j.Version) ||
		(j.StepVersion != 0 && source != dest && (seal == source && svc.Version.Index != j.StepVersion || seal == dest && svc.Version.Index <= j.StepVersion)) {
		return svc, seal, errors.New("named volume service does not match its sealed transition")
	}
	return svc, seal, nil
}

func (h *fixedIngressHandoff) waitSerialWriters(ctx context.Context, v traefik.InstalledIngressView, j traefik.InstalledIngressDeploy, paused [32]byte) error {
	return awaitIngress(ctx, func(ctx context.Context) error {
		svc, seal, err := h.serialService(ctx, v, j)
		if err != nil || seal != paused {
			return errors.New("service is not at the recorded zero replica barrier")
		}
		tasks, err := h.api.TaskList(ctx, swarm.TaskListOptions{Filters: filters.NewArgs(filters.Arg("service", svc.ID))})
		if err != nil {
			return err
		}
		for _, task := range tasks {
			if task.ServiceID != svc.ID || task.DesiredState != swarm.TaskStateShutdown && task.DesiredState != swarm.TaskStateRemove {
				return errors.New("service may still schedule a named volume writer")
			}
			switch task.Status.State {
			case swarm.TaskStateComplete, swarm.TaskStateShutdown, swarm.TaskStateFailed, swarm.TaskStateRejected, swarm.TaskStateRemove:
			default:
				return errors.New("previous application task is not observed stopped")
			}
		}
		_, err = h.checkIngressVolumeWriter(ctx, j, "")
		return err
	})
}

func (h *fixedIngressHandoff) closeSerialRoute(ctx context.Context, v traefik.InstalledIngressView) error {
	h.mu.Lock()
	h.active = nil
	err := h.trial.CloseAppTarget(v)
	h.mu.Unlock()
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("fixed route directory is missing")
	}
	if err != nil {
		return err
	}
	return awaitIngress(ctx, func(ctx context.Context) error {
		probe, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		return h.trial.WitnessAppHandoff(probe, v, h.publisher, "drain-closed")
	})
}

func (h *fixedIngressHandoff) reconcileSerial(ctx context.Context, v traefik.InstalledIngressView, j *traefik.InstalledIngressDeploy, old *fixedIngressSlot) error {
	b := v.Plan.App.Binding
	var afterDrain context.CancelFunc
	defer func() {
		if afterDrain != nil {
			afterDrain()
		}
	}()
	waitDrain := func() error {
		// A previously accepted HTTP request may outlive the mutation budget.
		if err := h.closeSerialRoute(h.ctx, v); err != nil {
			return err
		}
		if ctx.Err() != nil {
			if afterDrain != nil {
				afterDrain()
			}
			ctx, afterDrain = context.WithTimeout(h.ctx, 115*time.Second)
		}
		return nil
	}
	state, err := h.recoverDeployState(ctx, b.AppID, *j)
	if err != nil {
		return err
	}
	checkpoint := func(change func(*traefik.InstalledIngressDeploy)) error {
		next := *j
		change(&next)
		if err := h.trial.SaveAppHandoff(ctx, v, j, next); err != nil {
			return err
		}
		*j = next
		return nil
	}
	move := func(phase string) error {
		svc, _, err := h.serialService(ctx, v, *j)
		if err != nil {
			return err
		}
		return checkpoint(func(next *traefik.InstalledIngressDeploy) { next.Phase, next.StepVersion = phase, svc.Version.Index })
	}
	apply := func(want [32]byte, image string) error {
		svc, seal, err := h.serialService(ctx, v, *j)
		if err != nil || seal == want {
			return err
		}
		next := serialReplicas(svc.Spec, 0)
		if image != "" {
			if err := h.waitSerialWriters(ctx, v, *j, seal); err != nil {
				return err
			}
			next, err = h.serialImageSpec(ctx, v, svc.Spec, *j, image, nil)
			if err != nil {
				return err
			}
		}
		if got, err := v.AppSpecSeal(next); err != nil || got != want {
			return errors.New("named volume update differs from the sealed spec")
		}
		_, updateErr := h.api.ServiceUpdate(ctx, svc.ID, svc.Version, next, swarm.ServiceUpdateOptions{})
		_, got, err := h.serialService(ctx, v, *j)
		if err != nil || got != want {
			return errors.Join(errors.New("named volume update outcome is unverified"), updateErr, err)
		}
		return nil
	}
	current, _, err := h.serialService(ctx, v, *j)
	if err != nil {
		return err
	}
	if state == "unaccepted" || j.Phase == handoffPlanned {
		if _, err := h.checkIngressVolumeWriter(ctx, *j, b.ContainerID); err != nil {
			return err
		}
		if err := h.verifySerialTaskNetworks(ctx, b, current.Spec); err != nil {
			return err
		}
	}
	if state == "unaccepted" {
		if old == nil {
			if err := h.worker.ReapDetached(ctx, v.Plan.App.ImageID, b); err != nil {
				return err
			}
			old, err = h.openSlot(ctx, b)
			if err != nil {
				return err
			}
			if err := h.selectTarget("active", old); err != nil {
				return err
			}
		}
		return h.trial.FinishAppHandoff(ctx, v, *j, b)
	}
	if old == nil {
		if err := awaitIngress(ctx, func(ctx context.Context) error {
			return h.worker.ReapDetached(ctx, v.Plan.App.ImageID, b, j.Canonical)
		}); err != nil {
			return err
		}
	}
	if j.Phase == handoffPlanned {
		if err := move(serialStopOld); err != nil {
			return err
		}
	}
	if j.Phase == serialStopOld {
		if err := waitDrain(); err != nil {
			return err
		}
		if old != nil {
			if err := h.retireSlot(ctx, old); err != nil {
				return err
			}
		}
		if err := apply(j.PausedBefore, ""); err != nil {
			return err
		}
		if err := h.waitSerialWriters(ctx, v, *j, j.PausedBefore); err != nil {
			return err
		}
		if err := move(serialStart); err != nil {
			return err
		}
	}
	var slot *fixedIngressSlot
	bind := func(got docker.IngressTask) error {
		return checkpoint(func(next *traefik.InstalledIngressDeploy) { next.Canonical = got })
	}
	if j.Phase == serialStart {
		if err := apply(j.After, j.Image); err != nil {
			return err
		}
		slot, err = h.prepareSlot(ctx, v, j, b.ServiceID, &j.Canonical, bind)
		if err == nil {
			if err := move(serialDone); err != nil {
				return err
			}
		} else {
			if ctx.Err() != nil {
				return err
			}
			if err := move(serialStopNew); err != nil {
				return err
			}
		}
	}
	if j.Phase == serialStopNew {
		if err := waitDrain(); err != nil {
			return err
		}
		if slot != nil {
			if err := h.retireSlot(ctx, slot); err != nil {
				return err
			}
			slot = nil
		}
		if err := apply(j.PausedAfter, ""); err != nil {
			return err
		}
		if err := h.waitSerialWriters(ctx, v, *j, j.PausedAfter); err != nil {
			return err
		}
		svc, _, err := h.serialService(ctx, v, *j)
		if err != nil {
			return err
		}
		if err := checkpoint(func(next *traefik.InstalledIngressDeploy) {
			next.Canonical, next.Phase, next.StepVersion = docker.IngressTask{}, serialRestore, svc.Version.Index
		}); err != nil {
			return err
		}
	}
	if j.Phase == serialRestore {
		if err := apply(j.Restored, j.OldImage); err != nil {
			return err
		}
		slot, err = h.prepareSlot(ctx, v, j, b.ServiceID, &j.Canonical, bind)
		if err != nil {
			return err
		}
		if err := move(serialAborted); err != nil {
			return err
		}
	}
	if j.Phase != serialDone && j.Phase != serialAborted || j.Canonical.TaskID == "" {
		return errors.New("named volume deployment has no proven final task")
	}
	if slot == nil {
		slot, err = h.prepareSlot(ctx, v, j, b.ServiceID, &j.Canonical, nil)
		if err != nil {
			return err
		}
	}
	if err := h.selectTarget("active", slot); err != nil {
		return err
	}
	if err := h.finishDeploy(ctx, b, j.Canonical, *j); err != nil {
		return err
	}
	return h.trial.FinishAppHandoff(ctx, v, *j, j.Canonical)
}

func (h *fixedIngressHandoff) runDeploy(v traefik.InstalledIngressView, j traefik.InstalledIngressDeploy, old *fixedIngressSlot) {
	ctx, cancel := context.WithTimeout(h.ctx, 115*time.Second)
	defer cancel()
	var err error
	if j.VolumeName != "" {
		err = h.reconcileSerial(ctx, v, &j, old)
	} else {
		err = h.reconcileDeploy(ctx, v, &j, old)
	}
	if err != nil && h.ctx.Err() == nil {
		slog.Error("fixed ingress deploy unresolved; gateway ownership retained", "deployment", j.ID, "phase", j.Phase, "err", err)
	}
}

func (h *fixedIngressHandoff) reconcileDeploy(ctx context.Context, v traefik.InstalledIngressView, j *traefik.InstalledIngressDeploy, old *fixedIngressSlot) error {
	b := v.Plan.App.Binding
	state, err := h.recoverDeployState(ctx, b.AppID, *j)
	if err != nil {
		return err
	}
	if _, err := h.inspectHandoff(ctx, v, *j); err != nil {
		return err
	}
	if old == nil {
		if err := awaitIngress(ctx, func(ctx context.Context) error {
			return h.worker.ReapDetached(ctx, v.Plan.App.ImageID, b, j.Standby, j.Canonical)
		}); err != nil {
			return err
		}
	}
	checkpoint := func(change func(*traefik.InstalledIngressDeploy)) error {
		next := *j
		change(&next)
		if err := h.trial.SaveAppHandoff(ctx, v, j, next); err != nil {
			return err
		}
		*j = next
		return nil
	}
	phase := func(s string) error { return checkpoint(func(next *traefik.InstalledIngressDeploy) { next.Phase = s }) }
	if old == nil && (j.Phase == handoffPlanned || j.Phase == handoffCreating || j.Phase == handoffWarming || j.Phase == handoffAbort) {
		old, err = h.prepareSlot(ctx, v, j, b.ServiceID, &b, nil)
		if err != nil {
			return err
		}
		if err := h.selectTarget("active", old); err != nil {
			return err
		}
	}
	if state == "unaccepted" {
		return h.trial.FinishAppHandoff(ctx, v, *j, b)
	}
	if j.Phase == handoffPlanned {
		obs, err := h.inspectHandoff(ctx, v, *j)
		if err != nil {
			return err
		}
		_, standby, err := h.replacementSpecs(ctx, b, obs.canonical.Spec, *j, nil)
		if err != nil {
			return err
		}
		if err := phase(handoffCreating); err != nil {
			return err
		}
		// The same observation path handles both a successful response and a lost one.
		created, _ := h.api.ServiceCreate(ctx, standby, swarm.ServiceCreateOptions{})
		obs, err = h.inspectHandoff(ctx, v, *j)
		if err != nil || obs.standby.ID == "" || (created.ID != "" && obs.standby.ID != created.ID) {
			return errors.New("standby creation outcome is unverified")
		}
	}
	if j.Phase == handoffCreating {
		obs, err := h.inspectHandoff(ctx, v, *j)
		if err != nil || obs.standby.ID == "" {
			return errors.New("standby creation outcome is unverified")
		}
		if err := checkpoint(func(next *traefik.InstalledIngressDeploy) {
			next.StandbyID, next.Phase = obs.standby.ID, handoffWarming
		}); err != nil {
			return err
		}
	}
	var warm, current *fixedIngressSlot
	if j.Phase == handoffWarming || j.Phase == handoffPromote || j.Phase == handoffApply {
		h.worker.RegisterStandby(b.AppID, j.StandbyID)
		warm, err = h.prepareSlot(ctx, v, j, j.StandbyID, &j.Standby, func(got docker.IngressTask) error {
			return checkpoint(func(next *traefik.InstalledIngressDeploy) { next.Standby = got })
		})
		if err != nil {
			if j.Phase != handoffWarming || ctx.Err() != nil || old == nil {
				return err
			}
			if err := phase(handoffAbort); err != nil {
				return err
			}
		} else {
			if j.Phase == handoffWarming {
				if err := phase(handoffPromote); err != nil {
					return err
				}
			}
			if err := h.selectTarget("active", warm); err != nil {
				return err
			}
			if j.Phase == handoffPromote {
				if old != nil {
					if err := h.drain(ctx, old); err != nil {
						return err
					}
				}
				if err := phase(handoffApply); err != nil {
					return err
				}
			}
		}
	}
	if j.Phase == handoffApply {
		obs, err := h.inspectHandoff(ctx, v, *j)
		if err != nil {
			return err
		}
		if !obs.applied && !obs.rollingBack {
			source, err := h.worker.IngressServiceReplicas(ctx, b.OrgID, b.AppID, b.Network, b.ServiceID)
			if err != nil || len(source) != 1 || source[0] != b {
				return errors.New("canonical source task changed before apply")
			}
			next, _, err := h.replacementSpecs(ctx, b, obs.canonical.Spec, *j, nil)
			if err != nil {
				return err
			}
			seal, err := v.AppSpecSeal(next)
			if err != nil || seal != j.After {
				return errors.New("canonical replacement does not match the recorded intent")
			}
			_, _ = h.api.ServiceUpdate(ctx, b.ServiceID, obs.canonical.Version, next, swarm.ServiceUpdateOptions{})
			obs, err = h.inspectHandoff(ctx, v, *j)
			if err != nil || (!obs.applied && !obs.rollingBack) {
				return errors.New("canonical update outcome is unverified; proven standby retained")
			}
		}
		if !obs.rollingBack {
			current, err = h.prepareSlot(ctx, v, j, b.ServiceID, &j.Canonical, func(got docker.IngressTask) error {
				return checkpoint(func(next *traefik.InstalledIngressDeploy) { next.Canonical = got })
			})
		}
		if err != nil || obs.rollingBack {
			if verify := awaitIngress(ctx, func(ctx context.Context) error {
				live, err := h.inspectHandoff(ctx, v, *j)
				if err != nil || !live.rollingBack || live.canonical.UpdateStatus.State != swarm.UpdateStateRollbackCompleted {
					return errors.New("canonical service did not prove a completed rollback")
				}
				return nil
			}); verify != nil {
				return errors.Join(err, verify)
			}
			if current != nil {
				if err := h.retireSlot(ctx, current); err != nil {
					return err
				}
				current = nil
			}
			if err := checkpoint(func(next *traefik.InstalledIngressDeploy) {
				next.Phase, next.Canonical = handoffRollback, docker.IngressTask{}
			}); err != nil {
				return err
			}
		} else if err := phase(handoffCleanup); err != nil {
			return err
		}
	}
	if j.Phase == handoffCleanup || j.Phase == handoffRollback {
		if current == nil {
			current, err = h.prepareSlot(ctx, v, j, b.ServiceID, &j.Canonical, func(got docker.IngressTask) error {
				return checkpoint(func(next *traefik.InstalledIngressDeploy) { next.Canonical = got })
			})
			if err != nil {
				return err
			}
		}
		if err := h.selectTarget("active", current); err != nil {
			return err
		}
		if warm != nil {
			if err := h.drain(ctx, warm); err != nil {
				return err
			}
		}
	} else if j.Phase == handoffAbort {
		if warm != nil {
			if err := h.retireSlot(ctx, warm); err != nil {
				return err
			}
		}
	} else {
		return errors.New("unknown fixed ingress deploy phase")
	}
	if err := h.removeStandby(ctx, v, *j); err != nil {
		return err
	}
	final := b
	if j.Phase == handoffCleanup || j.Phase == handoffRollback {
		final = j.Canonical
	}
	if err := h.prep.AuthorizeReplica(ctx, final); err != nil {
		return errors.New("fixed ingress deploy lost its grant before completion")
	}
	live, err := h.worker.InspectTask(ctx, final.OrgID, final.AppID, final.Network, final.TaskID)
	if err != nil || live != final {
		return errors.New("final canonical task is unverified")
	}
	if err := h.finishDeploy(ctx, v.Plan.App.Binding, final, *j); err != nil {
		return err
	}
	return h.trial.FinishAppHandoff(ctx, v, *j, final)
}

type fixedHandoffObservation struct {
	canonical, standby   swarm.Service
	applied, rollingBack bool
}

func (h *fixedIngressHandoff) inspectHandoff(ctx context.Context, v traefik.InstalledIngressView, j traefik.InstalledIngressDeploy) (fixedHandoffObservation, error) {
	var out fixedHandoffObservation
	b := v.Plan.App.Binding
	if j.VolumeName != "" {
		svc, seal, err := h.serialService(ctx, v, j)
		return fixedHandoffObservation{canonical: svc, applied: seal == j.After}, err
	}
	unknown := errors.New("Swarm inventory does not match the sealed ingress deploy")
	switch j.Phase {
	case handoffPlanned, handoffCreating:
		if j.StandbyID != "" {
			return out, unknown
		}
	case handoffWarming, handoffPromote, handoffApply, handoffCleanup, handoffRollback, handoffAbort:
		if j.StandbyID == "" || j.StandbyID == b.ServiceID || j.StandbyID == v.Plan.Baseline.Service {
			return out, unknown
		}
	default:
		return out, unknown
	}
	if ((j.Phase == handoffPromote || j.Phase == handoffApply || j.Phase == handoffCleanup || j.Phase == handoffRollback) && j.Standby.TaskID == "") ||
		(j.Phase == handoffCleanup && j.Canonical.TaskID == "") ||
		(j.Standby.TaskID != "" && j.Standby.ServiceID != j.StandbyID) ||
		(j.Canonical.TaskID != "" && j.Canonical.ServiceID != b.ServiceID) {
		return out, unknown
	}
	services, err := h.api.ServiceList(ctx, swarm.ServiceListOptions{})
	if err != nil {
		return out, unknown
	}
	gateway := false
	for _, svc := range services {
		switch {
		case svc.ID == v.Plan.Baseline.Service:
			gateway = slices.ContainsFunc(svc.Spec.TaskTemplate.Networks, func(n swarm.NetworkAttachmentConfig) bool {
				return n.Target == b.NetworkID || n.Target == b.Network
			})
		case svc.ID == b.ServiceID:
			seal, err := v.AppSpecSeal(svc.Spec)
			if err != nil || !fixedStartFirst(svc.Spec) {
				return out, unknown
			}
			switch {
			case svc.Version.Index == j.Version && seal == j.Before && j.Phase != handoffCleanup && j.Phase != handoffRollback:
			case svc.Version.Index > j.Version && seal == j.Before && j.OldImage != "" && svc.UpdateStatus != nil &&
				(j.Phase == handoffApply || j.Phase == handoffRollback) &&
				(svc.UpdateStatus.State == swarm.UpdateStateRollbackCompleted || (j.Phase == handoffApply && svc.UpdateStatus.State == swarm.UpdateStateRollbackStarted)):
				out.rollingBack = true
			case svc.Version.Index > j.Version && seal == j.After && (j.Phase == handoffApply || j.Phase == handoffCleanup):
				out.applied = true
			default:
				return out, unknown
			}
			out.canonical = svc
		case svc.ID == j.StandbyID || (j.Phase == handoffCreating && svc.Spec.Labels[ingressStandbyLabel] == j.Name):
			seal, err := v.AppSpecSeal(svc.Spec)
			if err != nil || seal != j.StandbySpec || svc.Spec.Name != j.Name || svc.Spec.Labels[ingressStandbyLabel] != j.Name || out.standby.ID != "" {
				return out, unknown
			}
			out.standby = svc
		}
	}
	if !gateway || out.canonical.ID == "" || (j.StandbyID != "" && out.standby.ID == "" && j.Phase != handoffCleanup && j.Phase != handoffRollback && j.Phase != handoffAbort) {
		return out, unknown
	}
	return out, nil
}

func withFixedDeployFence(ctx context.Context, pool *pgxpool.Pool, appID int64, work func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('installed-ingress-deploy:' || $1::text, 0))`, strconv.FormatInt(appID, 10)); err != nil {
			return err
		}
		return work(tx)
	})
}

func (h *fixedIngressHandoff) recoverDeployState(ctx context.Context, appID int64, j traefik.InstalledIngressDeploy) (state string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err = withFixedDeployFence(ctx, h.pool, appID, func(tx pgx.Tx) error {
		var err error
		state, err = fixedDeployState(ctx, db.New(tx), appID, j)
		return err
	})
	return state, err
}

func fixedDeployState(ctx context.Context, q *db.Queries, appID int64, j traefik.InstalledIngressDeploy) (string, error) {
	unknown := errors.New("deployment or saved image does not match the sealed ingress deploy")
	app, err := q.GetApplication(ctx, appID)
	if err != nil || app.Image != j.Repository || app.SourceType != "image" {
		return "", unknown
	}
	d, err := q.GetDeployment(ctx, j.ID)
	if errors.Is(err, pgx.ErrNoRows) && j.Phase == handoffPlanned && app.Tag == j.OldTag {
		return "unaccepted", nil
	}
	if err != nil || d.ApplicationID != appID || d.Trigger != deploy.TriggerManual {
		return "", unknown
	}
	if d.Status == "running" && app.Tag == j.OldTag {
		return d.Status, nil
	}
	if d.ImageTag == j.Image && (j.Phase == handoffCleanup || j.Phase == serialDone) && d.Status == "done" && app.Tag == j.Tag {
		return d.Status, nil
	}
	if d.ImageTag == j.Repository+":"+j.Tag && (j.Phase == handoffAbort || j.Phase == handoffRollback || j.Phase == serialAborted) &&
		d.Status == "error" && app.Tag == j.OldTag {
		return d.Status, nil
	}
	return "", unknown
}

func (h *fixedIngressHandoff) finishDeploy(ctx context.Context, before, final docker.IngressTask, j traefik.InstalledIngressDeploy) error {
	appID := before.AppID
	err := pgx.BeginTxFunc(ctx, h.pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
		q := db.New(tx)
		state, err := fixedDeployState(ctx, q, appID, j)
		if err != nil || state != "running" {
			return err
		}
		if j.Phase == handoffAbort || j.Phase == handoffRollback || j.Phase == serialAborted {
			note := "candidate did not become ready through the guarded gateway before the readiness deadline"
			return q.FinishDeployment(ctx, db.FinishDeploymentParams{ID: j.ID, Status: "error", ImageTag: j.Repository + ":" + j.Tag, ErrorMessage: note, Log: note})
		}
		task, _, err := h.api.TaskInspectWithRaw(ctx, final.TaskID)
		if err != nil || task.ID != final.TaskID || task.ServiceID != final.ServiceID || task.NodeID != final.NodeID ||
			task.Status.State != swarm.TaskStateRunning || task.Status.ContainerStatus == nil || task.Status.ContainerStatus.ContainerID != final.ContainerID ||
			task.Spec.ContainerSpec == nil || task.Spec.ContainerSpec.Image != j.Image {
			return errors.New("the replacement task changed before recording its release")
		}
		var predecessorID int64
		if h.prep.OwnsRevision(before) {
			number, _, _ := strings.Cut(before.Revision, "-")
			predecessorID, _ = strconv.ParseInt(number, 10, 64)
		}
		if err := q.UpdateApplicationImage(ctx, db.UpdateApplicationImageParams{ID: appID, Image: j.Repository, Tag: j.Tag}); err != nil {
			return err
		}
		return deploy.NewDBStore(q).FinishIngressImage(ctx, j.ID, appID, j.Repository, j.Tag, j.Image, predecessorID, j.OldImage, before.Image, before.Port, task.Spec)
	})
	if err != nil {
		return errors.New("could not confirm the fixed ingress deploy result and image tag")
	}
	return nil
}

func (h *fixedIngressHandoff) matchesRestoredIngressReplica(ctx context.Context, before, got docker.IngressTask, imageID string) bool {
	if got.Image != before.Image || got.Revision != before.Revision {
		return false
	}
	box, err := h.api.ContainerInspect(ctx, got.ContainerID)
	return err == nil && box.ContainerJSONBase != nil && box.ID == got.ContainerID && box.State != nil &&
		box.State.Running && !box.State.Paused && box.Image == imageID && len(box.Mounts) == 0
}

func (h *fixedIngressHandoff) prepareSlot(ctx context.Context, v traefik.InstalledIngressView, j *traefik.InstalledIngressDeploy, serviceID string, exact *docker.IngressTask, bind func(docker.IngressTask) error) (*fixedIngressSlot, error) {
	ready, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	b := v.Plan.App.Binding
	var slot *fixedIngressSlot
	err := awaitIngress(ready, func(ctx context.Context) error {
		obs, err := h.inspectHandoff(ctx, v, *j)
		if err != nil {
			return err
		}
		if slot == nil {
			svc := obs.canonical
			if serviceID == obs.standby.ID {
				svc = obs.standby
			}
			restored := j.Phase == handoffRollback && serviceID == b.ServiceID && obs.rollingBack
			predecessor := serviceID == b.ServiceID && svc.Version.Index == j.Version && *exact == b
			if svc.ID != serviceID || (svc.UpdateStatus != nil && svc.UpdateStatus.State != swarm.UpdateStateCompleted &&
				(!(restored || predecessor) || svc.UpdateStatus.State != swarm.UpdateStateRollbackCompleted)) {
				return errors.New("replacement service has not settled")
			}
			bindings, err := h.worker.IngressServiceReplicas(ctx, b.OrgID, b.AppID, b.Network, serviceID)
			if err != nil || len(bindings) != 1 {
				return errors.New("replacement task is not an attested running replica")
			}
			got := bindings[0]
			if got.NodeID != b.NodeID || got.NetworkID != b.NetworkID || got.Port != b.Port ||
				(exact.TaskID != "" && got != *exact) || ((serviceID != b.ServiceID || obs.applied) &&
				(got.Image != j.Image || !strings.HasPrefix(got.Revision, strconv.FormatInt(j.ID, 10)+"-"))) {
				return errors.New("running ingress task does not match the sealed deploy")
			}
			if restored && !h.matchesRestoredIngressReplica(ctx, b, got, j.OldImage) {
				return errors.New("restored ingress replica does not match the immutable predecessor")
			}
			if j.VolumeName != "" {
				if err := h.verifySerialTaskNetworks(ctx, got, svc.Spec); err != nil {
					return err
				}
			}
			if err := h.prep.AuthorizeReplica(ctx, got); err != nil {
				return errors.New("ingress task grant is no longer valid")
			}
			if exact.TaskID == "" {
				if bind == nil {
					return errors.New("no recorded ingress task identity")
				}
				if err := bind(got); err != nil {
					return err
				}
			}
			boxes, err := h.api.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(filters.Arg("label", "krill.ingress.helper.task="+got.TaskID))})
			if err != nil || len(boxes) != 0 {
				return errors.New("replacement helper cleanup has not been verified")
			}
			attempt, stop := context.WithTimeout(ctx, 3*time.Second)
			slot, err = h.openSlot(attempt, got)
			stop()
			if err != nil {
				return err
			}
		}
		if j.VolumeName != "" {
			want := j.Image
			if j.Phase == serialRestore || j.Phase == serialAborted {
				want = j.OldImage
			}
			image, err := h.checkIngressVolumeWriter(ctx, *j, slot.binding.ContainerID)
			if err != nil || image != want {
				return errors.New("ready task is not the only expected named volume writer")
			}
		}
		if err := h.selectTarget("candidate", slot); err != nil {
			return err
		}
		probe, stop := context.WithTimeout(ctx, time.Second)
		defer stop()
		return h.trial.WitnessAppHandoff(probe, v, h.publisher, "candidate:"+slot.endpoint.ServerName)
	})
	if err != nil {
		return slot, fmt.Errorf("candidate did not become ready through the guarded gateway: %w", err)
	}
	return slot, nil
}

func (h *fixedIngressHandoff) drain(ctx context.Context, slot *fixedIngressSlot) error {
	if err := awaitIngress(ctx, func(ctx context.Context) error {
		probe, stop := context.WithTimeout(ctx, time.Second)
		defer stop()
		return h.trial.WitnessAppHandoff(probe, h.view, h.publisher, "drain:"+slot.endpoint.ServerName)
	}); err != nil {
		return fmt.Errorf("old ingress replica did not prove request drain: %w", err)
	}
	return h.retireSlot(ctx, slot)
}

func (h *fixedIngressHandoff) removeStandby(ctx context.Context, v traefik.InstalledIngressView, j traefik.InstalledIngressDeploy) error {
	obs, err := h.inspectHandoff(ctx, v, j)
	if err != nil {
		return err
	}
	id := j.StandbyID
	if obs.standby.ID != "" {
		tasks, err := h.api.TaskList(ctx, swarm.TaskListOptions{Filters: filters.NewArgs(filters.Arg("service", id))})
		if err != nil {
			return errors.New("standby helper inventory is unverified")
		}
		for _, task := range tasks {
			helpers, err := h.api.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(filters.Arg("label", "krill.ingress.helper.task="+task.ID))})
			if err != nil || len(helpers) != 0 {
				return errors.New("standby helper quiescence is unverified")
			}
		}
		_ = h.api.ServiceRemove(ctx, id)
	}
	if err := awaitIngress(ctx, func(ctx context.Context) error {
		obs, err := h.inspectHandoff(ctx, v, j)
		if err != nil || obs.standby.ID != "" {
			return errors.New("standby removal is unverified")
		}
		boxes, err := h.api.ContainerList(ctx, container.ListOptions{Filters: filters.NewArgs(filters.Arg("label", "com.docker.swarm.service.id="+id))})
		if err != nil || len(boxes) != 0 {
			return errors.New("standby task has not stopped")
		}
		return nil
	}); err != nil {
		return err
	}
	h.worker.RegisterStandby(0, "")
	return nil
}
