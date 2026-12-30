package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/swarm"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/proshik/krill/internal/appmetrics"
	"github.com/proshik/krill/internal/builder"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/dbservice/drivers"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/envtext"
	"github.com/proshik/krill/internal/observability"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/traefik"
)

// DBStore implements Store on top of sqlc queries.
type DBStore struct {
	q    *db.Queries
	pool *pgxpool.Pool
}

func NewDBStore(q *db.Queries, pools ...*pgxpool.Pool) *DBStore {
	s := &DBStore{q: q}
	if len(pools) > 0 {
		s.pool = pools[0]
	}
	return s
}

func (s *DBStore) DeploymentHeadMatches(ctx context.Context, appID, expectedID int64) (bool, error) {
	return s.q.DeploymentHeadMatches(ctx, db.DeploymentHeadMatchesParams{AppID: appID, ExpectedID: expectedID})
}

// ErrCredentialHostMismatch guards against a credential being handed to a host
// it was not registered for: git answers an askpass prompt for ANY host, so an
// app pointed at attacker.example would otherwise hand over another admin's PAT.
var ErrCredentialHostMismatch = errors.New("credential host does not match the target host")

func checkGitCredentialHost(gitURL, credHost string) error {
	h, err := builder.HostOf(gitURL)
	if err != nil {
		return err
	}
	want := builder.NormalizeHost(credHost)
	if want == "" {
		// Fail CLOSED: an empty/unusable stored host is not "nothing to
		// check against" — it must never be treated as a pass, or a
		// credential with a broken stored host would be handed to any host.
		return fmt.Errorf("%w: stored credential host %q is empty or unusable", ErrCredentialHostMismatch, credHost)
	}
	if want != h {
		return fmt.Errorf("%w: credential is registered for %q, repository is on %q", ErrCredentialHostMismatch, want, h)
	}
	return nil
}

func checkRegistryHost(image, registryURL string) error {
	// Canonicalize both sides: Docker Hub answers to several names, and a
	// hostless image (which ImageHost maps to docker.io) paired with a stored
	// "index.docker.io" or "registry-1.docker.io" is the same registry.
	h := docker.CanonicalRegistryHost(docker.ImageHost(image))
	want := docker.CanonicalRegistryHost(builder.NormalizeHost(docker.RegistryHost(registryURL)))
	if want == "" {
		// Same fail-closed rule as checkGitCredentialHost: an unusable stored
		// registry host must reject, not silently skip the check.
		return fmt.Errorf("%w: stored registry host %q is empty or unusable", ErrCredentialHostMismatch, registryURL)
	}
	if want != h {
		return fmt.Errorf("%w: registry is %q, image is on %q", ErrCredentialHostMismatch, want, h)
	}
	return nil
}

// Placement reads only scheduling metadata: a future draft's credentials must
// not invalidate a captured deployment. Keep normalization equal to getApplication.
func (s *DBStore) Placement(ctx context.Context, id int64) (string, []string, error) {
	row, err := s.q.GetApplicationPlacement(ctx, id)
	if err != nil {
		return "", nil, err
	}
	return row.PlacementMode, splitCSV(row.PlacementNodes), nil
}

func (s *DBStore) GetApplication(ctx context.Context, id int64) (App, error) {
	return s.getApplication(ctx, id, ImageRef{})
}

