package docker

import (
	"net/netip"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/swarm"
)

func TestIngressTaskUsesMatchingAppliedMetadata(t *testing.T) {
	for _, mismatch := range []string{"", "missing", "org", "port", "network", "stale"} {
		t.Run(mismatch, func(t *testing.T) {
			const id = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
			task := swarm.Task{ID: "task", ServiceID: "service", NodeID: "worker", DesiredState: swarm.TaskStateRunning,
				Status:              swarm.TaskStatus{State: swarm.TaskStateRunning, ContainerStatus: &swarm.ContainerStatus{ContainerID: id}},
				Spec:                swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Labels: IngressTaskLabels(2, 3, 8191, "first")}},
				NetworksAttachments: []swarm.NetworkAttachment{{Network: swarm.Network{ID: "net"}, Addresses: []string{"10.0.9.8/24"}}},
			}
			labels := IngressTaskLabels(2, 3, 8191, "first")
			labels["com.docker.swarm.task.id"], labels["com.docker.swarm.service.id"], labels["com.docker.swarm.node.id"] = task.ID, task.ServiceID, task.NodeID
			c := container.InspectResponse{
				ContainerJSONBase: &container.ContainerJSONBase{ID: id, State: &container.State{Running: true, Pid: 123, StartedAt: "2026-12-08T00:00:00Z"}},
				Config:            &container.Config{Labels: labels}, NetworkSettings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{
					"krill-org-2": {NetworkID: "net", IPAddress: "10.0.9.8"},
				}},
			}
			switch mismatch {
			case "missing":
				task.Spec.ContainerSpec.Labels = nil
			case "org":
				task.Spec.ContainerSpec.Labels = IngressTaskLabels(9, 3, 8191, "first")
			case "port":
				task.Spec.ContainerSpec.Labels = IngressTaskLabels(2, 3, 8192, "second")
			case "network":
				c.NetworkSettings.Networks["krill-org-2"].IPAddress = "10.0.9.9"
			case "stale":
				task.DesiredState = swarm.TaskStateShutdown
			}
			b, err := appliedIngressTask(2, 3, "krill-org-2", "net", task, c)
			if mismatch != "" {
				if err == nil {
					t.Fatal("accepted an unproven task binding")
				}
				return
			}
			if err != nil || b.Port != 8191 || b.ContainerID != id || b.StartedAt != c.State.StartedAt || b.IP != netip.MustParseAddr("10.0.9.8") {
				t.Fatalf("wrong applied task binding: %+v, %v", b, err)
			}
		})
	}
}
