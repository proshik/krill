package server

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/backup"
	"github.com/proshik/krill/internal/bucketbackup"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/dbservice"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/envclone"
	"github.com/proshik/krill/internal/firewall"
	"github.com/proshik/krill/internal/hostshare"
	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/mcpsrv"
	"github.com/proshik/krill/internal/metrics"
	"github.com/proshik/krill/internal/notify"
	"github.com/proshik/krill/internal/observability"
	"github.com/proshik/krill/internal/oplock"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/volume"
	"github.com/proshik/krill/internal/web/i18n"
)

// Server holds the HTTP layer dependencies.
type Server struct {
	cfg      config.Config
	auth     *auth.Service
	org      *org.Service
	q        *db.Queries
	deployer *deploy.Deployer
	draftTx  deploy.ConfigTx
	engine   docker.Engine
	logHub   *deploy.DeployLogHub
	dbsvc    *dbservice.Service

	cloner        *envclone.Service
	hosts         *hostshare.Store
	link          *link.Service
	backupSvc     *backup.Service
	reloadBackups func()

	volumeSvc           *volume.VolumeService
	reloadVolumeBackups func()
	bucketBackups       *bucketbackup.Service
	reloadBucketBackups func()

	notify  *notify.Service
	digest  *notify.Digest
	metrics metrics.Store

	// apiAuth/apiSvc/apiLimiter wire the agent-facing API (REST + MCP). A nil
	// apiAuth disables both surfaces (RequireAPIToken 404s instead of panicking).
	apiAuth        *api.Authenticator
	apiSvc         *api.Service
	stateBackupAPI api.StateBackups
	updateAPI      api.Updates
	apiLimiter     *tokenLimiter

	// mcpHandler serves the MCP adapter (see internal/mcpsrv). It is built once,
	// in SetAPI, and held here rather than constructed inside Router: a
	// streamable-HTTP handler owns the session table an incoming request's
	// Mcp-Session-Id is looked up in, so the two mount points (/mcp and /mcp/*)
	// MUST share one instance, and a second Router() call must not strand the
	// sessions a client already negotiated against the first.
	mcpHandler http.Handler

	// reconcileGateway asks the background reconciler to re-attach Traefik to
	// every organization network. It is a request, not the work: reconciling
	// recreates the Traefik task, and POST /orgs is open to any authenticated
	// user. Nil in tests and when no reconciler is wired.
	reconcileGateway func()

	// cpFirewall applies the nftables lockdown on the control-plane host itself
	// (see SetControlPlaneFirewall). Nil leaves the control plane out of it.
	cpFirewall firewall.Runner
	// fwMu serializes the handlers that change a firewall (see lockFirewall).
	fwMu sync.Mutex

	// interfaceAddrs lists this host's addresses, for showing a public one on
	// the panel page (see directURL). Nil means net.InterfaceAddrs.
	interfaceAddrs func() ([]net.Addr, error)

	// createMu makes a create handler's duplicate check and insert one step
	// (backup configs, API tokens), so two overlapping requests can't both pass
	// the check.
	createMu sync.Mutex

	// testNotifyAt is when each organization last sent a test notification
	// (see testNotification), guarded by testNotifyMu.
	testNotifyMu sync.Mutex
	testNotifyAt map[int64]time.Time

	// panel routes the Krill UI itself through the gateway on a domain (see
	// SetPanelGateway and panel_handlers.go). Zero until wired: the panel page
	// then reports the feature unavailable and no request counts as proxied.
	panel panelGateway
	apps  appsProvider

	// updates installs newer Krill releases from the UI (see SetSelfUpdate and
	// update_handlers.go). Zero until wired: the Updates page says so and
	// every action is refused.
	updates selfUpdate

	// sbk is the Krill state backup (see SetStateBackup and
	// statebackup_handlers.go). Zero until wired.
	sbk struct {
		ctl          stateBackupCtl
		secretKeySet bool
	}
	// obs runs Krill's own observability agent (see SetObservability and
	// observability_handlers.go). Zero until wired: the page says so and
	// every action is refused.
	obs struct {
		ctl   observabilityCtl
		check func(context.Context, observability.Settings) observability.Report
	}

	// selfComponentFn returns the control-plane component key (supplied by the
	// metrics sampler, which learns it while sampling — no per-request docker scan).
	selfComponentFn func() string

	// monCache memoizes the /monitoring/data response per (org, range) for one
	// sampler interval: the underlying samples only change that often, so 10s
	// polls don't re-scan thousands of rows from Postgres each time.
	monMu    sync.Mutex
	monCache map[string]monCacheEntry

	// logSem caps concurrent live log-follow WebSockets (each opens a dockerd
	// follow stream + goroutines). A buffered channel used as a counting
	// semaphore so one member can't exhaust the daemon by opening thousands.
	logSem chan struct{}

	// logSeats counts each user's open streams. The host-wide cap alone let one
	// member take every slot and leave every other tenant unable to view logs,
	// so each user also gets a bounded share of it.
	logSeatMu sync.Mutex
	logSeats  map[int64]int

	// streams is cancelled by StopStreams when the HTTP server starts shutting
	// down; long-lived streaming responses watch it (see endStreamOnShutdown).
	streamsOnce sync.Once
	streamsCtx  context.Context
	streamsStop context.CancelFunc

	// mustChangePasswordLookup reads the must_change_password flag for a user.
	// Defaults to q.GetUserMustChangePassword in New(); tests substitute it to
	// force a lookup error and exercise requirePasswordChange's fail-closed path
	// without a real DB failure.
	mustChangePasswordLookup func(ctx context.Context, userID int64) (bool, error)
}