// getApplication loads an app for deployment. A non-zero ref replaces the
// row's image and tag of an image app BEFORE anything reads them, so the
// registry-host check below runs against the image this deploy actually pulls
// rather than the one the row happens to hold.
func (s *DBStore) getApplication(ctx context.Context, id int64, ref ImageRef) (App, error) {
	if s.pool != nil {
		tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			return App{}, err
		}
		defer tx.Rollback(ctx)
		view := &DBStore{q: s.q.WithTx(tx)}
		a, err := view.getApplication(ctx, id, ref)
		if err != nil {
			return App{}, err
		}
		return a, tx.Commit(ctx)
	}

	a, err := s.q.GetApplication(ctx, id)
	if err != nil {
		return App{}, err
	}
	if ref.Tag != "" && a.SourceType == "image" {
		a.Image, a.Tag = ref.Image, ref.Tag
	}
	if ref.Git != nil && a.SourceType == "dockerfile" {
		a.GitUrl, a.GitBranch, a.DockerfilePath = ref.Git.URL, ref.Git.Branch, ref.Git.Dockerfile
	}
	doms, derr := s.q.ListDomainsByApplication(ctx, a.ID)
	if derr != nil {
		return App{}, derr
	}
	out := App{
		ID:               a.ID,
		Name:             a.Name,
		PredeployCommand: a.PredeployCommand,
		Image:            a.Image,
		Tag:              a.Tag,
		Domain:           a.Domain,
		Port:             a.Port,
		Env:              parseEnvText(a.EnvText),
		SourceType:       a.SourceType,
		GitURL:           a.GitUrl,
		GitBranch:        a.GitBranch,
		DockerfilePath:   a.DockerfilePath,
		Args:             docker.SplitCommand(strDeref(a.Command)),
	}
	out.Runtime = runtimeSettings(a)
	out.Domains = TraefikDomains(doms)
	netName, err := s.q.GetOrganizationNetworkByApp(ctx, a.ID)
	if err != nil {
		return App{}, err
	}
	out.Network = netName
	egress, err := s.q.ListAppLinkEgress(ctx, a.ID)
	if err != nil {
		return App{}, fmt.Errorf("read the app's link egress: %w", err)
	}
	for _, e := range egress {
		out.LinkEgress = append(out.LinkEgress, net.JoinHostPort(e.Host, strconv.Itoa(int(e.Port))))
	}
	ident, err := s.q.GetApplicationIdentity(ctx, a.ID)
	if err != nil {
		return App{}, err
	}
	out.OrgID = ident.OrgID
	out.ContainerLabels = observability.ContainerLabels(observability.AppIdentity{
		OrgID: ident.OrgID, Org: ident.OrgName, Project: ident.ProjectName, Env: ident.EnvName,
		AppID: a.ID, App: a.Name,
	})
	out.Replicas = uint64(a.Replicas)
	out.RestartCondition = a.RestartCondition
	out.RestartMaxAttempts = uint64(a.RestartMaxAttempts)
	out.PlacementMode = a.PlacementMode
	out.PlacementNodes = splitCSV(a.PlacementNodes)
	if mb, err := docker.ParseMemoryBytes(strDeref(a.MemoryLimit)); err == nil {
		out.MemoryLimitBytes = mb
	} else {
		slog.Warn("advanced: invalid stored memory_limit", "app", a.ID, "value", strDeref(a.MemoryLimit), "err", err)
	}
	if nc, err := docker.ParseNanoCPUs(strDeref(a.CpuLimit)); err == nil {
		out.NanoCPUs = nc
	} else {
		slog.Warn("advanced: invalid stored cpu_limit", "app", a.ID, "value", strDeref(a.CpuLimit), "err", err)
	}
	out.Healthcheck = buildHealthcheck(a)
	if a.RegistryID != nil && !strings.HasPrefix(ref.CredentialImage, "sha256:") {
		if reg, rerr := s.q.GetRegistry(ctx, *a.RegistryID); rerr == nil {
			if herr := checkRegistryHost(registryImage(a.Image, ref), reg.RegistryUrl); herr != nil {
				return App{}, herr
			}
			pw, derr := secret.Dec(reg.Password)
			if derr != nil {
				return App{}, fmt.Errorf("registry %d password: %w", reg.ID, derr)
			}
			if auth, aerr := docker.EncodeRegistryAuth(reg.Username, pw, reg.RegistryUrl); aerr == nil {
				out.RegistryAuth = auth
			}
		} else if ref.SkipBuild {
			return App{}, fmt.Errorf("rollback registry unavailable: %w", rerr)
		}
	}
	// Build-time credentials/args/secrets only matter for source builds.
	if a.SourceType == "dockerfile" && !ref.SkipBuild {
		if a.GitCredentialID != nil {
			if gc, gerr := s.q.GetGitCredential(ctx, *a.GitCredentialID); gerr == nil {
				if herr := checkGitCredentialHost(a.GitUrl, gc.Host); herr != nil {
					return App{}, herr
				}
				tok, derr := secret.Dec(gc.Token)
				if derr != nil {
					return App{}, fmt.Errorf("git credential %d token: %w", gc.ID, derr)
				}
				out.GitAuth = &builder.GitAuth{Username: gc.Username, Token: tok}
			} else {
				slog.Warn("git-credential: not found, cloning without auth", "app", a.ID, "git_credential_id", *a.GitCredentialID)
			}
		}
		out.BuildArgs = parseEnvText(a.BuildArgs)
		bs, derr := secret.Dec(a.BuildSecrets)
		if derr != nil {
			return App{}, fmt.Errorf("app %d build secrets: %w", a.ID, derr)
		}
		out.BuildSecrets = parseEnvText(bs)
	}
	vols, verr := s.q.ListVolumesByApplication(ctx, a.ID)
	if verr != nil {
		return App{}, verr
	}
	for _, v := range vols {
		out.Mounts = append(out.Mounts, docker.MountSpec{
			Type:   "volume",
			Source: docker.VolumeName(a.ID, v.Name),
			Target: v.MountPath,
			Owner:  strDeref(v.Owner),
		})
	}
	ports, perr := s.q.ListAppPorts(ctx, a.ID)
	if perr != nil {
		return App{}, perr
	}
	for _, p := range ports {
		out.Ports = append(out.Ports, docker.PortSpec{
			Target:    uint32(p.ContainerPort),
			Published: uint32(p.HostPort),
			Mode:      "host",
			UDP:       p.Protocol == "udp",
		})
	}
	links, lerr := s.q.ListDBLinksByApplication(ctx, a.ID)
	if lerr != nil {
		return App{}, lerr
	}
	injected := map[string]string{}
	for _, l := range links {
		val, ok, rerr := s.resolveDBLinkValue(ctx, l)
		if rerr != nil {
			return App{}, fmt.Errorf("resolve db-link %d: %w", l.ID, rerr)
		}
		if ok {
			injected[l.VarName] = val
			out.Env[l.VarName] = val // linked-DB value wins over env_text on key collision
		} else {
			return App{}, fmt.Errorf("db-link target unavailable")
		}
	}
	depBytes, _ := json.Marshal(struct {
		Links  []db.ListDBLinksByApplicationRow
		Values map[string]string
	}{links, injected})
	out.Dependencies = fmt.Sprintf("%x", sha256.Sum256(depBytes))
	if err := s.applyBucketLinks(ctx, a.ID, &out); err != nil {
		return App{}, err
	}
	if err := s.applyMetrics(ctx, a.ID, a.Port, &out); err != nil {
		return App{}, err
	}
	return out, nil
}

