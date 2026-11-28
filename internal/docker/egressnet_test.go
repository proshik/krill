package docker

import (
	"reflect"
	"testing"

	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/swarm"
)

func TestPrefixNetworks(t *testing.T) {
	nets := []network.Summary{
		{ID: "n1", Name: "krill-egress-1", Scope: "swarm"},
		{ID: "n2", Name: "krill-egress-2", Scope: "swarm"},
		{ID: "n3", Name: "x-krill-egress-3", Scope: "swarm"}, // substring match only
		{ID: "n4", Name: "krill-egress-4", Scope: "local"},
		{ID: "org", Name: "krill-org-1", Scope: "swarm"},
	}
	att := func(ids ...string) []swarm.NetworkAttachmentConfig {
		var out []swarm.NetworkAttachmentConfig
		for _, id := range ids {
			out = append(out, swarm.NetworkAttachmentConfig{Target: id})
		}
		return out
	}
	svcs := []swarm.Service{
		{ID: "s-app", Spec: swarm.ServiceSpec{Annotations: swarm.Annotations{Name: "krill-1", Labels: map[string]string{"k": "v"}}, TaskTemplate: swarm.TaskSpec{Networks: att("org", "n1")}}},
		{ID: "s-side", Spec: swarm.ServiceSpec{Annotations: swarm.Annotations{Name: "krill-link-egress"}, TaskTemplate: swarm.TaskSpec{Networks: []swarm.NetworkAttachmentConfig{
			{Target: "n1", Aliases: []string{"api.telegram.org", "api.openai.com"}},
			{Target: "krill-egress-2"},
		}}}},
	}
	task := func(svc string, state swarm.TaskState, netID, name, cidr string) swarm.Task {
		return swarm.Task{ServiceID: svc, NodeID: "node", Status: swarm.TaskStatus{State: state},
			NetworksAttachments: []swarm.NetworkAttachment{{Network: swarm.Network{ID: netID, Spec: swarm.NetworkSpec{Annotations: swarm.Annotations{Name: name}}}, Addresses: []string{cidr}}}}
	}
	tasks := []swarm.Task{
		task("s-app", swarm.TaskStateRunning, "n1", "krill-egress-1", "10.0.9.5/24"),
		task("s-app", swarm.TaskStateStarting, "n1", "krill-egress-1", "10.0.9.6/24"),
		task("s-app", swarm.TaskStateFailed, "n1", "krill-egress-1", "10.0.9.7/24"),
		task("s-app", swarm.TaskStateShutdown, "n1", "krill-egress-1", "10.0.9.8/24"),
		task("s-app", swarm.TaskStateRunning, "org", "krill-org-1", "10.0.1.5/24"),
		task("s-side", swarm.TaskStateRunning, "n1", "krill-egress-1", "10.0.9.2/24"),
		task("s-gone", swarm.TaskStateRunning, "n1", "krill-egress-1", "10.0.9.9/24"),
	}
	got := prefixNetworks("krill-egress-", nets, svcs, tasks)
	want := []PrefixNetwork{
		{Name: "krill-egress-1", Services: []string{"krill-1", "krill-link-egress"},
			ServiceID:   map[string]string{"krill-1": "s-app", "krill-link-egress": "s-side"},
			Aliases:     map[string][]string{"krill-1": nil, "krill-link-egress": {"api.telegram.org", "api.openai.com"}},
			Labels:      map[string]map[string]string{"krill-1": {"k": "v"}, "krill-link-egress": nil},
			ForceUpdate: map[string]uint64{"krill-1": 0, "krill-link-egress": 0}, Tasks: []NetworkTask{
				{Service: "krill-1", ServiceID: "s-app", NodeID: "node", State: "running", IP: "10.0.9.5"},
				{Service: "krill-1", ServiceID: "s-app", NodeID: "node", State: "starting", IP: "10.0.9.6"},
				{Service: "krill-link-egress", ServiceID: "s-side", NodeID: "node", State: "running", IP: "10.0.9.2"},
				// A service record can disappear before its running task leaves the
				// network. The unnamed task must stay visible so cleanup remains
				// conservative.
				{ServiceID: "s-gone", NodeID: "node", State: "running", IP: "10.0.9.9"},
			}},
		{Name: "krill-egress-2", Services: []string{"krill-link-egress"},
			ServiceID: map[string]string{"krill-link-egress": "s-side"}, Aliases: map[string][]string{"krill-link-egress": nil},
			Labels: map[string]map[string]string{"krill-link-egress": nil}, ForceUpdate: map[string]uint64{"krill-link-egress": 0}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestNetworkEndpointsKeepAnUnlistedTask(t *testing.T) {
	const sidecar = "krill-link-egress"
	n := network.Inspect{Name: "krill-egress-1", Containers: map[string]network.EndpointResource{
		"sidecar":           {Name: sidecar + ".1.task"},
		"lb-krill-egress-1": {Name: "krill-egress-1-endpoint"},
	}}
	if hasOtherEndpoints(n, sidecar, nil) {
		t.Fatal("only the sidecar and the overlay load balancer are attached")
	}
	n.Containers["draining"] = network.EndpointResource{Name: "krill-1.node.task"}
	if !hasOtherEndpoints(n, sidecar, nil) {
		t.Fatal("the local draining container is absent from the service list but still attached")
	}
	delete(n.Containers, "draining")
	n.Containers["current"] = network.EndpointResource{Name: "krill-1.node.current", IPv4Address: "10.0.7.5/24"}
	n.Services = map[string]network.ServiceInfo{"krill-1": {Tasks: []network.Task{
		{Name: "krill-1.remote.task", EndpointIP: "10.0.7.6"},
	}}}
	if hasOtherEndpoints(n, sidecar, []string{"10.0.7.5", "10.0.7.6"}) {
		t.Fatal("both app endpoints are already represented by current tasks")
	}
	if !hasOtherEndpoints(n, sidecar, []string{"10.0.7.5"}) {
		t.Fatal("the overlay endpoint list still sees a task on another node")
	}
}
