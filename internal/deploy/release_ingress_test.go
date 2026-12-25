package deploy

import (
	"context"
	"errors"
	"strconv"
	"testing"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
)

func TestAPIReleaseActionsKeepIngressCandidatePreparation(t *testing.T) {
	q, _, d, engine, appID := releaseFixture(t)
	d.SetIngressPreparation(func(_ context.Context, _, _, rev int64, _ int32, _ docker.ServiceSpec) (map[string]string, error) {
		return map[string]string{"test.release.revision": strconv.FormatInt(rev, 10)}, nil
	})
	first, err := d.EnqueueErr(appID, TriggerAPI)
	if err != nil {
		t.Fatal(err)
	}
	runReleaseJob(t, d, first)
	requireDeployment(t, q, first, "done")
	if got := engine.deployed[0].ContainerLabels["test.release.revision"]; got != "" {
		t.Fatal("ordinary API deploy unexpectedly prepared ingress")
	}
	if err := q.UpdateApplicationEnv(t.Context(), db.UpdateApplicationEnvParams{ID: appID, EnvText: "PUBLIC=changed"}); err != nil {
		t.Fatal(err)
	}
	applied, err := d.EnqueueApplySettingsIfLatest(t.Context(), appID, first)
	if err != nil {
		t.Fatal(err)
	}
	runReleaseJob(t, d, applied)
	requireDeployment(t, q, applied, "done")
	rollback, err := d.EnqueueRollbackIfLatest(t.Context(), appID, first, applied)
	if err != nil {
		t.Fatal(err)
	}
	runReleaseJob(t, d, rollback)
	requireDeployment(t, q, rollback, "done")
	for i, id := range []int64{applied, rollback} {
		if got := engine.deployed[i+1].ContainerLabels["test.release.revision"]; got != strconv.FormatInt(id, 10) {
			t.Fatalf("deployment %d: missing ingress candidate revision, got %q", id, got)
		}
	}
}

type releaseShutdownStore struct {
	*DBStore
	beforeCheck func()
}

func (s releaseShutdownStore) DeploymentHeadMatches(ctx context.Context, appID, expectedID int64) (bool, error) {
	s.beforeCheck()
	return s.DBStore.DeploymentHeadMatches(ctx, appID, expectedID)
}

func TestShutdownDuringAdmissionDoesNotConsumeDeploymentHead(t *testing.T) {
	q, st, d, _, appID := releaseFixture(t)
	d.store = releaseShutdownStore{DBStore: st, beforeCheck: d.Stop}
	var empty int64
	id, err := d.enqueue(appID, TriggerAPI, job{expectedLatest: &empty})
	if id != 0 || !errors.Is(err, ErrDeployerStopped) {
		t.Fatalf("shutdown refusal = (%d, %v)", id, err)
	}
	rows, err := q.ListAgentDeploymentSummaries(t.Context(), appID)
	if err != nil || len(rows) != 0 {
		t.Fatalf("shutdown consumed the empty head: rows=%d, err=%v", len(rows), err)
	}
}