// applyBucketLinks injects each bucket link's value — the bucket's restricted
// principal, never the instance's root credentials — over env_text and DB
// links. Only an app with bucket links gets a "/b<hash>" part in Dependencies,
// so every other app's release identity is the same as before buckets existed.
func (s *DBStore) applyBucketLinks(ctx context.Context, appID int64, out *App) error {
	links, err := s.q.ListBucketLinksByApplication(ctx, appID)
	if err != nil {
		return err
	}
	if len(links) == 0 {
		return nil
	}
	values := make(map[string]string, len(links))
	for _, l := range links {
		val, err := s.bucketLinkValue(ctx, l)
		if err != nil {
			return fmt.Errorf("resolve bucket link %d: %w", l.ID, err)
		}
		values[l.VarName] = val
		out.Env[l.VarName] = val
	}
	b, _ := json.Marshal(struct {
		Links  []db.AppBucketLink
		Values map[string]string
	}{links, values})
	out.Dependencies += fmt.Sprintf("/b%x", sha256.Sum256(b))
	return nil
}

// bucketLinkValue resolves one bucket link field.
func (s *DBStore) bucketLinkValue(ctx context.Context, l db.AppBucketLink) (string, error) {
	b, err := s.q.GetS3Bucket(ctx, l.BucketID)
	if err != nil {
		return "", err
	}
	inst, err := s.q.GetDBInstance(ctx, b.InstanceID)
	if err != nil {
		return "", err
	}
	switch l.Field {
	case "endpoint":
		v, _ := drivers.LinkValue(inst.Engine, drivers.LinkSource{AppName: inst.AppName}, "endpoint")
		return v, nil
	case "region":
		v, _ := drivers.LinkValue(inst.Engine, drivers.LinkSource{AppName: inst.AppName}, "region")
		return v, nil
	case "bucket":
		return b.Name, nil
	case "access_key":
		return b.AccessKey, nil
	case "secret_key":
		v, err := secret.Dec(b.SecretKey)
		if err != nil {
			return "", fmt.Errorf("bucket %d secret key: %w", b.ID, err)
		}
		return v, nil
	}
	return "", fmt.Errorf("unknown bucket link field %q", l.Field)
}

