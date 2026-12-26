package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/traefik"
	"github.com/proshik/krill/internal/web"
	"github.com/proshik/krill/internal/web/templates"
)

const ingressStateDir = traefik.InstalledIngressStateDir
const ingressSocket = "/var/run/docker.sock"
const ingressUnit = "krill.service"
const ingressRecoveryUnit = "krill-ingress-recovery.service"
const ingressWindow = 75 * time.Second
const ingressMaxGraph = 64 << 10

func ingressMaintenanceHandler(legacy, guarded []byte, token string) http.Handler {
	static := http.StripPrefix("/static/", http.FileServerFS(web.Static()))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Path {
		case panel.ProviderPath, traefik.InstalledIngressProviderPath:
			if r.Method != http.MethodGet || len(r.Header.Values(panel.ProviderHeader)) != 1 ||
				len(r.Header.Values(panel.ForwardedHeader)) != 0 || !panel.Matches(r.Header.Get(panel.ProviderHeader), token) {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			body := legacy
			if r.URL.Path == traefik.InstalledIngressProviderPath {
				body = guarded
			}
			if _, err := w.Write(body); err != nil {
				slog.Warn("ingress maintenance provider response failed", "err", err)
			}
		case "/login":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if err := templates.Login("", false).Render(r.Context(), w); err != nil {
				slog.Warn("ingress maintenance login view failed", "err", err)
			}
		default:
			if strings.HasPrefix(r.URL.Path, "/static/") {
				static.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
		}
	})
}

var errIngressTargetUnavailable = errors.New("confirmed ingress application task unavailable")

func ingressStartup(ctx context.Context) (bool, error) {
	boot, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if _, err := os.Lstat(ingressStateDir); errors.Is(err, os.ErrNotExist) {
		if !inIngressUnit(ingressUnit) || !installedIngressHost(boot) || !ingressUsesLocalDocker(os.Getenv("KRILL_DOCKER_HOST")) {
			return false, nil
		}
		api, err := localIngressDocker()
		if err != nil {
			return true, err
		}
		defer api.Close()
		return false, unownedIngressGateway(boot, api)
	} else if err != nil {
		return true, err
	}
	if !installedIngressHost(boot) || !inIngressUnit(ingressUnit) {
		return true, errors.New("installed ingress state requires the Krill systemd unit")
	}
	api, err := localIngressDocker()
	if err != nil {
		return true, err
	}
	defer api.Close()
	if _, err := os.Lstat(ingressStateDir + "/trial"); errors.Is(err, os.ErrNotExist) {
		return false, unownedIngressGateway(boot, api)
	} else if err != nil {
		return true, err
	}
	trial, err := traefik.OpenInstalledIngressTrial(api, ingressStateDir, false)
	if err != nil {
		return true, err
	}
	view, err := trial.View(boot)
	if err != nil || view.Epoch == "" {
		return true, errors.Join(errors.New("installed ingress intent is unknown"), err)
	}
	if view.Released {
		return false, unownedIngressGateway(boot, api)
	}
	cfg, err := config.Load()
	if err != nil {
		return true, errors.New("cannot load installed maintenance configuration")
	}
	secret.Init(cfg.SecretKey)
	plan := view.Plan
	if plan.OperationID != "" {
		store := installedOperations(cfg)
		trial.SetReturnFence(store.returnHeld)
		if plan.ManagementBinding != managementBinding(cfg) {
			return true, errors.New("installed ingress management binding changed")
		}
		if view.Draining || view.Phase == "returning" || view.Phase == traefik.InstalledIngressReturned || store.returnHeld(plan.OperationID, view.Epoch) {
			return true, serveIngressReturn(ctx, boot, cfg, trial, view)
		}
		if view.Phase == "prepared" || view.Phase == "armed" {
			// The worker arms recovery before stopping stock. Until selection
			// commits, the fixed runtime cannot serve this epoch.
			pool, _, _, err := openIngressDB(boot, cfg, plan)
			if err != nil {
				return true, err
			}
			_, _, selectedErr := fixedIngressDomain(boot, pool, plan.Host, true)
			pool.Close()
			if view.Phase == "prepared" || selectedErr != nil || !time.Now().Before(view.Due) {
				return true, serveIngressReturn(ctx, boot, cfg, trial, view)
			}
		}
	}
	if err := trial.CheckMaintenance(boot, view.Epoch); err != nil {
		return true, err
	}
	if plan.App != nil {
		err := serveFixedIngress(ctx, boot, api, cfg, trial, view)
		if errors.Is(err, errIngressTargetUnavailable) {
			// The fixed runtime has released operator.lock, so return can claim it.
			return true, serveIngressReturn(ctx, boot, cfg, trial, view)
		}
		return true, err
	}
	upstream, err := panel.Upstream(cfg.AdvertiseAddr, cfg.ListenAddr)
	if err != nil || upstream+panel.ProviderPath != plan.LegacyURL || !ingressUsesLocalDocker(cfg.DockerHost) {
		return true, errors.New("installed ingress provider address or Docker configuration changed")
	}
	plain, err := readMaintenancePanelGraph(boot, cfg.DatabaseURL, upstream, plan)
	if err != nil {
		return true, err
	}
	protected, err := view.GuardGraph(plain)
	if err != nil {
		return true, err
	}
	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return true, err
	}
	srv := &http.Server{Handler: ingressMaintenanceHandler(plain, protected, plan.Token), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	closed := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = srv.Close()
		case <-closed:
		}
	}()
	slog.Info("installed ingress maintenance publisher ready", "epoch", view.Epoch)
	err = srv.Serve(listener)
	close(closed)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return true, err
}

