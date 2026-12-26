package templates

import (
	"bytes"
	"context"
	"strings"
	"testing"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/secret"
)

func TestSignalsRunningAfterFailure(t *testing.T) {
	deps := []db.ListDeploymentSummariesByApplicationRow{{ID: 2, Status: "error"}, {ID: 1, Status: "done"}}
	r, f, a, history := splitDeployments(deps)
	if r != nil || f == nil || f.ID != 2 || a == nil || a.ID != 1 || len(history) != 0 {
		t.Fatal("latest failure must not be hidden by service health")
	}
}

func TestSignalsCloneTakesPriorityOnRefresh(t *testing.T) {
	v := CanvasView{Cloned: true, SettingsURL: "/settings", Failing: &CanvasFailing{Name: "web", Href: "/apps/1"}}
	var buf bytes.Buffer
	if err := CanvasRefresh(v).Render(t.Context(), &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `href="/settings"`) || strings.Contains(buf.String(), `href="/apps/1"`) {
		t.Fatal("a failure must not replace the clone notice")
	}
}

// The card of the release that runs now offered "restore this release". Only
// older eligible releases may be rolled back to.
func TestDeploymentsListNoRollbackToActive(t *testing.T) {
	secret.Init("test-key")
	t.Cleanup(func() { secret.Init("") })
	c := AppCtx{
		Org:     db.Organization{ID: 1},
		Project: db.Project{ID: 2},
		Env:     db.Environment{ID: 3},
		App:     db.Application{ID: 4, Status: "running", SourceType: "image"},
		Role:    "owner",
	}
	deps := []db.ListDeploymentSummariesByApplicationRow{
		{ID: 12, Status: "done", RollbackEligible: true, ImageTag: "app:v2"},
		{ID: 11, Status: "done", RollbackEligible: true, ImageTag: "app:v1"},
	}
	var buf bytes.Buffer
	if err := DeploymentsList(c, deps).Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	if strings.Contains(html, "/deployments/12/rollback") {
		t.Error("the active release offers a rollback to itself")
	}
	if !strings.Contains(html, "/deployments/11/rollback") {
		t.Error("the older eligible release lost its rollback")
	}
}

// A stopped app keeps the restore on its last release: Start deploys the
// current settings again, so restoring is its only way back to that snapshot.
func TestDeploymentsListStoppedAppRestoresActive(t *testing.T) {
	secret.Init("test-key")
	t.Cleanup(func() { secret.Init("") })
	c := AppCtx{
		Org: db.Organization{ID: 1}, Project: db.Project{ID: 2}, Env: db.Environment{ID: 3},
		App:  db.Application{ID: 4, Status: "idle", SourceType: "image"},
		Role: "owner",
	}
	deps := []db.ListDeploymentSummariesByApplicationRow{{ID: 12, Status: "done", RollbackEligible: true, ImageTag: "app:v2"}}
	var buf bytes.Buffer
	if err := DeploymentsList(c, deps).Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "/deployments/12/rollback") {
		t.Error("a stopped app's only release must stay restorable")
	}
}