// resolveDBLinkValue derives the link's source fields (password decrypted live)
// and dispatches to the target instance's engine driver for the value named by
// l.Field. Returns ("", false, nil) when the target row genuinely no longer
// exists (pgx.ErrNoRows) -- e.g. the linked logical database or instance was
// deleted -- or when the driver itself reports an unknown engine/field, so the
// caller can skip injection with just a warning. Any other error (pool
// exhaustion, deadline, connection loss, ...) is returned as-is so the caller
// fails the deploy instead of silently shipping the app without its injected
// connection string.
func (s *DBStore) resolveDBLinkValue(ctx context.Context, l db.ListDBLinksByApplicationRow) (string, bool, error) {
	switch {
	case l.LogicalDatabaseID != nil:
		ld, err := s.q.GetLogicalDatabase(ctx, *l.LogicalDatabaseID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return "", false, nil
			}
			return "", false, err
		}
		inst, err := s.q.GetDBInstance(ctx, ld.InstanceID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return "", false, nil
			}
			return "", false, err
		}
		pw, derr := secret.Dec(ld.Password)
		if derr != nil {
			return "", false, fmt.Errorf("logical database %d password: %w", ld.ID, derr)
		}
		src := drivers.LinkSource{
			AppName:   inst.AppName,
			Superuser: ld.Username,
			Password:  pw,
			DBName:    ld.DbName,
			Scheme:    l.Scheme,
		}
		val, ok := drivers.LinkValue("postgres", src, l.Field)
		return val, ok, nil
	case l.InstanceID != nil:
		inst, err := s.q.GetDBInstance(ctx, *l.InstanceID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return "", false, nil
			}
			return "", false, err
		}
		pw, derr := secret.Dec(inst.SuperuserPassword)
		if derr != nil {
			return "", false, fmt.Errorf("db instance %d superuser password: %w", inst.ID, derr)
		}
		src := drivers.LinkSource{
			AppName:   inst.AppName,
			Superuser: inst.Superuser,
			Password:  pw,
			Scheme:    l.Scheme,
		}
		val, ok := drivers.LinkValue(inst.Engine, src, l.Field)
		return val, ok, nil
	default:
		return "", false, nil
	}
}

func (s *DBStore) SetStatus(ctx context.Context, id int64, status string) error {
	return s.q.UpdateApplicationStatus(ctx, db.UpdateApplicationStatusParams{ID: id, Status: status})
}

func (s *DBStore) CreateDeployment(ctx context.Context, appID int64, trigger string) (int64, error) {
	d, err := s.q.CreateDeployment(ctx, db.CreateDeploymentParams{ApplicationID: appID, Trigger: trigger})
	if err != nil {
		return 0, err
	}
	return d.ID, nil
}

