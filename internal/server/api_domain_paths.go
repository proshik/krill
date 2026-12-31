package server

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/hostshare"
	"github.com/proshik/krill/internal/oplock"
	"github.com/proshik/krill/internal/traefik"
	"github.com/proshik/krill/internal/web/i18n"
	"github.com/proshik/krill/internal/web/templates"
)

func (s *Server) apiDomainAssignment(w http.ResponseWriter, r *http.Request, ref string, detach bool) {
	ctx := r.Context()
	id, _ := api.IdentityFrom(ctx)
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet {
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(query) != 1 || len(query["host"]) != 1 {
			writeAPIError(w, r, api.Invalid("expected exactly one host"))
			return
		}
		out, err := s.apiSvc.AppDomainAssignment(ctx, id, ref, query.Get("host"), nil)
		if err != nil {
			writeAPIError(w, r, err)
			return
		}
		writeAPIJSON(w, out)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, api.DomainAssignmentBodyLimit)
	id, raw, ok := readAuthorizedAppWrite(w, r, ref, func(id api.Identity) error {
		return s.apiSvc.CheckCurrentDomainAssignmentWrite(ctx, id)
	}, func(_ string, raw []byte) ([]byte, error) {
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			return nil, api.Invalid("domain assignment does not accept a query")
		}
		return raw, nil
	})
	if !ok {
		return
	}
	out, err := s.apiSvc.SaveAppDomainAssignment(ctx, id, ref, raw, detach)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	logFrom(r).Info("api domain assignment saved", "detach", detach, "token_id", id.TokenID, "user_id", id.UserID)
	writeAPIJSON(w, out)
}

func domainPanelGrant(r *http.Request, orgID int64) api.DomainAssignmentGrant {
	return func(ctx context.Context, tx pgx.Tx, lock bool) error {
		cookie, err := r.Cookie(auth.CookieName)
		if err != nil || auth.UserID(r.Context()) == 0 {
			return api.Forbidden("live organization admin session required")
		}
		query := `WITH grant_row AS MATERIALIZED (
 SELECT s.expires_at FROM sessions s JOIN users u ON u.id=s.user_id
 JOIN members m ON m.user_id=u.id AND m.organization_id=$1
 WHERE s.token=$2 AND s.user_id=$3 AND NOT u.must_change_password AND m.role IN ('admin','owner')`
		if lock {
			query += ` FOR SHARE OF s,u,m NOWAIT`
		}
		query += `) SELECT EXISTS(SELECT 1 FROM grant_row WHERE expires_at>clock_timestamp())`
		var allowed bool
		if err := tx.QueryRow(ctx, query, orgID, cookie.Value, auth.UserID(r.Context())).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return api.Forbidden("live organization admin session required")
		}
		return nil
	}
}

func panelDomainChain(c templates.AppCtx) db.GetApplicationChainRow {
	return db.GetApplicationChainRow{OrgID: c.Org.ID, ProjectID: c.Project.ID, EnvID: c.Env.ID, AppID: c.App.ID}
}