// maxLiveLogStreams bounds concurrent docker log-follow WebSockets host-wide.
const maxLiveLogStreams = 24

// maxLiveLogStreamsPerUser bounds one user's share of that pool: enough for a
// few tabs, far short of starving other tenants.
const maxLiveLogStreamsPerUser = 6

type monCacheEntry struct {
	data []byte
	at   time.Time
}

func New(cfg config.Config, authSvc *auth.Service, orgSvc *org.Service, q *db.Queries, d *deploy.Deployer, e docker.Engine, hub *deploy.DeployLogHub, dbSvc *dbservice.Service) *Server {
	return &Server{
		cfg: cfg, auth: authSvc, org: orgSvc, q: q, deployer: d, draftTx: d.WithConfigTx, engine: e, logHub: hub, dbsvc: dbSvc,
		logSem:                   make(chan struct{}, maxLiveLogStreams),
		mustChangePasswordLookup: q.GetUserMustChangePassword,
	}
}

func (s *Server) SetDraftTransactions(run deploy.ConfigTx) { s.draftTx = run }

// acquireLogSlot reserves a live-log-stream slot without blocking. The returned
// release func must be called when the stream ends; ok is false when the cap is
// reached (the caller should reject the connection).
func (s *Server) acquireLogSlot() (release func(), ok bool) {
	select {
	case s.logSem <- struct{}{}:
		return func() { <-s.logSem }, true
	default:
		return func() {}, false
	}
}

// acquireLogSlotFor is acquireLogSlot bounded by the user's own share, so a
// single member cannot occupy the whole host-wide pool and deny every other
// tenant their logs. release is idempotent-safe to call once.
func (s *Server) acquireLogSlotFor(userID int64) (release func(), ok bool) {
	s.logSeatMu.Lock()
	if s.logSeats == nil {
		s.logSeats = map[int64]int{}
	}
	if s.logSeats[userID] >= maxLiveLogStreamsPerUser {
		s.logSeatMu.Unlock()
		return func() {}, false
	}
	s.logSeats[userID]++
	s.logSeatMu.Unlock()

	releaseSeat := func() {
		s.logSeatMu.Lock()
		defer s.logSeatMu.Unlock()
		if n := s.logSeats[userID] - 1; n > 0 {
			s.logSeats[userID] = n
		} else {
			delete(s.logSeats, userID) // keep the map from growing with every user ever
		}
	}

	rel, ok := s.acquireLogSlot()
	if !ok {
		releaseSeat()
		return func() {}, false
	}
	return func() {
		rel()
		releaseSeat()
	}, true
}

// SetHostShare wires transactional domain claims; missing wiring refuses writes.
func (s *Server) SetHostShare(st *hostshare.Store) { s.hosts = st }

// SetBackups wires the backup service and a reload hook (re-reads the cron
// schedule) into the server without changing New's signature.
func (s *Server) SetBackups(svc *backup.Service, reload func()) {
	s.backupSvc = svc
	s.reloadBackups = reload
}

// SetVolumeBackups wires the volume-backup service + a scheduler reload closure.
func (s *Server) SetVolumeBackups(svc *volume.VolumeService, reload func()) {
	s.volumeSvc = svc
	s.reloadVolumeBackups = reload
}