// CountRunningDeployments reports how many deploys for this app are still in
// flight, so enqueue can refuse to pile a second one onto the shared queue.
func (s *DBStore) CountRunningDeployments(ctx context.Context, appID int64) (int64, error) {
	return s.q.CountRunningDeploymentsByApplication(ctx, appID)
}

// CountRunningDeploymentsByOrg reports how many deploys are still in flight
// across the whole organization that owns appID, so enqueue can refuse to let
// one tenant fill the single shared build worker's queue for everyone else.
func (s *DBStore) CountRunningDeploymentsByOrg(ctx context.Context, appID int64) (int64, error) {
	return s.q.CountRunningDeploymentsByOrg(ctx, appID)
}

// SetDeploymentVersion records the version a deployment ships.
func (s *DBStore) SetDeploymentVersion(ctx context.Context, deployID int64, version string) error {
	return s.q.SetDeploymentVersion(ctx, db.SetDeploymentVersionParams{ID: deployID, Version: &version})
}

// DeploymentVersion reads a deployment's recorded version ("" when none).
func (s *DBStore) DeploymentVersion(ctx context.Context, deployID int64) (string, error) {
	return s.q.GetDeploymentVersion(ctx, deployID)
}

func (s *DBStore) FinishDeployment(ctx context.Context, deployID int64, status, imageTag, errMsg, log string) error {
	return s.q.FinishDeployment(ctx, db.FinishDeploymentParams{
		ID: deployID, Status: status, ImageTag: imageTag, ErrorMessage: errMsg, Log: log,
	})
}

func (s *DBStore) GetDeploymentApp(ctx context.Context, deployID int64, ref ImageRef) (App, error) {
	dep, err := s.q.GetDeployment(ctx, deployID)
	if err != nil {
		return App{}, err
	}
	return s.getApplication(ctx, dep.ApplicationID, ref)
}

func (s *DBStore) SetApplicationImage(ctx context.Context, appID int64, image, tag string) error {
	return s.q.UpdateApplicationImage(ctx, db.UpdateApplicationImageParams{ID: appID, Image: image, Tag: tag})
}

func (s *DBStore) ClearOldDeploymentLogs(ctx context.Context) error {
	return s.q.ClearOldDeploymentLogs(ctx)
}

// FailOrphanedDeployments marks deploys left mid-flight by a crash or a kill -9
// as failed, returning how many rows it reconciled. Call it once at startup,
// before the deploy worker runs: a process that has just booted owns no
// in-flight deploy, so every 'running' row is a leftover that would otherwise
// spin in the history forever.
func (s *DBStore) FailOrphanedDeployments(ctx context.Context) (int64, error) {
	return s.q.FailOrphanedDeployments(ctx)
}

func strDeref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// parseEnvText turns the stored raw KEY=VALUE lines into a map for the deploy
// spec (env is a set there — order is irrelevant). The editor keeps the raw
// order-preserving text; this is the single derivation for the container env.
// splitCSV splits a comma-separated string into trimmed, non-empty parts.
func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseEnvText derives the deploy-time environment from env_text. Duplicate
// keys are not an error here — the deploy must produce an environment either
// way, and the form save already refuses to store a file containing them.
func parseEnvText(raw string) map[string]string {
	env, _ := envtext.Map(raw)
	return env
}

// buildHealthcheck assembles a HealthcheckSpec from the app's healthcheck
// columns. Returns nil when no command is configured (healthcheck disabled).
func buildHealthcheck(a db.Application) *docker.HealthcheckSpec {
	cmd := strings.TrimSpace(strDeref(a.HealthcheckCmd))
	if cmd == "" {
		return nil
	}
	hc := &docker.HealthcheckSpec{Test: []string{"CMD-SHELL", cmd}}
	if d, err := time.ParseDuration(strDeref(a.HealthcheckInterval)); err == nil {
		hc.Interval = d
	}
	if d, err := time.ParseDuration(strDeref(a.HealthcheckTimeout)); err == nil {
		hc.Timeout = d
	}
	if d, err := time.ParseDuration(strDeref(a.HealthcheckStartPeriod)); err == nil {
		hc.StartPeriod = d
	}
	if a.HealthcheckRetries != nil {
		hc.Retries = int(*a.HealthcheckRetries)
	}
	return hc
}

