package server_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"
)

type resourcesEngine struct {
	appDeployAPIEngine
	last atomic.Pointer[docker.ServiceSpec]
}

func (e *resourcesEngine) ServiceDeploy(ctx context.Context, spec docker.ServiceSpec) error {
	e.last.Store(&spec)
	return e.appDeployAPIEngine.ServiceDeploy(ctx, spec)
}

func TestResourcesApply(t *testing.T) {
	e := &resourcesEngine{}
	checkResourcesApply(t, e, func(_ int64, applied bool) {
		spec := e.last.Load()
		if spec == nil || spec.MemoryLimitBytes != 64<<20 {
			t.Fatal("expected the instance memory default")
		}
		if !applied {
			if e.updates.Load() != 1 || spec.NanoCPUs != 0 || spec.Replicas != 1 || spec.RestartCondition != "any" || spec.RestartMaxAttempts != 0 {
				t.Fatal("service changed before apply")
			}
		} else if e.updates.Load() != 2 || spec.NanoCPUs != 500000000 || spec.Replicas != 2 || spec.RestartCondition != "on-failure" || spec.RestartMaxAttempts != 3 {
			t.Fatal("apply did not send the saved resources to Docker")
		}
	})
}

func checkResourcesApply(t *testing.T, eng docker.Engine, inspect func(int64, bool)) {
	t.Helper()
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgs := org.NewService(q)
	hub := deploy.NewLogHub()
	dep := deploy.New(eng, noopBuilder{}, deploy.NewDBStore(q, pool), hub, "resources-test")
	dep.SetResourceDefaults(64<<20, 0)
	dep.Start(context.Background())
	defer dep.Stop()
	srv := server.New(config.Config{AgentAPIEnabled: true, DefaultMemoryLimit: "64m"}, auth.NewService(q), orgs, q, dep, eng, hub, nil)
	srv.SetAPI(api.NewAuthenticator(q, orgs), api.NewService(q, eng, dep))
	ts := httptest.NewServer(srv.Router())
	defer ts.Close()
	_, _, id := domainFixture(t, ts.Config.Handler, q, orgs, "resources.example.test")
	chain, err := q.GetApplicationChain(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	owner := mkUser(t, q, "operator@example.test")
	if _, err := q.CreateMember(ctx, db.CreateMemberParams{OrganizationID: chain.OrgID, UserID: owner, Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: owner, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	token := issueAPIToken(t, q, owner, chain.OrgID, api.LevelOperator)
	f := runtimeFixture{Server: ts, write: token}
	first := dep.Enqueue(id, "manual")
	waitDeployment(t, q, first, "done")
	inspect(id, false)
	f.request(t, token, "resources", draft(f.revision(t), `"cpu_limit":"0.5","memory_limit":"128m","replicas":2,"restart_condition":"on-failure","restart_max_attempts":3`), 200)
	f.request(t, token, "resources", draft(f.revision(t), `"memory_limit":""`), 200)
	pending := func(want ...string) {
		t.Helper()
		var cfg api.AppConfig
		if err := json.Unmarshal(f.request(t, token, "config", "", 200), &cfg); err != nil || !cfg.Pending.Known || !slices.Equal(cfg.Pending.Sections, want) || cfg.Resources.MemoryLimitSource != "default" || cfg.Resources.MemoryLimit != "64m" || cfg.Resources.CPULimit != "0.5" {
			t.Fatal("unexpected draft or pending state", cfg.Pending, err)
		}
	}
	pending("runtime")
	inspect(id, false)
	rec := provCall(t, ts.Config.Handler, token, "/api/v1/apps/"+i64(id)+"/apply-settings", `{"expected_latest_deployment_id":`+i64(first)+`}`)
	if rec.Code != 200 {
		t.Fatalf("Apply: %d %s", rec.Code, rec.Body)
	}
	var accepted api.DeployAccepted
	decodeInto(t, rec, &accepted)
	waitDeployment(t, q, accepted.DeploymentID, "done")
	inspect(id, true)
	pending()
}
