//go:build integration

package server_test

import (
	"context"
	"os"
	"testing"

	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"
	"github.com/proshik/krill/internal/docker"
)

// The isolated daemon has a preloaded image but no registry.
type offlineResourcesEngine struct {
	docker.Engine
	docker.ReleaseValidator
	imageID string
}

func (e offlineResourcesEngine) ResolveDigest(context.Context, string, string) (string, error) {
	return e.imageID, nil
}

func TestResourcesApplySwarm(t *testing.T) {
	if os.Getenv("KRILL_RESOURCES_FIXTURE") != "isolated-dind" {
		t.Skip("requires a disposable nested Swarm with nginx:alpine loaded")
	}
	if _, err := os.Stat("/.dockerenv"); err != nil || os.Getenv("DOCKER_HOST") != "unix:///var/run/docker.sock" {
		t.Fatal("expected nested Docker socket")
	}
	ctx := t.Context()
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	info, err := cli.Info(ctx)
	if err != nil || info.Name != "krill-resources-dind" {
		t.Fatal("wrong Docker daemon", err)
	}
	img, _, err := cli.ImageInspectWithRaw(ctx, "nginx:alpine")
	if err != nil {
		t.Fatal(err)
	}
	eng, err := docker.NewEngine("")
	if err != nil {
		t.Fatal(err)
	}
	if created, err := eng.NetworkEnsure(ctx, "resources-test"); err != nil || !created {
		t.Fatal("expected a fresh Swarm", err)
	}
	var version uint64
	checkResourcesApply(t, offlineResourcesEngine{eng, eng.(docker.ReleaseValidator), img.ID}, func(id int64, applied bool) {
		svc, _, err := cli.ServiceInspectWithRaw(ctx, docker.ServiceName(id), swarm.ServiceInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		limits := svc.Spec.TaskTemplate.Resources.Limits
		restart := svc.Spec.TaskTemplate.RestartPolicy
		replicas := *svc.Spec.Mode.Replicated.Replicas
		t.Logf("applied=%t version=%d replicas=%d bytes=%d nanoCPUs=%d restart=%s", applied, svc.Version.Index, replicas, limits.MemoryBytes, limits.NanoCPUs, restart.Condition)
		if limits.MemoryBytes != 64<<20 {
			t.Fatal("wrong memory limit")
		}
		if !applied {
			if version != 0 && version != svc.Version.Index || replicas != 1 || limits.NanoCPUs != 0 || restart.Condition != "any" {
				t.Fatal("draft changed Swarm")
			}
			version = svc.Version.Index
		} else if replicas != 2 || limits.NanoCPUs != 500000000 || restart.Condition != "on-failure" || restart.MaxAttempts == nil || *restart.MaxAttempts != 3 {
			t.Fatal("wrong applied service spec")
		}
	})
}