func (s *Server) fillDomainAssignments(r *http.Request, c *templates.AppCtx, admin bool) error {
	if !admin || s.panel.ingress != nil || s.hosts == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	return s.hosts.AssignmentTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		grant := domainPanelGrant(r, c.Org.ID)
		if err := grant(ctx, tx, true); err != nil {
			return err
		}
		q := db.New(tx)
		chain, err := q.GetApplicationChain(ctx, c.App.ID)
		if err != nil {
			return err
		}
		if chain != panelDomainChain(*c) {
			return pgx.ErrNoRows
		}
		domains, err := q.ListDomainsByApplication(ctx, c.App.ID)
		if err != nil {
			return err
		}
		shares, err := q.ListHostSharesByApplication(ctx, c.App.ID)
		if err != nil {
			return err
		}
		revisions := make(map[int64]string, len(domains))
		for _, d := range domains {
			snapshot, err := hostshare.AssignmentSnapshot(ctx, tx, c.App.ID, d.Host)
			if err != nil {
				var conflict *hostshare.ConflictError
				if errors.As(err, &conflict) {
					continue
				}
				return err
			}
			if snapshot.Domain.ID == d.ID {
				revisions[d.ID] = snapshot.Revision
			}
		}
		if err := grant(ctx, tx, false); err != nil {
			return err
		}
		c.Domains, c.DomainRevisions = domains, revisions
		c.HostShares = make(map[int64][]db.ListHostSharesByApplicationRow)
		c.Exposed = false
		for _, sh := range shares {
			c.HostShares[sh.DomainID] = append(c.HostShares[sh.DomainID], sh)
		}
		for _, d := range domains {
			c.Exposed = c.Exposed || d.Exposed && !d.RedirectToPrimary
		}
		return nil
	})
}

func parseDomainPanelForm(w http.ResponseWriter, r *http.Request, action string, id int64) (api.DomainAssignmentInput, *bool, error) {
	in := api.DomainAssignmentInput{DomainID: id}
	bad := api.Invalid("invalid domain assignment form")
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/x-www-form-urlencoded" || r.URL.RawQuery != "" || r.URL.ForceQuery {
		return in, nil, bad
	}
	r.Body = http.MaxBytesReader(w, r.Body, api.DomainAssignmentBodyLimit)
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil && (!errors.Is(err, http.ErrNotSupported) || r.Context().Value(http.ServerContextKey) != nil) {
		return in, nil, bad
	}
	if err := r.ParseForm(); err != nil {
		return in, nil, bad
	}
	_ = rc.SetReadDeadline(time.Time{})
	form := r.PostForm
	fields := []string{"host", "expected_revision"}
	switch action {
	case "delete":
		fields = append(fields, "confirm_host")
	case "paths":
		fields = append(fields, "mode", "paths")
		if form.Get("mode") == "all_paths" {
			fields = append(fields, "confirm_host")
		}
	case "exposure":
		fields = append(fields, "exposed")
	}
	if len(form) != len(fields) {
		return in, nil, bad
	}
	for _, key := range fields {
		if len(form[key]) != 1 {
			return in, nil, bad
		}
	}
	in.Host, in.Revision, in.ConfirmHost = form.Get("host"), form.Get("expected_revision"), form.Get("confirm_host")
	switch action {
	case "paths":
		in.Mode = form.Get("mode")
		paths := strings.ReplaceAll(form.Get("paths"), "\r\n", "\n")
		if in.Mode == "all_paths" && paths == "" {
			in.Paths = []string{}
		} else {
			in.Paths = strings.Split(paths, "\n")
		}
	case "exposure":
		value := form.Get("exposed")
		if value != "true" && value != "false" {
			return in, nil, bad
		}
		return in, new(value == "true"), nil
	}
	return in, nil, nil
}

