package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/client"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/hostshare"
	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/traefik"
)

type ingressController struct {
	cfg    config.Config
	pool   *pgxpool.Pool
	link   *link.Service
	busy   func(context.Context) string
	trial  *traefik.InstalledIngressTrial
	steady func() bool
}

func managementBinding(cfg config.Config) string {
	return secret.Fingerprint("installed ingress management v1", []byte(strings.Join([]string{cfg.ListenAddr, cfg.AdvertiseAddr, cfg.DatabaseURL, cfg.DockerHost}, "\x00")))
}

func installedOperations(cfg config.Config) operationStore {
	store := operationStore{dir: ingressStateDir, legacy: "krill ingress operations v1:" + managementBinding(cfg)}
	// Receipt history belongs to the installation, not to a particular DB
	// login. The live plan and start fingerprint still bind the exact config.
	if pool, err := pgxpool.ParseConfig(cfg.DatabaseURL); err == nil && ingressUsesLocalDocker(cfg.DockerHost) {
		conn := pool.ConnConfig
		database := strings.Join([]string{conn.Host, strconv.Itoa(int(conn.Port)), conn.Database}, "\x00")
		store.identity = "krill ingress operations v3:" + secret.Fingerprint("installed ingress history", []byte(database))
		store.v2 = "krill ingress operations v2:" + secret.Fingerprint("installed ingress history", []byte(strings.Join([]string{cfg.ListenAddr, cfg.AdvertiseAddr, database}, "\x00")))
	}
	return store
}

