//go:build integration

package docker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// A replicated/global transition recreates the Swarm service. PrefixNetworks
// exposes the replacement ID and its aliases, so an egress Prepare can keep
// protecting the removal/create gap until it observes that target generation.
func TestPrefixNetworksTracksModeReplacement(t *testing.T) {
	if testing.Short() {
		t.Skip("swarm")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	eng, err := NewEngine("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Nodes(ctx); err != nil {
		t.Skipf("no Swarm: %v", err)
	}
	prefix := fmt.Sprintf("krl048-mode-%x-", time.Now().UnixNano())
	network, service := prefix+"net", prefix+"app"
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 45*time.Second)
		defer stop()
		_ = eng.ServiceRemove(cleanup, service)
		for cleanup.Err() == nil {
			if err := eng.NetworkRemove(cleanup, network); err == nil {
				return
			}
			time.Sleep(250 * time.Millisecond)
		}
		t.Errorf("network %s was not removed", network)
	})
	if _, err := eng.NetworkEnsure(ctx, network); err != nil {
		t.Fatal(err)
	}
	aliases := []string{"api.openai.com", "api.telegram.org"}
	spec := ServiceSpec{
		Name: service, Image: "busybox:1.38.0", Replicas: 1,
		Networks: []string{network}, NetworkAliases: map[string][]string{network: aliases},
		Command: []string{"sh", "-c", `trap 'exit 0' TERM; sleep 3600 & wait`},
	}
	if err := eng.ServiceDeploy(ctx, spec); err != nil {
		t.Fatal(err)
	}
	waitRunningService(t, ctx, eng, service)
	before := prefixNetworkFor(t, ctx, eng, prefix, network)
	oldID := before.ServiceID[service]
	if oldID == "" || !slices.Equal(before.Aliases[service], aliases) {
		t.Fatalf("before: service ID %q aliases %v", oldID, before.Aliases[service])
	}

	spec.Global = true
	if err := eng.ServiceDeploy(ctx, spec); err != nil {
		t.Fatal(err)
	}
	waitRunningService(t, ctx, eng, service)
	after := prefixNetworkFor(t, ctx, eng, prefix, network)
	if after.ServiceID[service] == "" || after.ServiceID[service] == oldID {
		t.Fatalf("mode replacement service ID = %q, want a new ID after %q", after.ServiceID[service], oldID)
	}
	if !slices.Equal(after.Aliases[service], aliases) {
		t.Fatalf("replacement aliases = %v, want %v", after.Aliases[service], aliases)
	}
}

func waitRunningService(t *testing.T, ctx context.Context, eng Engine, name string) {
	t.Helper()
	for ctx.Err() == nil {
		st, err := eng.ServiceState(ctx, name)
		if err == nil && st.Running > 0 {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("service %s did not run: %v", name, ctx.Err())
}

func prefixNetworkFor(t *testing.T, ctx context.Context, eng Engine, prefix, name string) PrefixNetwork {
	t.Helper()
	nets, err := eng.(PrefixNetworks).PrefixNetworks(ctx, prefix)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nets {
		if n.Name == name {
			return n
		}
	}
	var names []string
	for _, n := range nets {
		names = append(names, n.Name)
	}
	t.Fatalf("network %s not in %s", name, strings.Join(names, ", "))
	return PrefixNetwork{}
}
