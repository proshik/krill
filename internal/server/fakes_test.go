package server_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/backup"
	"github.com/proshik/krill/internal/builder"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/dbservice"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/hostshare"
	"github.com/proshik/krill/internal/observability"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"

	"github.com/jackc/pgx/v5/pgxpool"
)

// noopEngine is a docker.Engine that does nothing and always reports a single
// healthy task, so deploys converge instantly in handler tests.
type noopEngine struct{}

func (noopEngine) NetworkEnsure(context.Context, string) (bool, error)     { return false, nil }
func (noopEngine) NetworkRemove(context.Context, string) error             { return nil }
func (noopEngine) ServiceDeploy(context.Context, docker.ServiceSpec) error { return nil }
func (noopEngine) ServiceRemove(context.Context, string) error             { return nil }
func (noopEngine) ServiceState(context.Context, string) (docker.ServiceState, error) {
	return docker.ServiceState{Found: true, Running: 1, Desired: 1}, nil
}
func (noopEngine) ServiceProgress(context.Context, string, []string) (docker.ServiceProgress, error) {
	return docker.ServiceProgress{Found: true, Running: 1, Desired: 1}, nil
}
func (noopEngine) ServiceStates(_ context.Context, names []string) (map[string]docker.ServiceState, error) {
	m := map[string]docker.ServiceState{}
	for _, n := range names {
		m[n] = docker.ServiceState{Found: true, Running: 1, Desired: 1}
	}
	return m, nil
}
func (noopEngine) ServiceLogs(context.Context, string, bool, int) (io.ReadCloser, error) {
	return nil, nil
}
func (noopEngine) ServiceScale(context.Context, string, uint64) error { return nil }
func (noopEngine) ServiceRestart(context.Context, string) error       { return nil }
func (noopEngine) ImagePull(context.Context, string, io.Writer) error { return nil }
func (noopEngine) VolumeRemove(context.Context, string) error         { return nil }
func (noopEngine) VolumeArchive(context.Context, string, io.Writer, string) error {
	return nil
}
func (noopEngine) VolumeRestore(context.Context, string, io.Reader, string) error {
	return nil
}
func (noopEngine) VolumeRemoveOn(context.Context, string, string) error { return nil }
func (noopEngine) VolumeExistsOn(context.Context, string, string) (bool, error) {
	return false, nil
}
func (noopEngine) VolumeChown(context.Context, string, int, int, string) error { return nil }
func (noopEngine) ServiceUpdateLabels(context.Context, string, map[string]string) error {
	return nil
}
func (noopEngine) ServiceLabels(context.Context, string) (map[string]string, bool, error) {
	return nil, false, nil
}
func (noopEngine) Exec(context.Context, string, []string, []string, io.Reader, io.Writer) error {
	return nil
}
func (noopEngine) ExecInteractive(context.Context, string, []string) (docker.ExecSession, error) {
	return nil, errors.New("exec not supported")
}
func (noopEngine) RegistryCheck(context.Context, string, string, string) error { return nil }
func (noopEngine) ListContainerStats(context.Context) ([]docker.ContainerStat, error) {
	return nil, nil
}
func (noopEngine) NodeInfo(context.Context) (docker.NodeInfo, error)         { return docker.NodeInfo{}, nil }
func (noopEngine) Nodes(context.Context) ([]docker.SwarmNode, error)         { return nil, nil }
func (noopEngine) NodeSetAvailability(context.Context, string, string) error { return nil }
func (noopEngine) NodeRemove(context.Context, string, bool) error            { return nil }
func (noopEngine) SwarmWorkerToken(context.Context) (string, error)          { return "", nil }
func (noopEngine) ServiceTasks(context.Context, string) ([]docker.TaskPlacement, error) {
	return []docker.TaskPlacement{{ID: "t1", State: "running", Desired: "running"}}, nil
}
func (noopEngine) Tasks(context.Context) ([]docker.TaskInfo, error)           { return nil, nil }
func (noopEngine) NodeSetLabel(context.Context, string, string, string) error { return nil }
func (noopEngine) NodeDeleteLabel(context.Context, string, string) error      { return nil }
func (noopEngine) ResolveDigest(_ context.Context, ref, _ string) (string, error) {
	return ref, nil // tests don't hit a registry; pass the ref through unchanged
}

type noopBuilder struct{}

func (noopBuilder) Build(_ context.Context, _ builder.BuildRequest, _ io.Writer) (builder.BuildResult, error) {
	return builder.BuildResult{}, nil
}

// newNodeServer is like newServer but wires a noopEngine (so addNode/removeNode
// can reach their success paths without a real docker daemon) and a fake
// observability controller, so a test can assert a cluster-node change
// triggers a reconcile pass (see internal/server/node_handlers.go).
func newNodeServer(t *testing.T) (http.Handler, *db.Queries, *org.Service, *fakeObsCtl) {
	t.Helper()
	return newNodeServerWithEngine(t, noopEngine{})
}

