package server_test

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/oplock"
	"github.com/proshik/krill/internal/secret"
)

type settlingPlacementEngine struct{ resourcesEngine }

func (*settlingPlacementEngine) Nodes(context.Context) ([]docker.SwarmNode, error) {
	return []docker.SwarmNode{readyNode("A")}, nil
}

func (e *settlingPlacementEngine) ServiceProgress(ctx context.Context, name string, baseline []string) (docker.ServiceProgress, error) {
	p, err := e.resourcesEngine.ServiceProgress(ctx, name, baseline)
	if spec := e.last.Load(); spec != nil && spec.Global {
		p.Global, p.Running = true, 0
	}
	return p, err
}

func TestPlacementApplyAndRollback(t *testing.T) {
	secret.Init("placement-test")
	t.Cleanup(func() { secret.Init("") })
	deploy.SetConvergeTimeout(20 * time.Millisecond)
	t.Cleanup(func() { deploy.SetConvergeTimeout(180 * time.Second) })
	eng := &settlingPlacementEngine{}
	f := placementServer(t, eng)
	first := f.dep.Enqueue(f.id, deploy.TriggerManual)
	waitDeployment(t, f.q, first, "done")
	read := func() placementWire { return placementRequest(t, f, f.operator, i64(f.id), "", 200) }
	f.request(t, f.operator, "placement", draft(read().Revision, `"mode":"global","node_ids":["A"]`), 200)
	if _, err := f.dep.EnqueueRollbackIfLatest(t.Context(), f.id, first, first); !errors.Is(err, deploy.ErrReleaseDrift) {
		t.Fatalf("rollback accepted placement drift: %v", err)
	}
	apply, err := f.dep.EnqueueApplySettingsIfLatest(t.Context(), f.id, first)
	if err != nil {
		t.Fatal(err)
	}
	for until := time.Now().Add(5 * time.Second); !f.dep.Settling(apply) || oplock.Held(oplock.AppPlacement(f.id)); {
		if time.Now().After(until) {
			t.Fatal("Apply did not enter background settle")
		}
		time.Sleep(10 * time.Millisecond)
	}
	spec := eng.last.Load()
	if !spec.Global || !slices.Contains(spec.Constraints, "node.labels.krill.place."+i64(f.id)+"==1") {
		t.Fatal("Apply lost placement constraint")
	}
	f.request(t, f.operator, "placement", draft(read().Revision, `"mode":"any","node_ids":[]`), 409)
	if rec := postForm(t, f.Config.Handler, f.ui+"/placement", f.cookie, url.Values{"placement_mode": {"any"}}); !hasErrFlash(rec) || read().Mode != "global" {
		t.Fatal("panel changed a settling placement")
	}
}
