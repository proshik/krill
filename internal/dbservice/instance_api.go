package dbservice

import (
	"context"
	"errors"

	"github.com/proshik/krill/internal/dbservice/drivers"
	"github.com/proshik/krill/internal/docker"
)

var ErrDBInstanceTarget = errors.New("database instance target is not verified")

func (s *Service) AgentInstanceSpec(ctx context.Context, id, orgID int64, appName, nodeID, image string) (docker.ServiceSpec, error) {
	inst, err := s.store.GetInstance(ctx, id)
	if err != nil {
		return docker.ServiceSpec{}, err
	}
	if inst.OrganizationID != orgID || inst.AppName != appName || inst.PinnedNodeID != nodeID || inst.Image != image || inst.ExternalPort != nil || inst.ConsoleExternalPort != nil || inst.Status == "migrating" {
		return docker.ServiceSpec{}, ErrDBInstanceTarget
	}
	net, err := s.store.GetOrgNetwork(ctx, orgID)
	if err != nil {
		return docker.ServiceSpec{}, err
	}
	if net == "" {
		return docker.ServiceSpec{}, ErrDBInstanceTarget
	}
	return s.instanceSpec(inst, net)
}

func (s *Service) verifyAssignedNode(ctx context.Context, inst Instance) error {
	if inst.PinnedNodeID == "" {
		return nil
	}
	nodes, err := s.engine.Nodes(ctx)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if n.ID == inst.PinnedNodeID && n.Hostname == inst.NodeHostname && n.State == "ready" && n.Availability == "active" {
			return nil
		}
	}
	return ErrDBInstanceTarget
}

func (s *Service) guardPanelInstance(ctx context.Context, inst Instance, action string) error {
	if !inst.AssignmentRecorded {
		return nil
	}
	engine, ok := s.engine.(docker.DBInstanceEngine)
	if !ok {
		return ErrDBInstanceTarget
	}
	if err := s.verifyAssignedNode(ctx, inst); err != nil {
		return err
	}
	r, err := engine.InspectDBInstance(ctx, inst.AppName, inst.PinnedNodeID)
	if err != nil {
		return err
	}
	if r.OnWrongNode || r.Active > 1 || r.UpdateState == "updating" || r.UpdateState == "rollback_started" || r.Active > r.Running && action != "stop" || r.ServiceID != "" && !r.Replicated {
		return ErrInstanceBusy
	}
	if inst.PinnedNodeID == "" {
		if (action == "start" || action == "stop") && (r.ServiceID == "" || r.Constraint != drivers.DBConstraint(inst.NodeHostname)) {
			return ErrDBInstanceTarget
		}
		return nil
	}
	if r.ServiceID != "" && (action == "start" || action == "stop" || action == "migrate") && r.Constraint != "node.id=="+inst.PinnedNodeID {
		return ErrDBInstanceTarget
	}
	initial := action == "deploy" && r.ServiceID == "" && !inst.VolumeInitialized
	if err := engine.PrepareDBInstanceVolume(ctx, inst.AppName, inst.PinnedNodeID, initial); err != nil {
		return err
	}
	if initial {
		store, ok := s.store.(*DBStore)
		if !ok {
			return ErrDBInstanceTarget
		}
		return store.q.MarkDBInstanceInitialized(ctx, inst.ID)
	}
	return nil
}
