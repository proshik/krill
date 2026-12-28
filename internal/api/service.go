package api

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/link"
)

// Service holds the agent-facing API operations (app/status/env/deploy/etc.).
// It knows nothing about HTTP or MCP: the REST adapter (Task 8) and the MCP
// adapter (Task 9) both call through these same methods and map the results
// (and the *Error values returned on failure) onto their own transport shape.
type Service struct {
	q                *db.Queries
	engine           docker.Engine
	dep              *deploy.Deployer
	envTx            deploy.ConfigTx
	ingressDeploy    func(context.Context, db.Application, string) (int64, error)
	ingressRead      installedIngressReader
	ingressLifecycle IngressLifecycle
	prov             Provisioner // creating operations; nil answers unavailable

	// Optional collaborators the server wires (SetAPI); each one missing
	// leaves its field out of an answer or its operation unavailable.
	instanceURL     func(context.Context) string
	stopping        context.Context // cancelled when Krill starts shutting down
	metricsInterval time.Duration
	memDefault      string // instance-wide default limits a deploy falls back to
	cpuDefault      string
	backups         Backups
	gateway         Gateway
	domains         domainProbe
	domainSettings  DomainSettingsBackend
	domainWriteLock func(context.Context) (func(), error)
	logWaits        chan struct{} // slots of the log waits running at once
	link            *link.Service
	egressGate      func(context.Context) error
}

// NewService wires a Service on top of the generated queries, the Docker
// engine and the deployer. Deploy logs are read from the deployments table,
// not from the live log hub, so the hub is deliberately not a dependency.
// engine may be nil in tests that only exercise resolution/tenancy/env — every
// docker-touching path checks for that and falls back to stored state.
func NewService(q *db.Queries, eng docker.Engine, dep *deploy.Deployer) *Service {
	return &Service{q: q, engine: eng, dep: dep, envTx: dep.WithConfigTx, domains: systemDomainProbe(), logWaits: make(chan struct{}, maxLogWaits)}
}

func (s *Service) SetEnvTransactions(run deploy.ConfigTx) { s.envTx = run }

func (s *Service) SetIngressDeploy(fn func(context.Context, db.Application, string) (int64, error)) {
	s.ingressDeploy = fn
}

// SetInstanceURL wires the installation's externally reachable base URL (the
// one webhook addresses use), reported by Whoami.
func (s *Service) SetInstanceURL(fn func(context.Context) string) { s.instanceURL = fn }

// SetStopping wires a context cancelled when Krill starts shutting down: a
// call waiting for a deployment or a log line ends then with what it has. An
// MCP tool runs on its session's context, which a shutdown does not end, so
// the request context alone is not enough.
func (s *Service) SetStopping(ctx context.Context) { s.stopping = ctx }

// SetMetricsInterval tells AppStatus how often the monitoring sampler
// records, so it can tell a current usage sample from a stale one.
func (s *Service) SetMetricsInterval(d time.Duration) { s.metricsInterval = d }

// SetResourceDefaults wires the instance-wide memory and CPU limits a deploy
// applies to an app without its own (KRILL_DEFAULT_MEMORY_LIMIT/_CPU_LIMIT).
// A value the deployer cannot parse is one it does not apply (it warns at
// startup and uses none), so it is not reported as a default either.
func (s *Service) SetResourceDefaults(mem, cpu string) {
	s.memDefault, s.cpuDefault = "", ""
	if mem = strings.TrimSpace(mem); mem != "" {
		if n, err := docker.ParseMemoryBytes(mem); err == nil && n > 0 {
			s.memDefault = mem
		}
	}
	if cpu = strings.TrimSpace(cpu); cpu != "" {
		if n, err := docker.ParseNanoCPUs(cpu); err == nil && n > 0 {
			s.cpuDefault = cpu
		}
	}
}

// SetBackups wires the backup services ListBackups and BackupNow use.
func (s *Service) SetBackups(b Backups) { s.backups = b }

// SetGateway wires what DomainStatus knows about Krill's own gateway.
func (s *Service) SetGateway(g Gateway) { s.gateway = g }

// waitDone is closed when a long wait must end early: Krill is shutting
// down. Nil (never closes) when no stopping context is wired.
func (s *Service) waitDone() <-chan struct{} {
	if s.stopping == nil {
		return nil
	}
	return s.stopping.Done()
}

// requireWrite is the single gate every mutating operation calls first.
func requireWrite(id Identity) error {
	if !id.CanWrite() {
		return Forbidden("this token is read-only, or its owner is no longer an admin of the organization")
	}
	return nil
}

// ValidAppRef checks the shape only, without looking up a tenant or application.
func ValidAppRef(ref string) bool {
	_, err := parseAppRef(0, ref)
	return err == nil
}

func parseAppRef(orgID int64, ref string) (db.LockResourceTargetsParams, error) {
	selector := db.LockResourceTargetsParams{OrgID: orgID}
	if n, err := strconv.ParseInt(ref, 10, 64); err == nil {
		selector.ByID, selector.AppID = true, n
		return selector, nil
	}
	parts := strings.SplitN(ref, "/", 4)
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" || !utf8.ValidString(ref) || strings.ContainsRune(ref, 0) {
		return selector, Invalid("expected a numeric application id or project/environment/app")
	}
	selector.ProjectName, selector.EnvName, selector.AppName = parts[0], parts[1], parts[2]
	return selector, nil
}

// resolveApp accepts either a numeric application id or a
// "project/environment/app" path, and verifies the whole org→project→env→app
// chain. A mismatch is reported as not_found, never forbidden: telling the
// caller an app exists in someone else's org turns id enumeration into recon.
func (s *Service) resolveApp(ctx context.Context, id Identity, ref string) (db.Application, error) {
	selector, err := parseAppRef(id.OrgID, ref)
	if err != nil {
		return db.Application{}, err
	}
	if selector.ByID {
		chain, err := s.q.GetApplicationChain(ctx, selector.AppID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return db.Application{}, fmt.Errorf("resolve application chain: %w", err)
		}
		if err != nil || chain.OrgID != selector.OrgID {
			return db.Application{}, NotFound(fmt.Sprintf("no application %q in this organization", ref))
		}
		app, err := s.q.GetApplication(ctx, selector.AppID)
		if errors.Is(err, pgx.ErrNoRows) {
			return db.Application{}, NotFound("application not found")
		}
		return app, err
	}
	matches, err := s.q.ApplicationsByExactPath(ctx, db.ApplicationsByExactPathParams{
		OrgID: selector.OrgID, ProjectName: selector.ProjectName, EnvName: selector.EnvName, AppName: selector.AppName,
	})
	if err != nil {
		return db.Application{}, fmt.Errorf("resolve application path: %w", err)
	}
	if err := checkAppMatches(len(matches)); err != nil {
		return db.Application{}, err
	}
	return matches[0], nil
}

func checkAppMatches(count int) error {
	switch count {
	case 0:
		return NotFound("application not found")
	case 1:
		return nil
	default:
		return Invalid("ambiguous application path; use the numeric application id")
	}
}