// applyMetrics injects the app's metrics bearer token under its configured
// variable name — over env_text and database links alike: the collector sends
// exactly this token, so any other value would make every scrape a 401. A
// clash can only exist in data written before the save-time checks existed
// (or edited in the database directly); it is logged by name, never by value.
// The token's fingerprint goes onto the containers so the Metrics tab can
// tell whether the running deployment already has the current token.
func (s *DBStore) applyMetrics(ctx context.Context, appID int64, appPort int32, out *App) error {
	m, err := s.q.GetApplicationMetrics(ctx, appID)
	if err != nil {
		return err
	}
	var metricsToken string
	if m.MetricsEnabled && m.MetricsToken != nil {
		metricsToken, err = secret.Dec(*m.MetricsToken)
		if err != nil {
			return fmt.Errorf("app %d metrics token: %w", appID, err)
		}
	}
	metricBytes, _ := json.Marshal(struct {
		Enabled         bool
		TokenEnv, Token string
	}{m.MetricsEnabled, m.MetricsTokenEnv, metricsToken})
	out.Dependencies += fmt.Sprintf("/%x", sha256.Sum256(metricBytes))
	if !m.MetricsEnabled {
		return nil
	}
	eps, err := s.q.ListMetricsEndpointsByApplication(ctx, appID)
	if err != nil {
		return err
	}
	epBytes, _ := json.Marshal(eps)
	out.Dependencies += fmt.Sprintf("/%x", sha256.Sum256(epBytes))
	in := make([]appmetrics.Endpoint, 0, len(eps))
	for _, e := range eps {
		in = append(in, appmetrics.Endpoint{Port: e.Port, Path: e.Path})
	}
	out.MetricsEndpoints = in
	out.MetricsHiddenPaths = appmetrics.HiddenPaths(appPort, in)
	if m.MetricsToken == nil {
		return nil
	}
	tok := metricsToken
	if _, clash := out.Env[m.MetricsTokenEnv]; clash {
		slog.Warn("metrics token overrides a variable of the same name", "app", appID, "var", m.MetricsTokenEnv)
	}
	if out.Env == nil {
		out.Env = map[string]string{}
	}
	out.Env[m.MetricsTokenEnv] = tok
	out.MetricsTokenEnv = m.MetricsTokenEnv
	if out.ContainerLabels == nil {
		out.ContainerLabels = map[string]string{}
	}
	out.ContainerLabels[appmetrics.ContainerLabelTokenHash] = appmetrics.TokenHash(m.MetricsTokenEnv, tok)
	return nil
}

func registryImage(current string, ref ImageRef) string {
	if ref.CredentialImage != "" {
		return ref.CredentialImage
	}
	return current
}

// RefreshRouting reads only public routing state, retaining the selected image,
// runtime, credentials and env. Caller holds the app routing lock until apply.
func (s *DBStore) RefreshRouting(ctx context.Context, app *App) error {
	doms, err := s.q.ListDomainsByApplication(ctx, app.ID)
	if err != nil {
		return err
	}
	network, err := s.q.GetOrganizationNetworkByApp(ctx, app.ID)
	if err != nil {
		return err
	}
	metrics, err := s.q.GetApplicationMetrics(ctx, app.ID)
	if err != nil {
		return err
	}
	var hidden []string
	if metrics.MetricsEnabled {
		endpoints, err := s.q.ListMetricsEndpointsByApplication(ctx, app.ID)
		if err != nil {
			return err
		}
		var paths []appmetrics.Endpoint
		for _, ep := range endpoints {
			paths = append(paths, appmetrics.Endpoint{Port: ep.Port, Path: ep.Path})
		}
		hidden = appmetrics.HiddenPaths(app.Port, paths)
	}
	app.Domains = TraefikDomains(doms)
	app.Network = network
	app.MetricsHiddenPaths = hidden
	return nil
}

