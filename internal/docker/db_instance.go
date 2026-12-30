package docker

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"
)

var ErrDBServiceChanged = errors.New("database service changed")
var ErrDBAlreadyDesired = errors.New("database service already in desired state")
var ErrDBVolumeUnverified = errors.New("database data volume unverified")

type DBInstanceRuntime struct {
	ServiceID     string
	Version       uint64
	Desired       uint64
	Replicated    bool
	Constraint    string
	UpdateState   string
	Active        int
	Running       int
	RunningTaskID string
	Failed        int
	OnWrongNode   bool
	TaskIDs       []string
}

type DBInstanceEngine interface {
	InspectDBInstance(context.Context, string, string) (DBInstanceRuntime, error)
	ApplyDBInstance(context.Context, ServiceSpec, DBInstanceRuntime, string) error
	PrepareDBInstanceVolume(context.Context, string, string, bool) error
	EnsureDBInstanceImage(context.Context, string, string) error
}

var _ DBInstanceEngine = (*dockerEngine)(nil)

func (e *dockerEngine) InspectDBInstance(ctx context.Context, name, nodeID string) (DBInstanceRuntime, error) {
	var out DBInstanceRuntime
	svc, found, err := e.findService(ctx, name)
	if err != nil || !found {
		return out, err
	}
	out.ServiceID, out.Version = svc.ID, svc.Version.Index
	if p := svc.Spec.TaskTemplate.Placement; p != nil && len(p.Constraints) == 1 {
		out.Constraint = p.Constraints[0]
	}
	if r := svc.Spec.Mode.Replicated; r != nil && svc.Spec.Mode.Global == nil && r.Replicas != nil {
		out.Replicated, out.Desired = true, *r.Replicas
	}
	if svc.UpdateStatus != nil {
		out.UpdateState = string(svc.UpdateStatus.State)
	}
	tasks, err := e.cli.TaskList(ctx, swarm.TaskListOptions{Filters: filters.NewArgs(filters.Arg("service", svc.ID))})
	if err != nil {
		return DBInstanceRuntime{}, err
	}
	for _, t := range tasks {
		out.TaskIDs = append(out.TaskIDs, t.ID)
		switch t.Status.State {
		case swarm.TaskStateFailed, swarm.TaskStateRejected:
			if t.DesiredState == swarm.TaskStateRunning {
				out.Failed++
			}
		case swarm.TaskStateComplete, swarm.TaskStateShutdown:
		default:
			// Count actual tasks still shutting down, not just tasks with desired=running.
			out.Active++
			if t.NodeID != "" && nodeID != "" && t.NodeID != nodeID {
				out.OnWrongNode = true
			}
			if t.Status.State == swarm.TaskStateRunning && t.DesiredState == swarm.TaskStateRunning {
				out.Running++
				out.RunningTaskID = t.ID
			}
		}
	}
	return out, nil
}

func (e *dockerEngine) ApplyDBInstance(ctx context.Context, spec ServiceSpec, expected DBInstanceRuntime, action string) error {
	cur, found, err := e.findService(ctx, spec.Name)
	if err != nil {
		return err
	}
	if !found {
		if expected.ServiceID != "" || action != "deploy" {
			return ErrDBServiceChanged
		}
		_, err = e.cli.ServiceCreate(ctx, buildSwarmSpec(spec), swarm.ServiceCreateOptions{})
		return err
	}
	if cur.ID != expected.ServiceID || cur.Version.Index != expected.Version || cur.Spec.Mode.Replicated == nil || cur.Spec.Mode.Replicated.Replicas == nil || *cur.Spec.Mode.Replicated.Replicas > 1 || cur.Spec.Mode.Global != nil {
		return ErrDBServiceChanged
	}
	if _, owned := cur.Spec.Labels[IngressGatewayEpochLabel]; owned {
		return ErrDBServiceChanged
	}
	want := buildSwarmSpec(spec)
	matches, err := e.matchesDBInstanceSpec(ctx, cur.Spec, want, spec.Network)
	if err != nil {
		return err
	}
	if !matches {
		return ErrDBServiceChanged
	}
	next := cur.Spec
	switch action {
	case "deploy":
		next = want
		next.TaskTemplate.ForceUpdate = cur.Spec.TaskTemplate.ForceUpdate + 1
	case "start", "stop":
		var replicas uint64 = 1
		if action == "stop" {
			replicas = 0
		}
		if expected.Desired == replicas && (replicas == 0 && expected.Active == 0 || replicas == 1 && expected.Active == 1 && expected.Running == 1) {
			return ErrDBAlreadyDesired
		}
		if expected.Desired == replicas {
			return nil
		}
		next.Mode.Replicated = &swarm.ReplicatedService{Replicas: &replicas}
	default:
		return ErrDBServiceChanged
	}
	_, err = e.cli.ServiceUpdate(ctx, cur.ID, cur.Version, next, swarm.ServiceUpdateOptions{})
	return err
}