func (s *Server) panelDomainAssignment(w http.ResponseWriter, r *http.Request, action string) {
	orgID, ok := pathID(r, "orgID")
	if !ok {
		http.NotFound(w, r)
		return
	}
	if s.hosts == nil {
		logFrom(r).Error("domain assignment store unavailable")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	grant := domainPanelGrant(r, orgID)
	ctx := r.Context()
	w.Header().Set("Cache-Control", "no-store")
	if err := s.hosts.AssignmentTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error { return grant(ctx, tx, false) }); err != nil {
		if denied, ok := errors.AsType[*api.Error](err); ok && denied.Code == api.CodeForbidden {
			http.Error(w, "forbidden", http.StatusForbidden)
		} else {
			logFrom(r).Error("domain assignment authorization unavailable")
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
		return
	}
	c, ok := s.loadAppCtx(w, r)
	if !ok {
		return
	}
	domainID, ok := pathID(r, "domainID")
	if !ok || domainID <= 0 || strconv.FormatInt(domainID, 10) != chi.URLParam(r, "domainID") {
		http.NotFound(w, r)
		return
	}
	back := appURL(c) + "?tab=domains"
	flash := func(key string, failure bool) {
		kind := "ok"
		if failure {
			kind = "err"
		}
		s.setFlash(w, r, kind, i18n.T(ctx, key))
		http.Redirect(w, r, back, http.StatusSeeOther)
	}
	in, exposure, err := parseDomainPanelForm(w, r, action, domainID)
	if err != nil {
		// A legacy form has no host or revision with which to identify a replacement.
		domain, err := s.q.GetDomain(ctx, domainID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && domain.ApplicationID != c.App.ID {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			logFrom(r).Error("could not read domain assignment")
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		flash("flash.err.domain_stale", true)
		return
	}
	b := api.DomainAssignmentBackend{Store: s.hosts, Fence: s.lockStockWrite, Sync: s.syncDomainAssignment}
	out, err := b.SavePanel(ctx, panelDomainChain(c), in, action == "delete", exposure, grant)
	if err != nil {
		if conflict, ok := errors.AsType[*hostshare.ConflictError](err); ok {
			s.setFlash(w, r, "err", i18n.Tf(ctx, conflict.Key, conflict.Args...))
			http.Redirect(w, r, back, http.StatusSeeOther)
			return
		}
		if e, ok := errors.AsType[*api.Error](err); ok {
			switch e.Code {
			case api.CodeNotFound:
				http.NotFound(w, r)
				return
			case api.CodeForbidden:
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			case api.CodeDomainAssignmentUnknown:
				logFrom(r).Error("domain assignment commit could not be confirmed")
				flash("flash.err.domain_unknown", true)
				return
			case api.CodeInternal:
				logFrom(r).Error("domain assignment failed before save")
				flash("flash.err.update_domain", true)
				return
			}
		}
		flash("flash.err.domain_stale", true)
		return
	}
	var sync string
	switch saved := out.(type) {
	case api.DomainAssignmentSaved:
		sync = saved.LabelSync
	case api.DomainAssignmentRemoved:
		sync = saved.LabelSync
	}
	logFrom(r).Info("panel domain assignment saved", "action", action, "label_sync", sync)
	if sync == "failed" {
		flash("flash.err.domain_sync_failed", true)
		return
	}
	flash("flash.ok.domain_unverified", false)
}

func (s *Server) syncDomainAssignment(ctx context.Context, appID int64) string {
	if s.engine == nil {
		return "not_requested"
	}
	log := slog.Default().With("request_id", middleware.GetReqID(ctx))
	failed := func(stage string) string {
		log.Error("domain assignment label synchronization failed", "stage", stage, "app_id", appID)
		return "failed"
	}
	key := oplock.AppRouting(appID)
	if err := oplock.Acquire(ctx, key); err != nil {
		return failed("wait")
	}
	defer oplock.Release(key)
	name := docker.ServiceName(appID)
	cur, found, err := s.engine.ServiceLabels(ctx, name)
	if err != nil {
		return failed("inspect")
	}
	if !found {
		return "not_requested"
	}
	app, err := s.q.GetApplication(ctx, appID)
	if err != nil {
		return failed("app")
	}
	domains, err := s.q.ListDomainsByApplication(ctx, appID)
	if err != nil {
		return failed("domains")
	}
	network, ok := s.appNetworkCtx(ctx, log, appID)
	if !ok {
		return "failed"
	}
	hidden, err := s.appHiddenMetricsPaths(ctx, appID, app.Port)
	if err != nil {
		return failed("metrics")
	}
	labels := traefik.AppLabels(name, deploy.TraefikDomains(domains), app.Port, network, hidden)
	if !maps.Equal(cur, labels) {
		if err := s.engine.ServiceUpdateLabels(ctx, name, labels); err != nil {
			return failed("update")
		}
	}
	return "requested"
}