func serveIngressReturn(ctx, boot context.Context, cfg config.Config, t *traefik.InstalledIngressTrial, v traefik.InstalledIngressView) error {
	if !cfg.AgentAPIEnabled || v.Plan.App == nil || v.Plan.OperationID == "" || v.Plan.ManagementBinding != managementBinding(cfg) {
		return errOperationStorage
	}
	pool, _, _, err := openIngressDB(boot, cfg, v.Plan)
	if err != nil {
		return err
	}
	defer pool.Close()
	svc := api.NewService(db.New(pool), nil, nil)
	controller := &ingressController{cfg: cfg, pool: pool, trial: t}
	svc.SetIngressLifecycle(controller.command)
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return err
	}
	defer ln.Close()
	srv := &http.Server{Handler: server.IngressReturnHTTP(pool, cfg, svc), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	slog.Info("serving restricted ingress return API")
	err = srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (c *ingressController) command(ctx context.Context, id api.Identity, verb string, in api.IngressCommand) (out api.IngressResult, err error) {
	// Raw systemd, Docker and database errors must not cross the agent boundary.
	defer func() {
		var safe *api.Error
		if err != nil && !errors.As(err, &safe) {
			err = api.Unavailable("installed ingress state could not be verified")
		}
	}()
	if !secret.Enabled() || !ingressUsesLocalDocker(c.cfg.DockerHost) {
		return out, api.Conflict("local encrypted installation required")
	}
	if verb == "reserve" || verb == "release" {
		return c.relay(ctx, id, verb, in)
	}
	if !installedIngressHost(ctx) || !inIngressUnit(ingressUnit) {
		return out, api.Conflict("installed systemd client required")
	}
	store := installedOperations(c.cfg)
	engine, err := localIngressDocker()
	if err != nil {
		return out, err
	}
	defer engine.Close()
	if verb == "operation" {
		_, v, err := operationTrial(ctx, engine, store)
		if err != nil {
			return out, err
		}
		b, err := store.loadForTrial(ctx, c.cfg, v)
		if err != nil {
			return out, err
		}
		if b.current() == nil && (c.trial != nil || v.Plan.OperationID != "") {
			return out, errOperationStorage
		}
		if in.OperationID == "current" {
			in.OperationID = b.head()
			if in.OperationID == "none" {
				return api.IngressResult{Head: "none"}, nil
			}
		}
		for _, op := range b.Entries {
			if op.ID == in.OperationID {
				if op == b.current() {
					if err := observeOperation(ctx, op, v); err != nil {
						return out, err
					}
				}
				return op.result(b.head()), nil
			}
		}
		return out, api.NotFound("unknown ingress operation")
	}
	unlock, err := lockIngressOperation(ctx, store)
	if err != nil {
		// An actor can be between the two process stops; a repeat is a receipt read only.
		if b, e := store.load(); e == nil && b.head() == in.OperationID && b.current() != nil {
			if a := b.current().action(verb, in.Attempt); a != nil && (a.State == "running" || a.State == "submitted") {
				return b.current().result(b.head()), nil
			}
		}
		return out, api.Conflict("ingress operator or update busy")
	}
	var dispatch string
	func() {
		defer unlock()
		out, dispatch, err = c.mutate(ctx, id, verb, in, engine, store)
	}()
	if err != nil || dispatch == "" {
		return out, err
	}
	slog.Info("ingress transition submitted", "operation", out.OperationID, "action", verb, "attempt", in.Attempt, "token_id", id.TokenID, "user_id", id.UserID, "org_id", id.OrgID)
	if err := launchTransition(context.WithoutCancel(ctx), dispatch); err != nil {
		return out, api.Unavailable("ingress dispatch uncertain; inspect operation " + out.OperationID)
	}
	return out, nil
}

func (c *ingressController) relay(ctx context.Context, id api.Identity, verb string, in api.IngressCommand) (out api.IngressResult, err error) {
	if c.trial != nil || !c.cfg.IngressRelay || c.link == nil || c.link.Role() != link.RoleRelay || os.Geteuid() != 0 {
		return out, api.Conflict("enabled local ingress relay required")
	}
	engine, err := localIngressDocker()
	if err != nil {
		return out, err
	}
	defer engine.Close()
	plan, err := readLegacyIngressProvider(ctx, engine)
	if err != nil {
		return out, err
	}
	pool, _, _, err := openIngressDB(ctx, c.cfg, plan)
	if err != nil {
		return out, err
	}
	defer pool.Close()
	changed, err := hostshare.NewStore(pool).ChangeIngressHost(ctx, in.Host, in.Peer, in.ExpectedPeerID, verb == "reserve", newAction(id).authorized)
	if errors.Is(err, hostshare.ErrIngressOperator) {
		return out, api.Forbidden("ingress operator rights unavailable")
	}
	var conflict *hostshare.ConflictError
	if errors.As(err, &conflict) || errors.Is(err, hostshare.ErrIngressPeer) || errors.Is(err, hostshare.ErrIngressRelayOnly) {
		return out, api.Conflict("ingress host or peer ownership changed")
	}
	if err != nil {
		return out, err
	}
	return api.IngressResult{Host: in.Host, Changed: &changed}, nil
}

func (a actionRecord) step() *api.IngressStep {
	if a.State == "" {
		return nil
	}
	return &api.IngressStep{State: a.State, At: a.At, Reason: a.Reason, Attempt: a.Attempt}
}

func (op *ingressOperation) action(verb string, attempt int) *actionRecord {
	switch verb {
	case "start":
		return &op.Start
	case "confirm":
		return &op.Confirm
	case "return":
		if a := op.lastReturn(); a != nil && a.Attempt == attempt {
			return a
		}
	}
	return nil
}

func (op *ingressOperation) result(head string) api.IngressResult {
	out := api.IngressResult{Head: head, OperationID: op.ID, RequestID: op.RequestID, Host: op.Host, Prepare: op.Prepare.step(), ExpiresAt: &op.Prepare.Expires, Start: op.Start.step(), Confirm: op.Confirm.step(), Released: op.Released, DirectTLS: op.DirectTLS, GatewayTask: op.Task}
	if !op.Deadline.IsZero() {
		out.Deadline = &op.Deadline
	}
	for _, r := range op.Returns {
		out.Returns = append(out.Returns, *r.step())
	}
	return out
}

func operationTrial(ctx context.Context, engine *client.Client, store operationStore) (*traefik.InstalledIngressTrial, traefik.InstalledIngressView, error) {
	var v traefik.InstalledIngressView
	if _, err := os.Lstat(ingressStateDir + "/trial"); errors.Is(err, os.ErrNotExist) {
		return nil, v, nil
	} else if err != nil {
		return nil, v, err
	}
	t, err := traefik.OpenInstalledIngressTrial(engine, ingressStateDir, false)
	if err != nil {
		return nil, v, err
	}
	t.SetReturnFence(store.returnHeld)
	v, err = t.View(ctx)
	if err == nil && v.Epoch == "" {
		err = errOperationStorage
	}
	return t, v, err
}

func (op *ingressOperation) reconcile(v traefik.InstalledIngressView) error {
	if v.Plan.OperationID != op.ID {
		if op.Epoch != "" && !op.Released {
			return errOperationStorage
		}
		return nil
	}
	if v.Plan.StartDispatch != op.Start.Dispatch || op.Epoch != "" && op.Epoch != v.Epoch {
		return errOperationStorage
	}
	op.Epoch, op.Deadline, op.Released = v.Epoch, v.Due, v.Released
	if v.Plan.PendingTask != "" {
		op.Start.State, op.Start.Reason = "succeeded", ""
		op.Task, op.Generation = v.Plan.PendingTask, v.Plan.PendingGeneration
	}
	if v.Phase == traefik.InstalledIngressConfirmed && op.Confirm.State != "" {
		op.Confirm.State, op.Confirm.Reason = "succeeded", ""
	} else if op.Confirm.State == "running" && (v.Draining || v.Released || op.Confirm.Invocation != os.Getenv("INVOCATION_ID") || !time.Now().Before(op.Confirm.Expires)) {
		op.Confirm.State, op.Confirm.Reason = "interrupted", "confirmation_unverified"
	}
	return nil
}

func (s operationStore) loadForTrial(ctx context.Context, cfg config.Config, v traefik.InstalledIngressView) (operationBook, error) {
	if v.Plan.OperationID != "" && !v.Released && v.Plan.ManagementBinding != managementBinding(cfg) {
		return operationBook{}, errOperationStorage
	}
	b, err := s.load()
	if err == nil || !v.Released || v.Plan.OperationID == "" || v.Plan.ManagementBinding == "" {
		return b, err
	}
	// A released journal supplies the old provider endpoint for v2 and the
	// exact v1 binding. Never dial that endpoint: prove ownership in the current DB.
	oldAddr := strings.TrimSuffix(strings.TrimPrefix(v.Plan.LegacyURL, "http://"), panel.ProviderPath)
	advertise, port, e := net.SplitHostPort(oldAddr)
	listen, _, listenErr := net.SplitHostPort(cfg.ListenAddr)
	if e != nil || listenErr != nil || v.Phase != traefik.InstalledIngressReturned {
		return operationBook{}, errOperationStorage
	}
	cfg.AdvertiseAddr, cfg.ListenAddr = advertise, net.JoinHostPort(listen, port)
	pool, _, _, e := openIngressDB(ctx, cfg, v.Plan)
	if e != nil {
		return operationBook{}, errOperationStorage
	}
	pool.Close()
	s.legacy = "krill ingress operations v1:" + v.Plan.ManagementBinding
	for _, host := range []string{listen, "", "0.0.0.0", "::", advertise} {
		cfg.ListenAddr = net.JoinHostPort(host, port)
		s.v2 = installedOperations(cfg).v2
		b, err = s.load()
		if err == nil {
			break
		}
	}
	if err != nil || b.head() != v.Plan.OperationID || b.current().reconcile(v) != nil {
		return operationBook{}, errOperationStorage
	}
	return b, nil
}

func observeOperation(ctx context.Context, op *ingressOperation, v traefik.InstalledIngressView) error {
	if err := op.reconcile(v); err != nil {
		return err
	}
	for _, a := range []*actionRecord{&op.Start, op.lastReturn()} {
		if a == nil || (a.State != "running" && a.State != "submitted") {
			continue
		}
		inactive, err := dispatchInactive(ctx, a.Dispatch)
		if err != nil {
			a.State = "unknown"
			continue
		}
		if inactive && (a.State == "running" || !a.claimable(a.Dispatch, os.Getenv("INVOCATION_ID"))) {
			a.State = "interrupted"
			a.Reason = "inspect_before_retry"
		}
	}
	return nil
}

func (c *ingressController) prepared(ctx context.Context, engine *client.Client, previous string) (traefik.InstalledIngressPlan, string, error) {
	var empty traefik.InstalledIngressPlan
	if c.trial != nil || c.cfg.IngressPrepareHost == "" || c.link != nil && (c.link.Role() != link.RoleClient || c.link.ClientStatus().State != link.StateConnected) {
		return empty, "", api.Conflict("connected prepared client required")
	}
	if c.busy != nil && c.busy(ctx) != "" {
		return empty, "", api.Conflict("installation busy")
	}
	plan, err := inspectFixedIngressPlan(ctx, engine, c.cfg)
	if err != nil {
		return empty, "", api.Conflict("verified prepared deployment and stock gateway required")
	}
	q := db.New(c.pool)
	settings, err := q.GetLinkSettings(ctx)
	if err != nil {
		return empty, "", err
	}
	if settings.Role != link.RoleClient || !settings.PairedAt.Valid {
		return empty, "", api.Conflict("paired client required")
	}
	pool, tokens, _, err := openIngressDB(ctx, c.cfg, plan)
	if err != nil {
		return empty, "", err
	}
	defer pool.Close()
	b := plan.App.Binding
	err = server.CheckFixedIngressRoutes(ctx, pool, tokens, &server.ClientIngressBackends{Fixed: &b, Host: plan.Host, DomainID: plan.App.DomainID, PanelUpstream: strings.TrimSuffix(plan.LegacyURL, panel.ProviderPath), ResolveLegacy: func(ctx context.Context, routes []server.IngressLegacyApp) ([]traefik.HTTPApp, error) {
		return fixedLegacyApps(ctx, engine, plan.Baseline.Service, b.ServiceID, routes)
	}})
	if err != nil {
		return empty, "", api.Conflict("unsupported legacy routes")
	}
	plan.ManagementBinding = managementBinding(c.cfg)
	payload, err := json.Marshal([]any{plan, previous, settings.PairedAt.Time, settings.RelayCaSha256, settings.RelaySni})
	if err != nil {
		return empty, "", err
	}
	return plan, secret.Fingerprint("installed ingress preparation v1", payload), nil
}