func (e *dockerEngine) matchesDBInstanceSpec(ctx context.Context, have, want swarm.ServiceSpec, networkName string) (bool, error) {
	h, w := have.TaskTemplate, want.TaskTemplate
	hc, wc := h.ContainerSpec, w.ContainerSpec
	if hc == nil || wc == nil || hc.Privileges != nil && hc.Privileges.CredentialSpec != nil ||
		!slices.Equal(hc.Command, wc.Command) || !slices.Equal(hc.Args, wc.Args) || !slices.Equal(hc.Env, wc.Env) ||
		strings.SplitN(hc.Image, "@", 2)[0] != wc.Image || have.UpdateConfig == nil || have.UpdateConfig.Order != swarm.UpdateOrderStopFirst ||
		h.Placement == nil || w.Placement == nil || !slices.Equal(h.Placement.Constraints, w.Placement.Constraints) ||
		len(h.Networks) != 1 || len(hc.Mounts) != 1 || len(wc.Mounts) != 1 || have.EndpointSpec != nil && len(have.EndpointSpec.Ports) != 0 {
		return false, nil
	}
	a, b := hc.Mounts[0], wc.Mounts[0]
	if a.Type != mount.TypeVolume || a.Source != b.Source || a.Target != b.Target || a.ReadOnly || a.VolumeOptions != nil && a.VolumeOptions.DriverConfig != nil {
		return false, nil
	}
	net, err := e.cli.NetworkInspect(ctx, networkName, network.InspectOptions{})
	if err != nil {
		return false, err
	}
	return h.Networks[0].Target == net.ID || h.Networks[0].Target == networkName, nil
}

func (e *dockerEngine) dbInstanceDaemon(ctx context.Context, nodeID string) (*client.Client, func(), error) {
	info, err := e.cli.Info(ctx)
	if err != nil {
		return nil, nil, err
	}
	if nodeID == "" {
		return nil, nil, ErrDBVolumeUnverified
	}
	if info.Swarm.NodeID == nodeID {
		return e.cli, func() {}, nil
	}
	cli, release, err := selectClient(ctx, e.cli, e.remoteProvider, nodeID)
	if err != nil {
		return nil, nil, err
	}
	remote, err := cli.Info(ctx)
	if err != nil || remote.Swarm.NodeID != nodeID {
		release()
		return nil, nil, ErrDBVolumeUnverified
	}
	return cli, release, nil
}

func (e *dockerEngine) EnsureDBInstanceImage(ctx context.Context, name, nodeID string) error {
	cli, release, err := e.dbInstanceDaemon(ctx, nodeID)
	if err != nil {
		return err
	}
	defer release()
	return ensureImageOn(ctx, cli, name)
}

func (e *dockerEngine) PrepareDBInstanceVolume(ctx context.Context, appName, nodeID string, initial bool) error {
	cli, release, err := e.dbInstanceDaemon(ctx, nodeID)
	if err != nil {
		return err
	}
	defer release()
	const key = "krill.db-instance"
	name := appName + "-data"
	v, err := cli.VolumeInspect(ctx, name)
	if errdefs.IsNotFound(err) {
		if !initial {
			return ErrDBVolumeUnverified
		}
		v, err = cli.VolumeCreate(ctx, volume.CreateOptions{Name: name, Driver: "local", Labels: map[string]string{key: appName}})
	}
	if err != nil {
		return err
	}
	if v.Driver != "local" || v.Labels[key] != appName {
		return ErrDBVolumeUnverified
	}
	return nil
}