// TraefikDomains converts an application's domain rows into the routing input
// of traefik.AppLabels. Every label writer (deploy, routing refresh, the domain
// handlers) goes through it, so a new routing field cannot be forgotten in one.
func TraefikDomains(rows []db.Domain) []traefik.Domain {
	out := make([]traefik.Domain, 0, len(rows))
	for _, d := range rows {
		out = append(out, traefik.Domain{
			Host: d.Host, TLS: d.Tls, Exposed: d.Exposed, Paths: traefik.SplitPaths(d.Paths),
			BasicAuthUsers: traefik.SplitPaths(d.BasicAuthUsers), AllowedIPs: traefik.SplitPaths(d.AllowedIps),
			Primary: d.IsPrimary, RedirectToPrimary: d.RedirectToPrimary, ViaRelay: d.ViaRelay,
		})
	}
	return out
}

// ListStuckDeployingApps lists the apps left "deploying" with no deployment
// running (see HealStuckStatuses).
func (s *DBStore) ListStuckDeployingApps(ctx context.Context) ([]StuckApp, error) {
	rows, err := s.q.ListStuckDeployingApplications(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]StuckApp, len(rows))
	for i, r := range rows {
		out[i] = StuckApp{ID: r.ID, Seen: r.UpdatedAt, LastFinished: r.LastFinished, LastStatus: r.LastStatus, LastError: r.LastError}
	}
	return out, nil
}

// HealAppStatus sets a stuck app's status, unless its row changed since it
// was listed (seen) or a deploy of it is running.
func (s *DBStore) HealAppStatus(ctx context.Context, appID int64, status string, seen time.Time) (bool, error) {
	n, err := s.q.HealApplicationStatus(ctx, db.HealApplicationStatusParams{ID: appID, Status: status, Seen: seen})
	return n > 0, err
}

// ListStaleStoppedCandidates lists the apps stored "running" or "error" with
// no deployment running (see healStopped).
func (s *DBStore) ListStaleStoppedCandidates(ctx context.Context) ([]StaleApp, error) {
	rows, err := s.q.ListStaleStoppedCandidateApplications(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]StaleApp, len(rows))
	for i, r := range rows {
		out[i] = StaleApp{ID: r.ID, Status: r.Status, Seen: r.UpdatedAt, LastFinished: r.LastFinished}
	}
	return out, nil
}

// HealStoppedAppStatus sets a stopped app idle, unless its row changed since
// it was listed (from, seen) or a deploy of it is running.
func (s *DBStore) HealStoppedAppStatus(ctx context.Context, appID int64, from string, seen time.Time) (bool, error) {
	n, err := s.q.HealStoppedApplicationStatus(ctx, db.HealStoppedApplicationStatusParams{ID: appID, FromStatus: from, Seen: seen})
	return n > 0, err
}