func readMaintenancePanelGraph(ctx context.Context, databaseURL, upstream string, plan traefik.InstalledIngressPlan) ([]byte, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, errors.New("cannot open the maintenance database reader")
	}
	defer pool.Close()
	var graph map[string]any
	err = pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var empty bool
		const emptyInstall = `SELECT NOT EXISTS (SELECT 1 FROM applications UNION ALL SELECT 1 FROM db_instances)`
		if err := tx.QueryRow(ctx, emptyInstall).Scan(&empty); err != nil || !empty {
			return errors.New("installed ingress requires no applications or managed databases")
		}
		q := db.New(tx)
		row, err := q.GetLinkSettings(ctx)
		if err != nil || row.Role != link.RoleClient || !row.PairedAt.Valid {
			return errors.New("installed ingress requires an already paired client role")
		}
		saved, err := q.GetPanelGateway(ctx)
		if err != nil {
			return errors.New("cannot read the installed ingress panel configuration")
		}
		settings := panel.SettingsFromRow(saved)
		if settings.State != panel.StatePending || settings.Host != plan.Host || len(settings.AllowedIPs) != 0 {
			return errors.New("installed ingress requires the same pending panel without source restrictions")
		}
		plain, err := secret.Dec(saved.Secret)
		if err != nil || plain == "" {
			return errors.New("cannot authenticate installed ingress provider credentials")
		}
		tokens := panel.DeriveTokens(plain)
		if !panel.Matches(tokens.Provider, plan.Token) {
			return errors.New("installed ingress provider token changed")
		}
		graph = panel.DynamicConfig(settings, upstream, tokens.Forwarded)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(graph)
}

func ingressUsesLocalDocker(host string) bool {
	if host == "" {
		host = os.Getenv("DOCKER_HOST")
	}
	return host == "" || host == "unix://"+ingressSocket
}

func unownedIngressGateway(ctx context.Context, api *client.Client) error {
	s, _, err := api.ServiceInspectWithRaw(ctx, traefik.ServiceName, swarm.ServiceInspectOptions{})
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return errors.New("cannot verify that the gateway is unowned")
	}
	if _, ok := s.Spec.Labels[docker.IngressGatewayEpochLabel]; ok {
		return errors.New("gateway has an ingress ownership marker without a valid maintenance intent")
	}
	return nil
}

func checkIngressNoSwarmRoutes(ctx context.Context, api *client.Client) error {
	services, err := api.ServiceList(ctx, swarm.ServiceListOptions{})
	if err != nil {
		return errors.New("cannot enumerate the live Swarm routes")
	}
	for _, s := range services {
		for k := range s.Spec.Labels {
			if strings.HasPrefix(strings.ToLower(k), "traefik.") {
				return errors.New("installed ingress cannot safely replace live Swarm routing labels")
			}
		}
	}
	return nil
}

