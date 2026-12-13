package main

import (
	"context"
	"errors"
	"time"

	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"

	"github.com/proshik/krill/internal/secret"
)

func ingressPreparationManager(dockerHost string) (cluster, manager string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if !ingressUsesLocalDocker(dockerHost) || !inIngressUnit(ingressUnit) || !installedIngressHost(ctx) || !secret.Enabled() {
		return "", "", errors.New("ingress preparation requires the local Krill systemd installation, Docker socket and encryption key")
	}
	api, err := localIngressDocker()
	if err != nil {
		return "", "", err
	}
	defer api.Close()
	if err := unownedIngressGateway(ctx, api); err != nil {
		return "", "", err
	}
	return verifySingleIngressManager(ctx, api)
}

func verifySingleIngressManager(ctx context.Context, api *client.Client) (cluster, manager string, err error) {
	info, err := api.Info(ctx)
	if err != nil {
		return "", "", err
	}
	s := info.Swarm
	if s.LocalNodeState != swarm.LocalNodeStateActive || !s.ControlAvailable || s.Managers != 1 ||
		s.NodeID == "" || s.Cluster == nil || s.Cluster.ID == "" {
		return "", "", errors.New("ingress preparation requires one Swarm manager")
	}
	nodes, err := api.NodeList(ctx, swarm.NodeListOptions{})
	if err != nil {
		return "", "", err
	}
	verified := false
	for _, node := range nodes {
		if node.ID != s.NodeID && node.Spec.Role == swarm.NodeRoleWorker && node.ManagerStatus == nil {
			continue
		}
		if verified || node.ID != s.NodeID || node.Spec.Role != swarm.NodeRoleManager ||
			node.Spec.Availability != swarm.NodeAvailabilityActive || node.Status.State != swarm.NodeStateReady ||
			node.ManagerStatus == nil || !node.ManagerStatus.Leader {
			return "", "", errors.New("ingress preparation could not verify the local serving manager")
		}
		verified = true
	}
	if !verified {
		return "", "", errors.New("ingress preparation could not verify the local serving manager")
	}
	return s.Cluster.ID, s.NodeID, nil
}
