//go:build integration

package server_test

import (
	"context"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"
	"github.com/moby/moby/api/types/container"
	moby "github.com/moby/moby/api/types/network"
	"github.com/proshik/krill/internal/docker"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

// Use only freshly generated DinD client credentials, never the host daemon.
func placementDaemon(t *testing.T, networkName string) (*client.Client, string) {
	t.Helper()
	ctx := t.Context()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{Started: true, ContainerRequest: testcontainers.ContainerRequest{
		Image: "docker:28-dind", Networks: []string{networkName}, ExposedPorts: []string{"2376/tcp"},
		HostConfigModifier: func(h *container.HostConfig) {
			h.Privileged = true
			h.PortBindings = moby.PortMap{moby.MustParsePort("2376/tcp"): {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: "0"}}}
		},
		WaitingFor: wait.ForLog("API listen on").WithOccurrence(2),
	}})
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := c.ContainerIP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	endpoint, err := c.PortEndpoint(ctx, "2376/tcp", "tcp")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cert := func(name string) string {
		r, err := c.CopyFileFromContainer(ctx, "/certs/client/"+name)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		data, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cli, err := client.NewClientWithOpts(client.WithHost(endpoint), client.WithTLSClientConfig(cert("ca.pem"), cert("cert.pem"), cert("key.pem")), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	return cli, addr
}

type racingNodeUpdate struct {
	docker.Engine
	manager   *client.Client
	beforeSet func()
}

func (e *racingNodeUpdate) NodeSetLabel(ctx context.Context, id, key, value string) error {
	if e.beforeSet == nil {
		return e.Engine.NodeSetLabel(ctx, id, key, value)
	}
	n, _, err := e.manager.NodeInspectWithRaw(ctx, id)
	if err != nil {
		return err
	}
	e.beforeSet()
	if n.Spec.Labels == nil {
		n.Spec.Labels = map[string]string{}
	}
	n.Spec.Labels[key] = value
	return e.manager.NodeUpdate(ctx, id, n.Version, n.Spec)
}

func TestPlacementSwarm(t *testing.T) {
	if os.Getenv("KRILL_PLACEMENT_FIXTURE") != "isolated-dind" {
		t.Skip("requires two disposable privileged DinD containers")
	}
	ctx := t.Context()
	nw, err := network.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := nw.Remove(context.Background()); err != nil {
			t.Error(err)
		}
	})
	mgr, addr := placementDaemon(t, nw.Name)
	worker, workerAddr := placementDaemon(t, nw.Name)
	managerID, err := mgr.SwarmInit(ctx, swarm.InitRequest{ListenAddr: "0.0.0.0:2377", AdvertiseAddr: addr})
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := mgr.SwarmInspect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.SwarmJoin(ctx, swarm.JoinRequest{ListenAddr: "0.0.0.0:2377", AdvertiseAddr: workerAddr, RemoteAddrs: []string{addr + ":2377"}, JoinToken: cluster.JoinTokens.Worker}); err != nil {
		t.Fatal("worker join failed")
	}
	eng := &racingNodeUpdate{Engine: docker.EngineForClient(mgr), manager: mgr}
	f := placementServer(t, eng)
	id := i64(f.id)
	key := "krill.place." + id
	read := func() placementWire { return placementRequest(t, f, f.operator, id, "", 200) }
	var workerID string
	for until := time.Now().Add(20 * time.Second); workerID == ""; {
		nodes, err := eng.Nodes(ctx)
		if err != nil || time.Now().After(until) {
			t.Fatal("worker not ready", err)
		}
		for _, n := range nodes {
			if n.Role == "worker" && n.State == "ready" {
				workerID = n.ID
			}
		}
		if workerID == "" {
			time.Sleep(100 * time.Millisecond)
		}
	}
	const other = "krill.place.9999"
	if err := eng.NodeSetLabel(ctx, managerID, other, "1"); err != nil {
		t.Fatal(err)
	}
	check := func(manager, worker string) {
		t.Helper()
		for node, want := range map[string]string{managerID: manager, workerID: worker} {
			n, _, err := mgr.NodeInspectWithRaw(ctx, node)
			if err != nil || n.Spec.Labels[key] != want || node == managerID && n.Spec.Labels[other] != "1" {
				t.Fatalf("unexpected node labels on %s: %v", node, err)
			}
		}
	}
	check("", "")
	// The worker joined Swarm directly and has no cluster_nodes row.
	f.request(t, f.operator, "volumes", draft(f.revision(t), `"action":"add","name":"data","mount_path":"/data","owner":"1000"`), 409)
	before := read()
	if len(before.Eligible) != 2 {
		t.Fatal("expected two choices")
	}
	pin := fmt.Sprintf(`"mode":"pin","node_ids":[%q]`, managerID)
	placementRequest(t, f, f.operator, id, draft(before.Revision, pin), 200)
	check("1", "")
	if r := postForm(t, f.Config.Handler, f.ui+"/volumes", f.cookie, url.Values{"name": {"data"}, "mount_path": {"/data"}, "owner": {"1000"}}); hasErrFlash(r) {
		t.Fatal("cannot set owner on pin")
	}
	anyMode := `"mode":"any","node_ids":[]`
	placementRequest(t, f, f.operator, id, draft(read().Revision, anyMode), 409)
	check("1", "")
	vols, err := f.q.ListVolumesByApplication(ctx, f.id)
	if err != nil || len(vols) != 1 {
		t.Fatal("volume not saved", err)
	}
	if r := postForm(t, f.Config.Handler, f.ui+"/volumes/"+i64(vols[0].ID)+"/owner", f.cookie, url.Values{"owner": {""}}); hasErrFlash(r) {
		t.Fatal("cannot clear owner")
	}
	global := fmt.Sprintf(`"mode":"global","node_ids":[%q]`, workerID)
	eng.beforeSet = func() {
		r := postForm(t, f.Config.Handler, f.ui+"/placement", f.cookie, url.Values{"placement_mode": {"any"}})
		if !hasErrFlash(r) {
			t.Error("UI raced label sync")
		}
		if err := eng.Engine.NodeSetLabel(ctx, workerID, "fixture", "1"); err != nil {
			t.Error(err)
		}
	}
	failed := placementRequest(t, f, f.operator, id, draft(read().Revision, global), 200)
	if failed.Sync.Status != "partial" || !slices.Equal(failed.Sync.Failed, []string{workerID}) || read().Mode != "global" {
		t.Fatal("missing partial result")
	}
	check("", "")
	eng.beforeSet = nil
	placementRequest(t, f, f.operator, id, draft(failed.Revision, global), 200)
	check("", "1")
	placementRequest(t, f, f.operator, id, draft(read().Revision, anyMode), 200)
	check("", "")
	last := read()
	if err := worker.SwarmLeave(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := eng.NodeRemove(ctx, workerID, true); err != nil {
		t.Fatal(err)
	}
	placementRequest(t, f, f.operator, id, draft(last.Revision, global), 409)
	if after := read(); after.Mode != "any" || len(after.Eligible) != 1 {
		t.Fatal(after)
	}
	if rows, err := f.q.ListDeploymentSummariesByApplication(ctx, f.id); err != nil || len(rows) != 0 {
		t.Fatal("unexpected deploy", err)
	}
}