// reloadBackupSchedules re-reads the DB-backup cron schedule. Call it after any
// delete that can cascade `backups` rows away (a logical database, its
// instance, or an environment/project above them) — the scheduler holds cron
// entries by backup ID, and a deleted row's entry keeps firing until something
// reloads it.
func (s *Server) reloadBackupSchedules() {
	if s.reloadBackups != nil {
		s.reloadBackups()
	}
}

// reloadVolumeBackupSchedules is reloadBackupSchedules for `volume_backups`,
// which cascade from app volumes (and so from applications, environments and
// projects above them).
func (s *Server) reloadVolumeBackupSchedules() {
	if s.reloadVolumeBackups != nil {
		s.reloadVolumeBackups()
	}
}

// SetAPI wires the agent-facing API (REST + MCP). A nil authenticator disables
// both surfaces (RequireAPIToken 404s). A nil service leaves the MCP handler
// unbuilt — registering tools over a nil service would turn every tools/call
// into a panic instead of an error — so /mcp stays unmounted in that case too.
// The MCP handler's idle-session reaper is configured from
// KRILL_MCP_SESSION_TIMEOUT (see config.MCPSessionTimeout).
func (s *Server) SetAPI(a *api.Authenticator, svc *api.Service) {
	s.apiAuth = a
	s.apiSvc = svc
	s.apiLimiter = newTokenLimiter(apiTokenRateLimit, apiTokenRateWindow)
	if svc != nil {
		svc.SetProvisioner(envProvisioner{apiProvisioner{s: s}})
		svc.SetInstanceURL(s.baseURL)
		// A wait (a deployment, a log line) ends when Krill starts shutting
		// down: StopStreams runs on http.Server.RegisterOnShutdown.
		svc.SetStopping(s.streams())
		svc.SetMetricsInterval(s.cfg.MetricsInterval)
		svc.SetResourceDefaults(s.cfg.DefaultMemoryLimit, s.cfg.DefaultCPULimit)
		svc.SetBackups(apiBackups{s: s})
		svc.SetGateway(apiGateway{s: s})
		svc.SetDomainSettings(s.domainSettings)
		svc.SetLink(s.link, s.egressGate)
		s.mcpHandler = mcpsrv.New(svc, &s.stateBackupAPI, &s.updateAPI, s.cfg.MCPSessionTimeout).Handler()
	}
}

// SetNotify wires the notification service (used by the test-message handler).
func (s *Server) SetNotify(n *notify.Service) { s.notify = n }

// SetDigest wires the daily digest (for the settings page's preview button).
func (s *Server) SetDigest(d *notify.Digest) { s.digest = d }

// InstanceName names this installation in notifications: the host of its
// public URL (KRILL_PUBLIC_URL, the active panel domain, or KRILL_HOST).
func (s *Server) InstanceName(ctx context.Context) string {
	base := s.baseURL(ctx)
	if u, err := url.Parse(base); err == nil && u.Host != "" {
		return u.Hostname()
	}
	return base
}

// SetMetrics wires the metrics store (used by the monitoring handler).
func (s *Server) SetMetrics(st metrics.Store) { s.metrics = st }

// SetSelfComponentFn wires the control-plane component provider (the metrics
// sampler), so the monitoring handler need not scan docker itself.
func (s *Server) SetSelfComponentFn(fn func() string) { s.selfComponentFn = fn }

// SetGatewayReconcile wires the background Traefik reconciler's trigger. Left
// unset (tests, or an install with no engine) organization creation simply
// does not ask for a reconcile; the next startup attaches the gateway.
func (s *Server) SetGatewayReconcile(trigger func()) { s.reconcileGateway = trigger }

// requestLocale picks the UI language for a request: the krill_lang cookie (set
// via the Settings language selector) is authoritative; with no valid cookie,
// fall back to the browser's Accept-Language header, then to the default. The
// router's locale middleware and the StartupGate both use it, so the starting
// page speaks the same language as the pages it stands in for.
func requestLocale(r *http.Request) string {
	if c, err := r.Cookie("krill_lang"); err == nil && i18n.Supported(c.Value) {
		return c.Value
	}
	if m := i18n.MatchAcceptLanguage(r.Header.Get("Accept-Language")); m != "" {
		return m
	}
	return i18n.DefaultLocale
}

