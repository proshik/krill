package traefik

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"

	"github.com/proshik/krill/internal/docker"
)

type LegacyIngressGateway struct {
	Service, Task string
	Version       uint64
}

// InspectLegacyIngressGateway verifies a local task and storage, not the loaded routes or TLS.
func InspectLegacyIngressGateway(ctx context.Context, api *client.Client) (LegacyIngressGateway, error) {
	g := ingressGatewayInspector{api: api}
	s, cluster, node, volume, err := g.gateway(ctx, ServiceName)
	if err != nil {
		return LegacyIngressGateway{}, err
	}
	if _, owned := s.Spec.Labels[docker.IngressGatewayEpochLabel]; owned {
		return LegacyIngressGateway{}, errors.New("gateway has an ingress ownership marker; no authenticated operator trial is available")
	}
	cs := s.Spec.TaskTemplate.ContainerSpec
	if !legacyIngressContainer(cs) || !slices.Contains(cs.Args, "--providers.swarm.endpoint=unix:///var/run/docker.sock") ||
		slices.Contains(cs.Args, ingressPluginArg) || s.Spec.UpdateConfig == nil || s.Spec.UpdateConfig.Order != swarm.UpdateOrderStopFirst ||
		s.Spec.TaskTemplate.Placement == nil || !slices.Equal(s.Spec.TaskTemplate.Placement.Constraints, []string{"node.role==manager"}) {
		return LegacyIngressGateway{}, errors.New("gateway is not the stock legacy Swarm gateway")
	}
	task, err := g.serving(ctx, s, node, "127.0.0.1:443")
	if err != nil {
		return LegacyIngressGateway{}, err
	}
	after, c, n, v, err := g.gateway(ctx, s.ID)
	if err != nil || after.Version.Index != s.Version.Index || c != cluster || n != node || v != volume {
		return LegacyIngressGateway{}, errTrialChanged
	}
	return LegacyIngressGateway{Service: s.ID, Task: task, Version: s.Version.Index}, nil
}

func legacyIngressContainer(cs *swarm.ContainerSpec) bool {
	if cs == nil {
		return false
	}
	image, _, _ := strings.Cut(cs.Image, "@")
	volume := mount.Mount{Type: mount.TypeVolume, Source: trialACMEVolume, Target: "/letsencrypt"}
	socket := mount.Mount{Type: mount.TypeBind, Source: "/var/run/docker.sock", Target: "/var/run/docker.sock", ReadOnly: true}
	return image == "traefik:"+TraefikVersion && len(cs.Mounts) == 2 && slices.Contains(cs.Mounts, volume) && slices.Contains(cs.Mounts, socket)
}