// FinishIngressImage runs in the caller's transaction after the replacement task is verified.
func (s *DBStore) FinishIngressImage(ctx context.Context, deployID, appID int64, repository, tag, image string,
	predecessorID int64, predecessorImage, predecessorRef string, port uint16, live swarm.TaskSpec) error {
	cfg := (&Deployer{}).configFingerprint(App{ID: appID, SourceType: "image", Image: repository, Tag: tag})
	for section := range cfg.Sections {
		if section != SectionSource && section != SectionPorts && section != SectionPredeploy {
			delete(cfg.Sections, section)
		}
	}
	if live.ContainerSpec != nil && len(live.ContainerSpec.Env) == 0 {
		cfg.Sections[SectionEnv] = (&Deployer{}).configFingerprint(App{ID: appID}).Sections[SectionEnv]
	}
	if predecessorID > 0 && secret.Enabled() {
		row, err := s.q.GetDeploymentRelease(ctx, db.GetDeploymentReleaseParams{DeploymentID: predecessorID, ApplicationID: appID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		prior, err := decodeRelease(appID, predecessorID, row.Payload)
		if err == nil && (prior.Image == predecessorImage || prior.Image == predecessorRef) &&
			prior.Runtime.Port == int32(port) && (prior.Runtime.Replicas == 0 || prior.Runtime.Replicas == 1) && len(prior.Guards.Ports) == 0 {
			applied := applyRelease(App{Mounts: prior.Guards.Mounts}, prior)
			if docker.MatchesReleaseRuntime(live, (&Deployer{}).buildSpec(applied, image)) {
				previous, _, err := s.DeploymentAppliedConfig(ctx, predecessorID)
				if err != nil {
					return err
				}
				if previous.comparable(cfg) {
					for _, name := range []string{SectionEnv, SectionMetrics, SectionRuntime, SectionVolumes} {
						if digest, ok := previous.Sections[name]; ok {
							cfg.Sections[name] = digest
						}
					}
				}
				prior.Image, prior.Runtime.Image, prior.Runtime.Tag, prior.Runtime.SourceType = image, repository, tag, "image"
				prior.Runtime.PredeployCommand = ""
				if err := s.SaveRelease(ctx, appID, deployID, prior, 0); err != nil {
					return err
				}
				if err := s.ConfirmRelease(ctx, appID, deployID, nil, nil); err != nil {
					return err
				}
			}
		}
	}
	return s.FinishDeploymentApplied(ctx, deployID, "done", image, "", "", cfg)
}

// FinishDeploymentApplied records a deployment that ended done together with what it applied.

func (s *DBStore) FinishDeploymentApplied(ctx context.Context, deployID int64, status, imageTag, errMsg, log string, c AppliedConfig) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return s.q.FinishDeploymentApplied(ctx, db.FinishDeploymentAppliedParams{
		ID: deployID, Status: status, ImageTag: imageTag, ErrorMessage: errMsg, Log: log, AppliedConfig: b,
	})
}

// DeploymentAppliedConfig reads one deployment's fingerprint (found false
// when it recorded none).
func (s *DBStore) DeploymentAppliedConfig(ctx context.Context, deployID int64) (AppliedConfig, bool, error) {
	raw, err := s.q.GetDeploymentAppliedConfig(ctx, deployID)
	if err != nil {
		return AppliedConfig{}, false, err
	}
	c, ok := decodeAppliedConfig(raw)
	return c, ok, nil
}

// LatestApplied reads each app's newest successful deployment.
func (s *DBStore) LatestApplied(ctx context.Context, appIDs []int64) (map[int64]LatestApplied, error) {
	rows, err := s.q.ListLatestAppliedDeployments(ctx, appIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]LatestApplied, len(rows))
	for _, r := range rows {
		l := LatestApplied{DeploymentID: r.ID, ImageTag: r.ImageTag, InFlight: r.InFlight}
		if c, ok := decodeAppliedConfig(r.AppliedConfig); ok {
			l.Config = &c
		}
		out[r.ApplicationID] = l
	}
	return out, nil
}

// LatestLinkApplied implements linkSectionStore.
func (s *DBStore) LatestLinkApplied(ctx context.Context, appID int64) (AppliedConfig, bool, error) {
	rows, err := s.q.ListLatestLinkApplied(ctx, []int64{appID})
	if err != nil || len(rows) == 0 {
		return AppliedConfig{}, false, err
	}
	c, ok := decodeAppliedConfig(rows[0].AppliedConfig)
	return c, ok, nil
}

// decodeAppliedConfig reads a stored fingerprint; NULL or unreadable is none.
func decodeAppliedConfig(raw []byte) (AppliedConfig, bool) {
	if len(raw) == 0 {
		return AppliedConfig{}, false
	}
	var c AppliedConfig
	if json.Unmarshal(raw, &c) != nil || c.Sections == nil {
		return AppliedConfig{}, false
	}
	return c, true
}
