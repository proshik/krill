package docker

import (
	"context"
	"fmt"
	"net"
	"slices"
	"sort"
	"strings"

	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/errdefs"
)

// PrefixNetwork is one swarm network whose name starts with a prefix, with
// what uses it.
type PrefixNetwork struct {
	Name string
	// Services are the services whose current spec attaches the network.
	Services []string
	// Pending are services whose unsettled rollout can roll back onto this network.
	Pending []string
	// ServiceID is each attached service's current Swarm object ID, by name.
	// A replicated/global mode change replaces that ID.
	ServiceID map[string]string
	// Aliases are the aliases on each service's attachment to this network.
	Aliases map[string][]string
	// Labels are those services' service-level labels, by service name.
	Labels map[string]map[string]string
	// ForceUpdate is each of those services' current ForceUpdate counter:
	// ServiceDeploy bumps it on every deploy, so a task carrying another
	// value belongs to an earlier spec.
	ForceUpdate map[string]uint64
	// Tasks are the tasks attached to it whose container is (or is about
	// to be) alive, with their address on it: running, starting and
	// preparing ones (a task waiting for its healthcheck already makes
	// connections), and also tasks Swarm is stopping but that still run —
	// an old task draining after a rolling update still uses the network.
	Tasks []NetworkTask
	// OtherEndpoints retains a network when an endpoint check finds a user
	// absent from the manager's service and task snapshots.
	OtherEndpoints bool
}

// NetworkTask is one task's address on a network.
type NetworkTask struct {
	Service   string
	ServiceID string
	NodeID    string
	State     string
	IP        string // without the prefix length
	// ForceUpdate is the counter of the spec the task was started from.
	ForceUpdate uint64
}

// PrefixNetworks is the optional capability to list the networks whose name
// starts with a prefix and what uses them (the Krill link's egress networks).
// Only *dockerEngine implements it.
type PrefixNetworks interface {
	PrefixNetworks(ctx context.Context, prefix string) ([]PrefixNetwork, error)
}

var _ PrefixNetworks = (*dockerEngine)(nil)

func (e *dockerEngine) PrefixNetworks(ctx context.Context, prefix string) ([]PrefixNetwork, error) {
	nets, err := e.cli.NetworkList(ctx, network.ListOptions{Filters: filters.NewArgs(filters.Arg("name", prefix))})
	if err != nil {
		return nil, err
	}
	svcs, err := e.cli.ServiceList(ctx, swarm.ServiceListOptions{})
	if err != nil {
		return nil, err
	}
	tasks, err := e.cli.TaskList(ctx, swarm.TaskListOptions{Filters: filters.NewArgs(
		filters.Arg("desired-state", "running"), filters.Arg("desired-state", "shutdown"))})
	if err != nil {
		return nil, err
	}
	return prefixNetworks(prefix, nets, svcs, tasks), nil
}