// newNodeServerWithEngine is newNodeServer with an injectable engine, for a
// test that needs setNodeLabel/addNode/removeNode's engine.Nodes-backed
// existence check to actually find the node being mutated (noopEngine.Nodes
// always reports none).
func newNodeServerWithEngine(t *testing.T, eng docker.Engine) (http.Handler, *db.Queries, *org.Service, *fakeObsCtl) {
	t.Helper()
	srv, q, orgSvc, obs := newNodeServerSrv(t, eng)
	return srv.Router(), q, orgSvc, obs
}

// newNodeServerSrv is newNodeServerWithEngine returning the Server itself, for
// a test that needs to hold one of its locks.
func newNodeServerSrv(t *testing.T, eng docker.Engine) (*server.Server, *db.Queries, *org.Service, *fakeObsCtl) {
	t.Helper()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgSvc := org.NewService(q)
	cfg := config.Config{BaseDomain: "127-0-0-1.sslip.io", Network: "krill-net", AllowPrivateEgress: true}
	hub := deploy.NewLogHub()
	dbSvc := dbservice.New(eng, dbservice.NewDBStore(q), hub, "krill-net")
	srv := server.New(cfg, auth.NewService(q), orgSvc, q, nil, eng, hub, dbSvc)
	srv.SetHostShare(hostshare.NewStore(pool))
	srv.SetBackups(backup.New(nil, backup.NewDBStore(q), true), func() {})
	obs := &fakeObsCtl{}
	srv.SetObservability(obs, func(context.Context, observability.Settings) observability.Report { return observability.Report{} })
	return srv, q, orgSvc, obs
}

// newDeployServer is like newServer but wires a real deployer with a no-op
// engine/builder, so the deploy/reload/rebuild success paths are exercisable.
// The returned pool is the same connection the server/queries use, for tests
// that need to poke rows sqlc has no typed query for (e.g. legacy columns).
func newDeployServer(t *testing.T) (http.Handler, *db.Queries, *org.Service, *pgxpool.Pool) {
	t.Helper()
	return newDeployServerWithTokens(t, nil)
}

// newDeployServerWithTokens is newDeployServer with an injectable
// api.TokenStore behind the API authenticator, so a test can make the token
// LOOKUP fail (standing in for "Postgres is down") independently of the token
// being valid. nil uses the real queries, i.e. exactly newDeployServer.
func newDeployServerWithTokens(t *testing.T, tokens api.TokenStore) (http.Handler, *db.Queries, *org.Service, *pgxpool.Pool) {
	t.Helper()
	h, q, orgSvc, pool, _ := buildDeployServer(t, tokens, noopEngine{})
	return h, q, orgSvc, pool
}

// newDeployServerWithDeployer is newDeployServer that also hands back the
// deployer, so a test can tune it (e.g. the per-organization in-flight cap).
func newDeployServerWithDeployer(t *testing.T) (http.Handler, *db.Queries, *org.Service, *deploy.Deployer) {
	t.Helper()
	h, q, orgSvc, _, dep := buildDeployServer(t, nil, noopEngine{})
	return h, q, orgSvc, dep
}

// stoppedEngine is noopEngine whose app services are all scaled to zero.
type stoppedEngine struct{ noopEngine }

func (stoppedEngine) ServiceState(context.Context, string) (docker.ServiceState, error) {
	return docker.ServiceState{Found: true, Desired: 0}, nil
}

func (stoppedEngine) ServiceTasks(context.Context, string) ([]docker.TaskPlacement, error) {
	return nil, nil
}

// newStoppedAppServer is newDeployServer over an engine reporting every
// service stopped.
func newStoppedAppServer(t *testing.T) (http.Handler, *db.Queries, *org.Service) {
	t.Helper()
	h, q, orgSvc, _, _ := buildDeployServer(t, nil, stoppedEngine{})
	return h, q, orgSvc
}

func buildDeployServer(t *testing.T, tokens api.TokenStore, eng docker.Engine) (http.Handler, *db.Queries, *org.Service, *pgxpool.Pool, *deploy.Deployer) {
	t.Helper()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgSvc := org.NewService(q)
	cfg := config.Config{BaseDomain: "127-0-0-1.sslip.io", Network: "krill-net", AllowPrivateEgress: true}
	hub := deploy.NewLogHub()
	dep := deploy.New(eng, noopBuilder{}, deploy.NewDBStore(q, pool), hub, "krill-net")
	dep.Start(context.Background())
	t.Cleanup(dep.Stop)
	dbSvc := dbservice.New(eng, dbservice.NewDBStore(q), hub, "krill-net")
	srv := server.New(cfg, auth.NewService(q), orgSvc, q, dep, eng, hub, dbSvc)
	srv.SetHostShare(hostshare.NewStore(pool))
	srv.SetBackups(backup.New(nil, backup.NewDBStore(q), true), func() {})
	var tokenStore api.TokenStore = q
	if tokens != nil {
		tokenStore = tokens
	}
	srv.SetAPI(api.NewAuthenticator(tokenStore, orgSvc), api.NewService(q, eng, dep))
	return srv.Router(), q, orgSvc, pool, dep
}
