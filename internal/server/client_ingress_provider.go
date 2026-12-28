package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/mcpsrv"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/traefik"
)

type clientIngressProvider struct {
	pool      *pgxpool.Pool
	publisher *traefik.IngressSnapshotPublisher
	backends  *ClientIngressBackends
}

// ClientIngressBackends supplies the candidate owner and gateway-local
// credential paths. Neither a raw locator nor a private key is an input.
type ClientIngressBackends struct {
	Owner                           *link.IngressReplicaOwner
	GatewayCertFile, GatewayKeyFile string
	Fixed                           *docker.IngressTask
	Host                            string
	DomainID                        int64
	PanelUpstream                   string
	Config                          config.Config
	Engine                          docker.Engine
	Link                            *link.Service
	Trial                           *traefik.InstalledIngressTrial
	ResolveLegacy                   func(context.Context, []IngressLegacyApp) ([]traefik.HTTPApp, error)
}

type IngressLegacyApp struct {
	OrgID, AppID int64
	Port         int32
	Domains      []traefik.Domain
}

func InstalledIngressHTTP(pool *pgxpool.Pool, publisher *traefik.IngressSnapshotPublisher, backends *ClientIngressBackends, tokens panel.Tokens, svc *api.Service) http.Handler {
	q := db.New(pool)
	s := New(backends.Config, auth.NewService(q), org.NewService(q), q, nil, backends.Engine, nil, nil)
	s.SetDraftTransactions(deploy.PoolConfigTx(pool))
	s.link = backends.Link
	s.panel.tokens = tokens
	s.panel.upstream = backends.PanelUpstream
	s.panel.ingress = &clientIngressProvider{pool, publisher, backends}
	routes := s.newRouter()
	routes.Get(traefik.InstalledIngressProviderPath, s.gatewayConfig)
	routes.Get(link.EgressConfigPath, s.egressConfig)
	legacy := &Server{q: s.q}
	legacy.panel.tokens, legacy.panel.upstream = tokens, backends.PanelUpstream
	routes.Get(panel.ProviderPath, legacy.gatewayConfig)

	if svc != nil {
		svc.SetEnvTransactions(s.draftTx)
		s.apiSvc, s.apiAuth = svc, api.NewAuthenticator(q, s.org)
		s.apiLimiter = newTokenLimiter(apiTokenRateLimit, apiTokenRateWindow)
		svc.SetInstanceURL(s.baseURL)
		svc.SetMetricsInterval(s.cfg.MetricsInterval)
		svc.SetResourceDefaults(s.cfg.DefaultMemoryLimit, s.cfg.DefaultCPULimit)
		svc.SetLink(backends.Link, nil)
		svc.SetInstalledIngressDiagnostics(backends.Trial, publisher)
		mcp := mcpsrv.NewInstalledIngress(svc, s.cfg.MCPSessionTimeout).Handler()
		routes.With(s.RequireAPIToken).Handle("/mcp", mcp)
		routes.With(s.RequireAPIToken).Handle("/mcp/*", mcp)
		routes.Route("/api/v1", func(r chi.Router) {
			r.Use(s.RequireAPIToken)
			r.Get("/whoami", s.apiWhoami)
			r.Get("/link/ingress", linkRead(s.apiSvc.LinkIngressStatus))
			s.mountIngressCommands(r, "start", "confirm", "return")
			r.Get("/apps", s.apiListApps)
			r.Get("/apps/", s.apiListApps)
			r.Get("/deployments/{deployID}", s.apiDeploymentStatus)
			r.Handle("/apps/*", http.HandlerFunc(s.apiInstalledIngressAppRouter))
			r.Handle("/*", http.HandlerFunc(installedIngressAPIDenied))
		})
	} else {
		for _, path := range []string{"/api/v1", "/api/v1/*", "/mcp", "/mcp/*"} {
			routes.Handle(path, http.NotFoundHandler())
		}
	}
	routes.Mount("/", s.installedIngressPanel())
	return routes
}

func installedIngressAPIDenied(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		http.NotFound(w, r)
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusLocked)
		writeAPIJSON(w, map[string]string{
			"code": string(api.CodeIngressGatewayLocked), "message": api.IngressGatewayLockedMessage,
			"request_id": middleware.GetReqID(r.Context()),
		})
	}
}

