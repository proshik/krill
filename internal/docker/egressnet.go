package docker

import (
	"context"
	"net"
	"slices"
	"sort"
	"strings"

	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/swarm"
)

// PrefixNetwork is one swarm network whose name starts with a prefix, with
// what uses it.
type PrefixNetwork struct {
	Name string
	// Services are the services whose current spec attaches the network.
	Services []string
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
	svcName := make(map[string]string, len(svcs))
	for _, s := range svcs {
		svcName[s.ID] = s.Spec.Name
		for _, a := range s.Spec.TaskTemplate.Networks {
			// Swarm stores the network ID even when the spec named it.
			p := byID[a.Target]
			if p == nil {
				p = byName[a.Target]
			}
			if p != nil {
				p.Services = append(p.Services, s.Spec.Name)
				p.ServiceID[s.Spec.Name] = s.ID
				p.Aliases[s.Spec.Name] = slices.Clone(a.Aliases)
				p.Labels[s.Spec.Name] = s.Spec.Labels
				p.ForceUpdate[s.Spec.Name] = s.Spec.TaskTemplate.ForceUpdate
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
			for _, cidr := range att.Addresses {
				ip, _, err := net.ParseCIDR(cidr)
				if err != nil {
					continue
				}
				p.Tasks = append(p.Tasks, NetworkTask{Service: name, ServiceID: t.ServiceID, NodeID: t.NodeID, State: string(t.Status.State), IP: ip.String(), ForceUpdate: t.Spec.ForceUpdate})
			}
		}
	}
	out := make([]PrefixNetwork, 0, len(order))
	for _, p := range order {
		sort.Strings(p.Services)
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