func (s *Server) newRouter() *chi.Mux {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(requestLogger)
	r.Use(middleware.Recoverer)
	r.Use(csrfGuard)
	r.Use(assetGate)
	r.Use(s.panelHSTS)

	// locale middleware (see requestLocale).
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := i18n.WithLocale(req.Context(), requestLocale(req))
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})

	return r
}

func (s *Server) mountLogin(r chi.Router) {
	static, err := embeddedStatic()
	if err != nil {
		// The assets are embedded in the binary: this cannot fail at run time.
		panic(fmt.Errorf("static assets: %w", err))
	}
	r.Handle("/static/*", http.StripPrefix("/static/", static))

	r.Get("/login", s.loginPage)
	// Rate-limit login attempts per source IP to bound online password guessing.
	loginLimiter := newLoginRateLimiter(10, time.Minute)
	r.With(loginLimiter.middleware(s.trustForwardedFor)).Post("/login", s.loginSubmit)
	// POST so csrfGuard + SameSite cover it: a GET /logout is vulnerable to a
	// cross-site top-level navigation terminating the victim's session.
	r.Post("/logout", s.logout)
}

func (s *Server) panelSession(r chi.Router) {
	r.Use(auth.RequireAuth(s.auth))
	r.Use(s.requirePasswordChange)
	r.Use(auth.WithInstanceAdmin(s.auth))
	r.Use(s.withUpdateBadge)
	r.Use(s.flashMiddleware)
}

