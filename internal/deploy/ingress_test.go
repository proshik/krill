package deploy

import (
	"context"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/swarm"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/oplock"
)

func TestIngressImageCarriesVerifiedReleaseNotSavedDraft(t *testing.T) {
	ctx := t.Context()
	q, st, d, _, appID := releaseFixture(t)
	prior := d.Enqueue(appID, TriggerManual)
	runReleaseJob(t, d, prior)
	old, err := st.LoadRelease(ctx, appID, prior)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.UpdateApplicationEnvClassified(ctx, db.UpdateApplicationEnvClassifiedParams{ID: appID, EnvText: "PUBLIC=draft", EnvPublicKeys: []string{"PUBLIC"}}); err != nil {
		t.Fatal(err)
	}
	row, err := q.CreateDeployment(ctx, db.CreateDeploymentParams{ApplicationID: appID, Trigger: TriggerManual})
	if err != nil {
		t.Fatal(err)
	}
	image := "sha256:" + strings.Repeat("a", 64)
	if err := q.UpdateApplicationImage(ctx, db.UpdateApplicationImageParams{ID: appID, Image: "nginx", Tag: "next"}); err != nil {
		t.Fatal(err)
	}
	task := swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: image, Env: []string{"TOKEN=old-secret", "PUBLIC=one"}},
		RestartPolicy: &swarm.RestartPolicy{Condition: swarm.RestartPolicyConditionAny},
		Resources:     &swarm.ResourceRequirements{Limits: &swarm.Limit{MemoryBytes: old.MemoryLimitBytes, NanoCPUs: old.NanoCPUs}}}
	if err := st.FinishIngressImage(ctx, row.ID, appID, "nginx", "next", image, prior, old.Image, old.Image, 80, task); err != nil {
		t.Fatal(err)
	}
	next, err := st.LoadRelease(ctx, appID, row.ID)
	if err != nil || next.Image != image || next.Runtime.Tag != "next" || next.Runtime.EnvText != old.Runtime.EnvText {
		t.Fatal("successful handoff did not retain the verified predecessor runtime in its confirmed release")
	}
	changes := d.PendingChanges(ctx, []int64{appID})[appID]
	if !changes.Has(SectionEnv) || !changes.CanApply {
		t.Fatal("the saved environment draft is not shown as pending on the immutable deployment")
	}
	drift, err := q.CreateDeployment(ctx, db.CreateDeploymentParams{ApplicationID: appID, Trigger: TriggerManual})
	if err != nil {
		t.Fatal(err)
	}
	task.ContainerSpec.Env = []string{"PUBLIC=unrecorded"}
	if err := st.FinishIngressImage(ctx, drift.ID, appID, "nginx", "next", image, prior, old.Image, old.Image, 80, task); err != nil {
		t.Fatal(err)
	}
	if _, err := st.LoadRelease(ctx, appID, drift.ID); err == nil {
		t.Fatal("unrecorded runtime became a rollback target")
	}
	fp, found, err := st.DeploymentAppliedConfig(ctx, drift.ID)
	if err != nil || !found || fp.Sections[SectionEnv] != "" {
		t.Fatal("unrecorded environment should remain unknown")
	}
}

type ingressTestHook struct {
	port    int32
	applied bool
	fenced  bool
}

func (h *ingressTestHook) BeginIngressApply(_ context.Context, org, app, rev int64, port int32, _, _ string) (map[string]string, func(bool), error) {
	h.port = port
	return docker.IngressTaskLabels(org, app, uint16(port), "test-revision"), func(ok bool) { h.applied = ok }, nil
}

func (h *ingressTestHook) IngressStop(_ int64) { h.fenced = true }

func TestIngressPreparationOnlyStampsManualDeployment(t *testing.T) {
	engine := &mockEngine{}
	store := newFakeStore(imageApp())
	d := newDeployer(engine, &mockBuilder{}, store)
	d.SetIngressPreparation(func(_ context.Context, org, app, rev int64, port int32, _ docker.ServiceSpec) (map[string]string, error) {
		return docker.IngressTaskLabels(org, app, uint16(port), "prepared"), nil
	})
	d.Start(t.Context())
	defer d.Stop()
	for i, tt := range []struct{ trigger, revision string }{
		{TriggerManual, "prepared"},
		{TriggerWebhook, ""},
		{TriggerAPI, ""},
	} {
		id := d.Enqueue(1, tt.trigger)
		if id == 0 {
			t.Fatalf("could not enqueue %s deployment", tt.trigger)
		}
		waitFor(t, func() bool { return store.depStatus(id) == "done" })
		if got := engine.deployed[i].ContainerLabels["krill.ingress.revision"]; got != tt.revision {
			t.Fatalf("%s deployment revision = %q, want %q", tt.trigger, got, tt.revision)
		}
	}
}

func TestIngressApplyStampsTaskOnlyAndStopFencesBeforeScale(t *testing.T) {
	engine := &mockEngine{}
	d := New(engine, nil, nil, nil, "base")
	app := App{ID: 12, OrgID: 7, Port: 8191, Network: "krill-org-7", ContainerLabels: map[string]string{"krill.app.log": "1"}}
	if err := d.applyApp(t.Context(), app, 51, "fixture:one", true); err != nil {
		t.Fatal(err)
	}
	hook := new(ingressTestHook)
	d.SetIngress(hook)
	if err := d.applyApp(t.Context(), app, 52, "fixture:one", true); err != nil {
		t.Fatal(err)
	}
	ordinary, candidate := engine.deployed[0], engine.deployed[1]
	if !hook.applied || hook.port != 8191 || ordinary.ContainerLabels["krill.ingress.port"] != "" || app.ContainerLabels["krill.ingress.port"] != "" ||
		candidate.ContainerLabels["krill.ingress.port"] != "8191" || candidate.ContainerLabels["krill.app.log"] != "1" || candidate.Labels["krill.ingress.port"] != "" {
		t.Fatalf("wrong applied metadata: ordinary=%+v candidate=%+v", ordinary.ContainerLabels, candidate.ContainerLabels)
	}
	if _, err := d.StopApp(t.Context(), app.ID, "fixture", func(context.Context) error {
		if !hook.fenced {
			t.Error("service scale ran before the helper fence")
		}
		if oplock.TryAcquire(oplock.AppRouting(app.ID)) {
			oplock.Release(oplock.AppRouting(app.ID))
			t.Error("Stop did not serialize the fence and scale under AppRouting")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