func (s *Server) installedIngressPanel() chi.Router {
	r := chi.NewRouter()
	r.Use(s.requireInstalledPanelHost, middleware.GetHead)
	s.mountLogin(r)
	locked := func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			http.NotFound(w, r)
		default:
			http.Error(w, api.IngressGatewayLockedMessage, http.StatusLocked)
		}
	}
	r.NotFound(locked)
	r.MethodNotAllowed(locked)
	r.Group(func(r chi.Router) {
		s.panelSession(r)
		r.Get("/", s.home)
		r.Get("/orgs", s.listOrgs)
		r.Get("/orgs/switcher", s.orgSwitcher)
		r.Post("/lang", s.setLanguage)
		r.Get("/account/password", s.accountPasswordPage)
		r.Post("/account/password", s.accountPasswordSubmit)
		r.Route("/orgs/{orgID}", func(r chi.Router) {
			r.Use(auth.RequireOrgMember(s.org))
			r.Get("/", s.orgDashboard)
			r.Get("/search", s.orgSearch)
			r.Get("/settings", s.settingsOverview)
			r.Get("/account/password", s.orgAccountPasswordPage)
			r.Post("/account/password", s.orgAccountPasswordSubmit)
			r.With(auth.RequireInstanceAdmin()).Get("/panel-domain", s.panelDomainPage)
			r.Get("/projects/{projID}", s.projectPage)
			r.Get("/projects/{projID}/environments/{envID}", s.projectPage)
			r.Get("/projects/{projID}/environments/{envID}/statuses", s.envStatuses)
			r.Route("/projects/{projID}/environments/{envID}/apps/{appID}", func(r chi.Router) {
				r.Get("/", s.appDetail)
				r.Get("/status", s.appStatus)
				r.Get("/logs", s.appLogs)
				r.Get("/deployments-list", s.listDeployments)
				r.Get("/deployments/{deployID}", s.deploymentLogPage)
				r.Get("/deployments/{deployID}/logs", s.deploymentLogWS)
				r.With(auth.RequireRole(auth.RoleAdmin)).Post("/env", s.saveEnv)
			})
		})
	})
	return r
}