func readLegacyIngressProvider(ctx context.Context, api *client.Client) (plan traefik.InstalledIngressPlan, err error) {
	legacy, err := traefik.InspectLegacyIngressGateway(ctx, api)
	if err != nil {
		return plan, err
	}
	gateway, _, err := api.ServiceInspectWithRaw(ctx, legacy.Service, swarm.ServiceInspectOptions{})
	if err != nil || gateway.Version.Index != legacy.Version || gateway.Spec.TaskTemplate.ContainerSpec == nil {
		return plan, errors.New("legacy gateway changed during preflight")
	}
	var endpoint, token string
	var private bool
	for _, arg := range gateway.Spec.TaskTemplate.ContainerSpec.Args {
		if v, ok := strings.CutPrefix(arg, "--providers.http.endpoint="); ok {
			if endpoint != "" {
				return plan, errors.New("ambiguous legacy provider endpoint")
			}
			endpoint = v
		}
		if v, ok := strings.CutPrefix(arg, "--providers.http.headers."+panel.ProviderHeader+"="); ok {
			if token != "" {
				return plan, errors.New("ambiguous legacy provider token")
			}
			token = v
		}
		private = private || arg == "--providers.swarm.exposedByDefault=false"
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Path != panel.ProviderPath || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.User != nil ||
		u.Port() == "" || !localIngressHost(u.Hostname()) || len(token) != 64 || !private {
		return plan, errors.New("installed ingress requires the stock authenticated local provider and explicit Swarm exposure")
	}
	u.Path = traefik.InstalledIngressProviderPath
	return traefik.InstalledIngressPlan{Baseline: legacy, LegacyURL: endpoint, CandidateURL: u.String(), Token: token}, nil
}

func readIngressBaseline(ctx context.Context, api *client.Client) (plan traefik.InstalledIngressPlan, err error) {
	if err := checkIngressNoSwarmRoutes(ctx, api); err != nil {
		return plan, err
	}
	plan, err = readLegacyIngressProvider(ctx, api)
	if err != nil {
		return plan, err
	}
	graph, err := fetchIngressGraph(ctx, plan.LegacyURL, plan.Token)
	if err != nil {
		return plan, err
	}
	var decoded struct {
		HTTP struct {
			Routers map[string]struct{ Rule string }
		}
	}
	if err := json.Unmarshal(graph, &decoded); err != nil || len(decoded.HTTP.Routers) != 2 {
		return plan, errors.New("legacy graph is not a pending panel-only graph")
	}
	rule, ok := strings.CutPrefix(decoded.HTTP.Routers["krill-panel-https"].Rule, "Host(`")
	host, full := strings.CutSuffix(rule, "`)")
	if normalized, err := panel.NormalizeHost(host); !ok || !full || err != nil || normalized != host {
		return plan, errors.New("legacy panel graph did not identify one host")
	}
	leaf, err := observeIngressPanel(ctx, host)
	if err != nil {
		return plan, err
	}
	plan.Host, plan.Graph, plan.Leaf = host, sha256.Sum256(graph), leaf
	return plan, nil
}

func localIngressHost(host string) bool {
	ip := net.ParseIP(host)
	if ip == nil || ip.IsUnspecified() {
		return false
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if p, _, err := net.ParseCIDR(a.String()); err == nil && p.Equal(ip) {
			return true
		}
	}
	return false
}

func fetchIngressGraph(ctx context.Context, endpoint, token string) ([]byte, error) {
	data, err := fetchProviderBody(ctx, endpoint, token)
	if err != nil {
		return nil, err
	}
	return canonicalIngressGraph(data)
}

func verifyStockProvider(ctx context.Context, endpoint, token string, panelOff bool) error {
	data, err := fetchProviderBody(ctx, endpoint, token)
	if err != nil {
		return err
	}
	if panelOff {
		if !bytes.Equal(bytes.TrimSpace(data), []byte(`{}`)) {
			return errors.New("unexpected stock provider routes")
		}
		return nil
	}
	_, err = canonicalIngressGraph(data)
	return err
}

func fetchProviderBody(ctx context.Context, endpoint, token string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errors.New("invalid installed ingress provider endpoint")
	}
	req.Header.Set(panel.ProviderHeader, token)
	transport := &http.Transport{DisableKeepAlives: true}
	res, err := transport.RoundTrip(req)
	if err != nil || res == nil {
		return nil, errors.New("installed ingress provider is not reachable")
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, ingressMaxGraph+1))
	if err != nil || res.StatusCode != http.StatusOK || len(data) > ingressMaxGraph {
		return nil, errors.New("installed ingress provider did not return its authenticated graph")
	}
	return data, nil
}

func canonicalIngressGraph(data []byte) ([]byte, error) {
	var graph map[string]any
	if err := json.Unmarshal(data, &graph); err != nil || len(graph) != 1 || graph["http"] == nil {
		return nil, errors.New("installed ingress provider did not return an HTTP-only graph")
	}
	return json.Marshal(graph)
}

func observeIngressPanel(ctx context.Context, host string) (leaf [32]byte, err error) {
	transport := &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
	}}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for _, scheme := range []string{"http", "https"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+host+"/login", nil)
		if err != nil {
			return leaf, err
		}
		res, err := transport.RoundTrip(req)
		if err != nil {
			return leaf, fmt.Errorf("direct panel %s route is unverified: %w", scheme, err)
		}
		if scheme == "http" {
			_ = res.Body.Close()
			if res.StatusCode < 300 || res.StatusCode >= 400 || res.Header.Get("Location") != "https://"+host+"/login" {
				return leaf, errors.New("direct HTTP did not redirect to the expected HTTPS panel")
			}
			continue
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, ingressMaxGraph))
		_ = res.Body.Close()
		if err != nil || res.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`action="/login"`)) ||
			res.TLS == nil || len(res.TLS.VerifiedChains) == 0 {
			return leaf, errors.New("direct HTTPS did not prove a trusted panel login route")
		}
		leaf = sha256.Sum256(res.TLS.PeerCertificates[0].Raw)
	}
	return leaf, nil
}