// prefixNetworks builds PrefixNetworks' answer from what the daemon listed.
func prefixNetworks(prefix string, nets []network.Summary, svcs []swarm.Service, tasks []swarm.Task) []PrefixNetwork {
	byID := map[string]*PrefixNetwork{}
	byName := map[string]*PrefixNetwork{}
	var order []*PrefixNetwork
	for _, n := range nets {
		// The name filter matches substrings; the scope keeps local
		// networks of the same name out.
		if !strings.HasPrefix(n.Name, prefix) || n.Scope != "swarm" {
			continue
		}
		p := &PrefixNetwork{Name: n.Name, ServiceID: map[string]string{}, Aliases: map[string][]string{},
			Labels: map[string]map[string]string{}, ForceUpdate: map[string]uint64{}}
		byID[n.ID], byName[n.Name] = p, p
		order = append(order, p)
	}
	lookup := func(target string) *PrefixNetwork {
		if n := byID[target]; n != nil {
			return n
		}
		return byName[target]
	}
	svcName := make(map[string]string, len(svcs))
	for _, s := range svcs {
		svcName[s.ID] = s.Spec.Name
		for _, a := range s.Spec.TaskTemplate.Networks {
			// Swarm stores the network ID even when the spec named it.
			p := lookup(a.Target)
			if p != nil {
				p.Services = append(p.Services, s.Spec.Name)
				p.ServiceID[s.Spec.Name] = s.ID
				p.Aliases[s.Spec.Name] = slices.Clone(a.Aliases)
				p.Labels[s.Spec.Name] = s.Spec.Labels
				p.ForceUpdate[s.Spec.Name] = s.Spec.TaskTemplate.ForceUpdate
			}
		}
		if s.PreviousSpec != nil && (s.UpdateStatus == nil || !UpdateSettled(string(s.UpdateStatus.State))) {
			for _, a := range s.PreviousSpec.TaskTemplate.Networks {
				if p := lookup(a.Target); p != nil {
					p.Pending = append(p.Pending, s.Spec.Name)
				}
			}
		}
	}
	for _, t := range tasks {
		switch t.Status.State {
		case swarm.TaskStateAssigned, swarm.TaskStateAccepted, swarm.TaskStatePreparing,
			swarm.TaskStateReady, swarm.TaskStateStarting, swarm.TaskStateRunning:
		default:
			continue
		}
		// A service record may disappear before its running task leaves the
		// network. Keep that attachment with an empty service name: callers
		// cannot identify it, but cleanup must conservatively treat it as live.
		name := svcName[t.ServiceID]
		for _, att := range t.NetworksAttachments {
			p := byID[att.Network.ID]
			if p == nil {
				p = byName[att.Network.Spec.Name]
			}
			if p == nil {
				continue
			}
			task := NetworkTask{Service: name, ServiceID: t.ServiceID, NodeID: t.NodeID, State: string(t.Status.State), ForceUpdate: t.Spec.ForceUpdate}
			seen := false
			for _, cidr := range att.Addresses {
				ip, _, err := net.ParseCIDR(cidr)
				if err == nil {
					task.IP = ip.String()
					p.Tasks = append(p.Tasks, task)
					seen = true
				}
			}
			if !seen {
				p.Tasks = append(p.Tasks, task)
			}
		}
	}
	out := make([]PrefixNetwork, 0, len(order))
	for _, p := range order {
		sort.Strings(p.Services)
		sort.Strings(p.Pending)
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ServiceNetworkDetacher edits one exact attachment of a known service
// generation, leaving all other fields as inspected from Swarm.
type ServiceNetworkDetacher interface {
	ServiceDetachNetwork(ctx context.Context, serviceID string, forceUpdate uint64, network string) (bool, error)
}

var _ ServiceNetworkDetacher = (*dockerEngine)(nil)

func (e *dockerEngine) ServiceDetachNetwork(ctx context.Context, serviceID string, forceUpdate uint64, name string) (bool, error) {
	cur, _, err := e.cli.ServiceInspectWithRaw(ctx, serviceID, swarm.ServiceInspectOptions{})
	if err != nil {
		return false, err
	}
	if cur.Spec.TaskTemplate.ForceUpdate != forceUpdate || (cur.UpdateStatus != nil && !UpdateSettled(string(cur.UpdateStatus.State))) {
		return false, nil // a newer or not-yet-settled rollout; replan later
	}
	n, err := e.cli.NetworkInspect(ctx, name, network.InspectOptions{})
	if err != nil {
		return false, err
	}
	atts := cur.Spec.TaskTemplate.Networks
	cur.Spec.TaskTemplate.Networks = slices.DeleteFunc(atts, func(a swarm.NetworkAttachmentConfig) bool {
		return a.Target == n.ID || a.Target == n.Name
	})
	if len(cur.Spec.TaskTemplate.Networks) == len(atts) {
		return false, nil
	}
	if len(cur.Spec.TaskTemplate.Networks) == 0 {
		return false, fmt.Errorf("refusing to detach the service's only network")
	}
	cur.Spec.TaskTemplate.ForceUpdate++
	_, err = e.cli.ServiceUpdate(ctx, cur.ID, cur.Version, cur.Spec, swarm.ServiceUpdateOptions{RegistryAuthFrom: swarm.RegistryAuthFromSpec})
	return err == nil, err
}

// NetworkEndpointInspector corroborates a manager snapshot before cleanup.
// Overlay endpoints can outlive the manager task records that created them.
type NetworkEndpointInspector interface {
	NetworkHasOtherEndpoints(ctx context.Context, name, sidecar string, observedIPs []string) (bool, error)
}

var _ NetworkEndpointInspector = (*dockerEngine)(nil)

func (e *dockerEngine) NetworkHasOtherEndpoints(ctx context.Context, name, sidecar string, observedIPs []string) (bool, error) {
	n, err := e.cli.NetworkInspect(ctx, name, network.InspectOptions{Scope: "swarm", Verbose: true})
	if errdefs.IsNotFound(err) {
		return false, nil
	}
	return hasOtherEndpoints(n, sidecar, observedIPs), err
}

func hasOtherEndpoints(n network.Inspect, sidecar string, observedIPs []string) bool {
	observed := make(map[string]bool, len(observedIPs))
	for _, ip := range observedIPs {
		observed[ip] = true
	}
	known := func(addr string) bool {
		host, _, _ := strings.Cut(addr, "/")
		ip := net.ParseIP(host)
		return ip != nil && observed[ip.String()]
	}
	for service, details := range n.Services {
		if service == sidecar {
			continue
		}
		for _, task := range details.Tasks {
			if !known(task.EndpointIP) {
				return true
			}
		}
	}
	for sandbox, endpoint := range n.Containers {
		if sandbox != "lb-"+n.Name && !strings.HasPrefix(endpoint.Name, sidecar+".") &&
			!known(endpoint.IPv4Address) && !known(endpoint.IPv6Address) {
			return true
		}
	}
	return false
}