func (s *Server) requireInstalledPanelHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.viaGateway(r) {
			http.NotFound(w, r)
			return
		}
		row, err := s.panelRow(r.Context())
		if err != nil {
			logFrom(r).Error("installed ingress panel settings read failed", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if row.State == panel.StateOff || panel.RequestHost(r) != row.Host {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// SetClientIngressPublisher is explicit internal wiring for a candidate. It is
// not called by ordinary startup and does not change the gateway service.
// An owner must be wired before the deployer starts and run by its assembly.
func (s *Server) SetClientIngressPublisher(pool *pgxpool.Pool, publisher *traefik.IngressSnapshotPublisher, backends *ClientIngressBackends) error {
	if backends != nil && backends.Owner != nil {
		if s.deployer == nil || backends.Owner.Publisher() != publisher {
			return errors.New("ingress candidate requires a shared publisher and deployer")
		}
		s.deployer.SetIngress(backends.Owner)
	}
	s.panel.ingress = &clientIngressProvider{pool, publisher, backends}
	return nil
}

func (s *Server) clientIngressConfig(w http.ResponseWriter, r *http.Request) {
	if len(r.Header.Values(panel.ProviderHeader)) != 1 || len(r.Header.Values(panel.ForwardedHeader)) != 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	body, err := s.panel.ingress.publisher.Refresh(ctx, s.clientIngressGraph)
	if err != nil {
		logFrom(r).Error("gatewayConfig: client ingress snapshot not ready", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if _, err := io.WriteString(w, body); err != nil {
		logFrom(r).Warn("gatewayConfig: write failed", "err", err)
	}
}

func (s *Server) clientIngressGraph(ctx context.Context) (map[string]any, error) {
	return s.ingressGraph(ctx, false)
}

func CheckFixedIngressRoutes(ctx context.Context, pool *pgxpool.Pool, tokens panel.Tokens, backends *ClientIngressBackends) error {
	s := &Server{}
	s.panel.tokens, s.panel.upstream = tokens, backends.PanelUpstream
	s.panel.ingress = &clientIngressProvider{pool: pool, backends: backends}
	_, err := s.ingressGraph(ctx, true)
	return err
}

func (s *Server) ingressGraph(ctx context.Context, preparing bool) (map[string]any, error) {
	type scopedApp struct {
		orgID, id int64
		domains   []db.Domain
	}
	var input []scopedApp
	var legacy []IngressLegacyApp
	var panels map[string]any
	options := s.panel.ingress.backends
	err := pgx.BeginTxFunc(ctx, s.panel.ingress.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		q := db.New(tx)
		row, err := q.GetPanelGateway(ctx)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if errors.Is(err, pgx.ErrNoRows) {
			row.State = panel.StateOff
		}
		if row.State != panel.StateOff && (s.panel.upstreamErr != nil || s.panel.upstream == "" || s.panel.tokens.Forwarded == "") {
			return errors.New("client ingress panel upstream is not ready")
		}
		orgs, err := q.ListOrganizations(ctx)
		if err != nil {
			return err
		}
		var ids []int64
		orgByApp := make(map[int64]int64)
		for _, org := range orgs {
			apps, err := q.ListApplicationIDsByOrg(ctx, org.ID)
			if err != nil {
				return err
			}
			for _, app := range apps {
				orgByApp[app] = org.ID
			}
			ids = append(ids, apps...)
		}
		rows, err := q.ListDomainsByApplicationIDs(ctx, ids)
		if err != nil {
			return err
		}
		domains := make(map[int64][]db.Domain)
		for _, row := range rows {
			domains[row.ApplicationID] = append(domains[row.ApplicationID], row)
		}
		fixed := options != nil && options.Fixed != nil
		selected := false
		for _, id := range ids {
			item := scopedApp{orgID: orgByApp[id], id: id, domains: domains[id]}
			if !fixed || id == options.Fixed.AppID {
				if fixed {
					if item.orgID != options.Fixed.OrgID || len(item.domains) != 1 || item.domains[0].ID != options.DomainID ||
						item.domains[0].ViaRelay == preparing || !FixedIngressDomain(item.domains[0], options.Host) {
						return errors.New("installed ingress no longer owns the selected domain")
					}
					selected = true
				}
				input = append(input, item)
				continue
			}
			for _, domain := range item.domains {
				if domain.Host == options.Host || domain.ViaRelay {
					return errors.New("installed ingress refuses a second route on the relay")
				}
			}
			ds := deploy.TraefikDomains(item.domains)
			if !(traefik.HTTPApp{Name: docker.ServiceName(id), Domains: ds}).HasRoutes() {
				continue
			}
			saved, err := q.GetApplication(ctx, id)
			if err != nil {
				return err
			}
			legacy = append(legacy, IngressLegacyApp{OrgID: item.orgID, AppID: id, Port: saved.Port, Domains: ds})
		}
		if fixed && (!selected || row.State != panel.StateOff && row.Host == options.Host) {
			return errors.New("installed ingress route is missing or conflicts with the panel")
		}
		panels = panel.DynamicConfig(panel.SettingsFromRow(row), s.panel.upstream, s.panel.tokens.Forwarded)
		return nil
	})
	if err != nil {
		return nil, err
	}
	var apps []traefik.HTTPApp
	if options != nil && options.Fixed != nil {
		if options.ResolveLegacy == nil {
			return nil, errors.New("installed ingress has no legacy route verifier")
		}
		apps, err = options.ResolveLegacy(ctx, legacy)
		if err != nil {
			return nil, err
		}
	}
	if preparing {
		return nil, nil
	}
	for _, item := range input {
		app := traefik.HTTPApp{Name: docker.ServiceName(item.id), Domains: deploy.TraefikDomains(item.domains)}
		if options != nil && options.Owner != nil && app.HasRoutes() {
			endpoints, err := options.Owner.Endpoints(item.orgID, item.id)
			if err != nil {
				return nil, err
			}
			if options.Fixed != nil && (len(endpoints) != 1 || endpoints[0].Binding != *options.Fixed) {
				return nil, errors.New("installed ingress has no attested helper for its fixed task")
			}
			if len(endpoints) == 0 {
				continue
			}
			app.ServiceID, app.NetworkID = endpoints[0].Binding.ServiceID, endpoints[0].Binding.NetworkID
			for _, endpoint := range endpoints {
				app.Backends = append(app.Backends, endpoint.HTTPBackend(options.GatewayCertFile, options.GatewayKeyFile))
			}
		}
		apps = append(apps, app)
	}
	return s.panel.ingress.publisher.ClientGraph(apps, panels)
}

func FixedIngressDomain(domain db.Domain, host string) bool {
	return domain.Host == host && domain.Exposed && domain.Tls && !domain.RedirectToPrimary &&
		domain.Paths == "" && domain.BasicAuthUsers == "" && domain.AllowedIps == ""
}