// Router assembles the chi router.
func (s *Server) Router() http.Handler {
	r := s.newRouter()
	s.mountLogin(r)

	// The gateway's poll for the panel's routes, authenticated by the provider
	// token rather than a session.
	r.Get(panel.ProviderPath, s.gatewayConfig)
	// The egress sidecar's poll for its routes, authenticated by its own
	// token.
	r.Get(link.EgressConfigPath, s.egressConfig)
	r.Get(observability.AppsProviderPath, s.alloyAppsModule)

	// Public, unauthenticated auto-deploy webhooks (verified by a per-app secret).
	r.Route("/webhooks", func(r chi.Router) {
		r.Post("/github/{appID}", s.githubWebhook)
		r.Post("/deploy/{appID}", s.deployHook)
	})

	// Agent-facing API: bearer-token auth, no session cookie. Registered only
	// when an authenticator is wired (SetAPI), same pattern as the other
	// optional subsystems below.
	if s.apiAuth != nil {
		r.Route("/api/v1", func(r chi.Router) {
			r.Use(s.RequireAPIToken)
			r.Get("/whoami", s.apiWhoami)
			r.Get("/link", linkRead(s.apiSvc.LinkStatus))
			r.Get("/link/ingress", linkRead(s.apiSvc.LinkIngressStatus))
			s.mountIngressCommands(r, "reserve", "release", "prepare", "start", "confirm", "return")
			r.Get("/link/traffic", s.apiLinkTraffic)
			r.Put("/link/role", linkMutation(s.apiSvc.SetLinkRole))
			r.Post("/link/pairing-codes", linkWrite(s.apiSvc.IssueLinkPairingCode))
			r.Post("/link/pair", linkMutation(s.apiSvc.PairLink))
			r.Put("/link/destinations", linkMutation(s.apiSvc.SetLinkDestinations))
			r.Put("/link/org-grants", linkMutation(s.apiSvc.SetLinkOrgGrants))
			r.Post("/link/peers/{name}/remove", s.apiRemoveLinkPeer)
			r.Post("/link/unpair", s.apiUnpairLink)
			r.Get("/deployments/{deployID}", s.apiDeploymentStatus)
			r.Get("/backups", s.apiListBackups)
			r.Post("/backups/{kind}/{backupID}/run", s.apiBackupNow)
			r.Get("/updates", s.updateHandler("status"))
			r.Get("/updates/operations/{id}", s.updateHandler("operation"))
			for _, verb := range []string{"check", "install", "rollback"} {
				r.Post("/updates/"+verb, s.updateHandler(verb))
			}
			r.Get("/state-backup", linkRead(s.stateBackupAPI.Overview))
			r.Get("/state-backup/runs/{id}", s.apiStateBackupStatus)
			r.Post("/state-backup/runs", s.apiStateBackupStart)
			// Provisioning (provision-level tokens only): create, never delete.
			r.Post("/environments/{project}/{env}/databases", s.apiCreateDatabase)
			r.Post("/environments/{project}/{env}/apps", s.apiCreateApp)
			r.Route("/apps", func(r chi.Router) {
				r.Get("/", s.apiListApps)
				// Everything below takes an app reference that may itself
				// contain slashes (project/environment/app), so the
				// remainder of the path is split by the trailing verb
				// (see SplitAppRef) rather than by a chi path param.
				r.Get("/*", s.apiAppRouter)
				r.Post("/*", s.apiAppRouter)
				r.Put("/*", s.apiAppRouter)
			})
		})

		// MCP adapter: the same operations over streamable HTTP, behind
		// the same bearer-token middleware as the REST surface — the caller's
		// Identity travels from RequireAPIToken (api.WithIdentity) into every
		// tool handler through the SDK's per-request TokenInfo, never through
		// the session's own context (see internal/mcpsrv's package doc). Both
		// patterns are served by the ONE handler built in SetAPI, so a client's
		// session survives whichever of the two it addresses; chi's Handle
		// covers every method, which streamable HTTP needs (POST for messages,
		// GET for the notification stream, DELETE to end a session).
		if s.cfg.AgentAPIEnabled && s.mcpHandler != nil {
			r.With(s.RequireAPIToken, s.endStreamOnShutdown).Handle("/mcp", s.mcpHandler)
			r.With(s.RequireAPIToken, s.endStreamOnShutdown).Handle("/mcp/*", s.mcpHandler)
		}
	}

	r.Group(func(r chi.Router) {
		s.panelSession(r)

		r.Get("/account/password", s.accountPasswordPage)
		r.Post("/account/password", s.accountPasswordSubmit)

		r.Get("/", s.home)
		r.Get("/orgs", s.listOrgs)
		r.Get("/orgs/switcher", s.orgSwitcher)
		r.Post("/orgs", s.createOrg)
		r.Post("/lang", s.setLanguage)

		r.Route("/orgs/{orgID}", func(r chi.Router) {
			r.Use(auth.RequireOrgMember(s.org))

			r.Get("/", s.orgDashboard)
			// Every member may change their own password; the page lives under
			// the organization only so it renders inside the normal layout.
			r.Get("/account/password", s.orgAccountPasswordPage)
			r.Get("/settings", s.settingsOverview)
			r.Get("/search", s.orgSearch)
			r.Post("/account/password", s.orgAccountPasswordSubmit)
			r.Get("/members", s.listMembers)
			r.Get("/destinations", s.listDestinations)
			r.Get("/registries", s.listRegistries)
			r.Get("/git-credentials", s.listGitCredentials)
			// Listing and revocation need no more than org membership: the page
			// only ever shows the signed-in user's own tokens scoped to this org
			// (ListAPITokensByUserAndOrg) and DeleteAPIToken/GetAPIToken below
			// enforce ownership directly, so a plain member can safely manage
			// tokens they already hold even without admin. Only minting a new one
			// is admin-gated (see the RequireRole(RoleAdmin) group below).
			r.Get("/api-tokens", s.listAPITokens)
			r.Post("/api-tokens/{tokenID}/delete", s.deleteAPIToken)
			r.Get("/db-servers", s.listDBInstances)
			r.Get("/db-servers/{instID}", s.dbInstanceDetail)
			r.Get("/db-servers/{instID}/status", s.dbInstanceStatus)
			r.Get("/db-servers/{instID}/logs", s.dbInstanceLogs)
			r.Get("/db-servers/{instID}/deploy-logs", s.dbInstanceDeployLogs)

			// Global infrastructure: cluster nodes, the host-wide monitoring
			// view, the firewall, the panel domain, the Krill link and Krill's
			// own updates span
			// every tenant, so they are gated on the instance-operator flag, NOT
			// org-scoped RoleAdmin (which any user can self-grant by creating an
			// org via POST /orgs).
			r.Group(func(r chi.Router) {
				r.Use(auth.RequireInstanceAdmin())
				r.Get("/nodes", s.listNodes)
				r.Post("/nodes", s.addNode)
				r.Post("/nodes/{nodeID}/availability", s.setNodeAvailability)
				r.Post("/nodes/{nodeID}/remove", s.removeNode)
				r.Post("/nodes/{nodeID}/label", s.setNodeLabel)
				r.Get("/monitoring", s.monitoring)
				r.Get("/monitoring/data", s.monitoringData)
				r.Get("/firewall", s.firewallPage)
				r.Post("/firewall/lockdown", s.lockdownWorkers)
				r.Post("/firewall/open", s.openWorkers)
				r.Post("/firewall/confirm", s.confirmControlPlaneFirewall)
				r.Get("/panel-domain", s.panelDomainPage)
				r.Post("/panel-domain", s.setPanelDomain)
				r.Post("/panel-domain/confirm", s.confirmPanelDomain)
				r.Post("/panel-domain/disable", s.disablePanelDomain)
				r.Post("/panel-domain/allowed-ips", s.setPanelAllowedIPs)
				r.Post("/panel-domain/hsts", s.setPanelHSTS)
				r.Post("/panel-domain/direct-port/close", s.closePanelDirectPort)
				r.Post("/panel-domain/direct-port/confirm", s.confirmPanelDirectPort)
				r.Post("/panel-domain/direct-port/open", s.openPanelDirectPort)
				r.Post("/panel-domain/direct-port/record", s.recordPanelDirectPortOpen)
				r.Get("/link", s.linkPage)
				r.Post("/link/role", s.setLinkRole)
				r.Post("/link/codes", s.createLinkCode)
				r.Post("/link/peers/{peerID}/remove", s.removeLinkPeer)
				r.Post("/link/pair", s.pairLink)
				r.Post("/link/forget", s.forgetLinkRelay)
				r.Post("/link/destinations", s.addLinkDestination)
				r.Post("/link/destinations/remove", s.removeLinkDestination)
				r.Post("/link/grants", s.setLinkGrant)
				r.Get("/updates", s.updatesPage)
				r.Post("/updates/check", s.checkUpdates)
				r.Post("/updates/install", s.installUpdate)
				r.Post("/updates/rollback", s.rollbackUpdate)
				r.Get("/updates/status", s.updateStatus)
				r.Get("/observability", s.observabilityPage)
				r.Post("/observability", s.saveObservability)
				r.Post("/observability/check", s.checkObservability)
				r.Post("/observability/enable", s.enableObservability)
				r.Post("/observability/disable", s.disableObservability)
				r.Get("/krill-backups", s.stateBackupPage)
				r.Post("/krill-backups", s.saveStateBackup)
				r.Post("/krill-backups/run", s.runStateBackup)
				r.Post("/krill-backups/enabled", s.setStateBackupEnabled)
			})

			r.Group(func(r chi.Router) {
				r.Use(auth.RequireRole(auth.RoleAdmin))
				r.Get("/topology", s.topology)
				r.Get("/topology/data", s.topologyData)
				r.Post("/members", s.createMember)
				r.Post("/members/{mID}/role", s.updateMemberRole)
				r.Post("/members/{mID}/remove", s.removeMember)
				r.Post("/destinations", s.createDestination)
				r.Post("/destinations/{destID}/delete", s.deleteDestination)
				r.Post("/registries", s.createRegistry)
				r.Post("/registries/{regID}/delete", s.deleteRegistry)
				r.Post("/api-tokens", s.createAPIToken)
				r.Post("/git-credentials", s.createGitCredential)
				r.Post("/git-credentials/{gcID}/delete", s.deleteGitCredential)
				r.Post("/db-servers", s.reservePort(s.createDBInstance))
				r.Post("/db-servers/{instID}/deploy", s.deployDBInstance)
				r.Post("/db-servers/{instID}/start", s.startDBInstance)
				r.Post("/db-servers/{instID}/stop", s.stopDBInstance)
				r.Post("/db-servers/{instID}/version", s.versionDBInstance)
				r.Post("/db-servers/{instID}/external-port", s.reservePort(s.setDBInstanceExternalPort))
				r.Post("/db-servers/{instID}/node", s.migrateDBInstanceNode)
				r.Post("/db-servers/{instID}/delete", s.deleteDBInstance)
				r.Get("/notifications", s.listNotifications)
				r.Post("/notifications", s.saveNotifications)
				r.Post("/notifications/test", s.testNotification)
				r.Post("/notifications/digest", s.sendDigestNow)
				r.Post("/projects", s.createProject)
				r.Post("/projects/{projID}/delete", s.deleteProject)
				r.Post("/projects/{projID}/rename", s.renameProject)
				r.Post("/projects/{projID}/environments", s.createEnvironment)
				r.Get("/projects/{projID}/environments/{envID}/settings", s.envSettingsPage)
				r.Post("/projects/{projID}/environments/{envID}/clone", s.cloneEnvironment)
				r.Post("/projects/{projID}/environments/{envID}/delete", s.deleteEnvironment)
				r.Post("/projects/{projID}/environments/{envID}/apps", s.createApp)
				r.Post("/projects/{projID}/environments/{envID}/apps/{appID}/delete", s.deleteApp)
				r.Post("/projects/{projID}/environments/{envID}/apps/{appID}/registry", s.setAppRegistry)
				r.Post("/projects/{projID}/environments/{envID}/apps/{appID}/git-credential", s.setAppGitCredential)
				r.Post("/projects/{projID}/environments/{envID}/apps/{appID}/build", s.saveBuild)
				r.Post("/projects/{projID}/environments/{envID}/apps/{appID}/placement", s.savePlacement)
				r.Post("/projects/{projID}/environments/{envID}/apps/{appID}/domains", s.addDomain)
				r.Post("/projects/{projID}/environments/{envID}/apps/{appID}/domains/{domainID}/tls", s.toggleDomainTLS)
				r.Post("/projects/{projID}/environments/{envID}/apps/{appID}/domains/{domainID}/exposure", s.setDomainExposure)
				r.Post("/projects/{projID}/environments/{envID}/apps/{appID}/domains/{domainID}/delete", s.deleteDomain)
				r.Post("/projects/{projID}/environments/{envID}/apps/{appID}/domains/{domainID}/redirect", s.setDomainRedirect)
				r.Post("/projects/{projID}/environments/{envID}/apps/{appID}/domains/{domainID}/primary", s.makeDomainPrimary)
				r.Post("/projects/{projID}/environments/{envID}/apps/{appID}/domains/{domainID}/basic-auth", s.addDomainBasicAuthUser)
				r.Post("/projects/{projID}/environments/{envID}/apps/{appID}/domains/{domainID}/basic-auth/delete", s.deleteDomainBasicAuthUser)
				r.Post("/projects/{projID}/environments/{envID}/apps/{appID}/domains/{domainID}/allowed-ips", s.setDomainAllowedIPs)
				r.Post("/projects/{projID}/environments/{envID}/systems", s.createSystem)
				r.Post("/projects/{projID}/environments/{envID}/systems/{systemID}/rename", s.renameSystem)
				r.Post("/projects/{projID}/environments/{envID}/systems/{systemID}/delete", s.deleteSystem)
				r.Post("/projects/{projID}/environments/{envID}/systems/{systemID}/apps", s.addSystemApp)
				r.Post("/projects/{projID}/environments/{envID}/systems/{systemID}/apps/{appID}/remove", s.removeSystemApp)
				r.Post("/projects/{projID}/environments/{envID}/buckets", s.createBucket)
				r.Post("/projects/{projID}/environments/{envID}/buckets/{bucketID}/rotate", s.rotateBucketKey)
				r.Post("/projects/{projID}/environments/{envID}/buckets/{bucketID}/revoke-previous", s.revokeBucketPrevKey)
				r.Post("/projects/{projID}/environments/{envID}/buckets/{bucketID}/delete", s.deleteBucket)
				r.Post("/projects/{projID}/environments/{envID}/buckets/{bucketID}/backups", s.addBucketBackup)
				r.Post("/projects/{projID}/environments/{envID}/buckets/{bucketID}/backups/{bbID}/toggle", s.toggleBucketBackup)
				r.Post("/projects/{projID}/environments/{envID}/buckets/{bucketID}/backups/{bbID}/delete", s.deleteBucketBackup)
				r.Post("/projects/{projID}/environments/{envID}/buckets/{bucketID}/backups/{bbID}/run", s.runBucketBackupNow)
				r.Post("/projects/{projID}/environments/{envID}/buckets/{bucketID}/backups/{bbID}/restore", s.restoreBucketBackup)
				r.Post("/projects/{projID}/environments/{envID}/databases", s.createLogicalDatabase)
				r.Post("/projects/{projID}/environments/{envID}/databases/{dbID}/delete", s.deleteLogicalDatabase)
				r.Post("/projects/{projID}/environments/{envID}/databases/{dbID}/backups", s.addBackup)
				r.Post("/projects/{projID}/environments/{envID}/databases/{dbID}/backups/{backupID}/delete", s.deleteBackup)
				r.Post("/projects/{projID}/environments/{envID}/databases/{dbID}/backups/{backupID}/toggle", s.toggleBackup)
				r.Post("/projects/{projID}/environments/{envID}/databases/{dbID}/backups/{backupID}/run", s.runBackupNow)
				r.Post("/projects/{projID}/environments/{envID}/databases/{dbID}/backups/{backupID}/restore", s.restoreBackup)
				r.Get("/projects/{projID}/environments/{envID}/databases/{dbID}/backups/{backupID}/objects", s.backupObjects)
				r.Get("/projects/{projID}/environments/{envID}/databases/{dbID}/backups/{backupID}/download", s.downloadBackup)
			})

			r.Get("/projects/{projID}", s.projectPage)
			r.Get("/projects/{projID}/environments/{envID}", s.projectPage)
			r.Get("/projects/{projID}/environments/{envID}/statuses", s.envStatuses)
			r.Get("/projects/{projID}/environments/{envID}/databases", s.envDatabasesPage)

			r.Route("/projects/{projID}/environments/{envID}/apps/{appID}", func(r chi.Router) {
				r.Get("/", s.appDetail)
				r.Get("/metrics/status", s.appMetricsStatus)
				r.Get("/status", s.appStatus)
				r.Get("/tags", s.appTags)
				r.Get("/logs", s.appLogs)
				r.Get("/deployments-list", s.listDeployments)
				r.Get("/deployments/{deployID}", s.deploymentLogPage)
				r.Get("/deployments/{deployID}/logs", s.deploymentLogWS)
				r.Group(func(r chi.Router) {
					r.Use(auth.RequireRole(auth.RoleAdmin))
					r.Post("/deploy", s.deployApp)
					r.Post("/apply-settings", s.applyAppSettings)
					r.Post("/deployments/{deployID}/rollback", s.rollbackApp)
					r.Post("/rebuild", s.rebuildApp)
					r.Post("/reload", s.reloadApp)
					r.Post("/stop", s.stopApp)
					r.Post("/env", s.saveEnv)
					r.Post("/advanced", s.saveAdvanced)
					r.Post("/volumes", s.reserveAppForm(oplock.AppPlacement, s.addVolume))
					r.Post("/volumes/{volID}/delete", s.deleteVolume)
					r.Post("/volumes/{volID}/owner", s.reserveAppForm(oplock.AppPlacement, s.setVolumeOwner))
					r.Post("/db-links", s.reserveAppForm(api.EnvReservationLock, s.addDBLink))
					r.Post("/db-links/{linkID}/delete", s.deleteDBLink)
					r.Post("/bucket-links", s.reserveAppForm(api.EnvReservationLock, s.addBucketLink))
					r.Post("/bucket-links/{linkID}/delete", s.deleteBucketLink)
					r.Post("/volumes/{volID}/backups", s.addVolumeBackup)
					r.Post("/volumes/backups/{vbID}/toggle", s.toggleVolumeBackup)
					r.Post("/volumes/backups/{vbID}/delete", s.deleteVolumeBackup)
					r.Post("/volumes/backups/{vbID}/run", s.runVolumeBackupNow)
					r.Post("/volumes/backups/{vbID}/restore", s.restoreVolumeBackup)
					r.Get("/volumes/backups/{vbID}/objects", s.volumeBackupObjects)
					r.Get("/volumes/backups/{vbID}/download", s.downloadVolumeBackup)
					r.Post("/ports", s.reserveAppForm(api.ContainerPortLock, s.reservePort(s.addAppPort)))
					r.Post("/link", s.saveAppLink)
					r.Post("/metrics/enable", s.reserveAppForm(api.EnvReservationLock, s.reserveAppForm(api.ContainerPortLock, s.enableAppMetrics)))
					r.Post("/metrics/disable", s.disableAppMetrics)
					r.Post("/metrics/endpoints", s.reserveAppForm(api.ContainerPortLock, s.addAppMetricsEndpoint))
					r.Post("/metrics/endpoints/{epID}/delete", s.deleteAppMetricsEndpoint)
					r.Post("/metrics/token-env", s.reserveAppForm(api.EnvReservationLock, s.setAppMetricsTokenEnv))
					r.Post("/metrics/token/rotate", s.rotateAppMetricsToken)
					r.Post("/ports/{portID}/delete", s.deleteAppPort)
					r.Post("/autodeploy/enable", s.enableAutoDeploy)
					r.Post("/autodeploy/disable", s.disableAutoDeploy)
					r.Post("/autodeploy/regenerate", s.regenerateWebhookSecret)
					r.Get("/terminal/ws", s.appTerminal)
				})
			})

			r.Get("/projects/{projID}/environments/{envID}/databases/{dbID}", s.logicalDatabaseDetail)
			r.Get("/projects/{projID}/environments/{envID}/buckets/{bucketID}", s.bucketDetail)
		})
	})

	return r
}
