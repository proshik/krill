package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/envtext"
	"github.com/proshik/krill/internal/oplock"
	"github.com/proshik/krill/internal/web/i18n"
	"github.com/proshik/krill/internal/web/templates"
)

func (s *Server) loadDraft(w http.ResponseWriter, r *http.Request, c *templates.AppCtx, tab string) bool {
	ctx := r.Context()
	err := s.draftTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if err := checkDraftChain(ctx, db.New(tx), c); err != nil {
			return err
		}
		expires, err := draftAccess(ctx, tx, r, c.Org.ID, false)
		if err != nil {
			return err
		}
		c.App, c.RuntimeRevision, err = api.RuntimeDraft(ctx, tx, c.App.ID)
		if err == nil && !time.Now().Before(expires) {
			return errDraftAccess
		}
		return err
	})
	if errors.Is(err, errDraftAccess) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return false
	}
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return false
	}
	if errors.Is(err, deploy.ErrConfigTransactionsUnavailable) {
		c.App.Command, c.App.PredeployCommand, c.App.HealthcheckCmd = nil, "", nil
		return true // No editor may submit without a transactional store.
	}
	if err != nil {
		logFrom(r).Error("read application draft", "err_type", fmt.Sprintf("%T", err))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return false
	}
	if tab == "variables" {
		c.App.EnvPublicKeys = envtext.PublicKeys(c.App.EnvText, c.App.EnvPublicKeys)
	} else if s.panel.ingress != nil && s.deployer == nil {
		c.RuntimeRevision = ""
	}
	return true
}

// Middleware may have admitted the request before a role or session was revoked.
func draftAccess(ctx context.Context, tx pgx.Tx, r *http.Request, orgID int64, lock bool) (time.Time, error) {
	cookie, err := r.Cookie(auth.CookieName)
	if err != nil {
		return time.Time{}, errDraftAccess
	}
	query := `SELECT s.expires_at FROM sessions s JOIN users u ON u.id=s.user_id
 JOIN members m ON m.user_id=u.id AND m.organization_id=$1
 WHERE s.token=$2 AND s.user_id=$3 AND NOT u.must_change_password AND m.role IN ('owner','admin')`
	if lock {
		query += " FOR SHARE OF s,u,m"
	}
	var expires time.Time
	err = tx.QueryRow(ctx, query, orgID, cookie.Value, auth.UserID(ctx)).Scan(&expires)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !time.Now().Before(expires) {
		return time.Time{}, errDraftAccess
	}
	return expires, err
}

func checkDraftChain(ctx context.Context, q *db.Queries, c *templates.AppCtx) error {
	chain, err := q.GetApplicationChain(ctx, c.App.ID)
	if err != nil {
		return err
	}
	if chain.OrgID != c.Org.ID || chain.ProjectID != c.Project.ID || chain.EnvID != c.Env.ID {
		return pgx.ErrNoRows
	}
	return nil
}

var (
	draftRevisionPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	errStaleDraft        = errors.New("stale application draft")
	errDraftAccess       = errors.New("application editor access expired")
)

type draftSave func(context.Context, *db.Queries, db.Application) error

func (s *Server) saveDraft(w http.ResponseWriter, r *http.Request, section string, save draftSave) {
	c, ok := s.loadAppCtx(w, r)
	if !ok {
		return
	}
	back, success := "?tab=env", "flash.ok.env_saved"
	if section == "advanced" {
		back, success = "?tab=settings#s-res", "flash.ok.advanced_saved"
	}
	err := s.writeDraft(r, &c, section, save)
	switch err {
	case nil:
		logFrom(r).Info("application draft saved", "app_id", c.App.ID, "section", section)
		s.flashOK(w, r, success)
	case pgx.ErrNoRows:
		http.NotFound(w, r)
		return
	case errDraftAccess:
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	default:
		key := draftErrorKey(err)
		if key == "flash.err.save_settings" {
			logFrom(r).Error("save application draft", "err_type", fmt.Sprintf("%T", err), "app_id", c.App.ID, "section", section)
		}
		s.setFlash(w, r, "err", i18n.T(r.Context(), key))
	}
	http.Redirect(w, r, appURL(c)+back, http.StatusSeeOther)
}

func (s *Server) writeDraft(r *http.Request, c *templates.AppCtx, section string, save draftSave) error {
	if err := r.ParseForm(); err != nil || len(r.Form["expected_revision"]) != 1 || !draftRevisionPattern.MatchString(r.PostForm.Get("expected_revision")) {
		return errStaleDraft
	}
	// Only an explicit empty editor may clear the draft.
	if section == "env" && (len(r.PostForm["env"]) != 1 || len(r.PostForm["env_public_keys"]) > 1) {
		return errStaleDraft
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if section == "env" {
		key := api.EnvReservationLock(c.App.ID)
		if err := oplock.Acquire(ctx, key); err != nil {
			return err
		}
		defer oplock.Release(key)
	} else if s.apiSvc != nil {
		release, err := s.apiSvc.LockResourceWrite(ctx)
		if err != nil {
			return err
		}
		defer release()
	}
	return s.draftTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		q := db.New(tx)
		ids, err := q.LockResourceTargets(ctx, db.LockResourceTargetsParams{OrgID: c.Org.ID, ByID: true, AppID: c.App.ID})
		if err != nil {
			return err
		}
		if len(ids) != 1 {
			return pgx.ErrNoRows
		}
		if err := checkDraftChain(ctx, q, c); err != nil {
			return err
		}
		if err := api.LockSettingsChildren(ctx, tx, c.App.ID, section); err != nil {
			return err
		}
		expires, err := draftAccess(ctx, tx, r, c.Org.ID, true)
		if err != nil {
			return err
		}
		current, revision, err := api.RuntimeDraft(ctx, tx, c.App.ID)
		if err != nil {
			return err
		}
		if revision != r.PostForm.Get("expected_revision") {
			return errStaleDraft
		}
		if err := save(ctx, q, current); err != nil {
			return err
		}
		if !time.Now().Before(expires) {
			return errDraftAccess
		}
		return nil
	})
}

func draftErrorKey(err error) string {
	switch err {
	case errStaleDraft:
		return "flash.err.stale_draft"
	case api.ErrMemoryLimit:
		return "flash.err.invalid_mem"
	case api.ErrCPULimit:
		return "flash.err.invalid_cpu"
	case api.ErrReplicas:
		return "flash.err.replicas_range"
	case api.ErrRestartCondition:
		return "flash.err.invalid_restart_cond"
	case api.ErrRestartAttempts:
		return "flash.err.max_attempts"
	case api.ErrHealthCommand:
		return "flash.err.hc_command"
	case api.ErrHealthRetries:
		return "flash.err.hc_retries"
	case api.ErrHealthDuration:
		return "flash.err.invalid_hc_duration"
	case api.ErrLinkedEnv:
		return "flash.err.env_linked"
	case api.ErrDuplicateEnv:
		return "flash.err.duplicate_var"
	case api.ErrMetricsEnv:
		return "flash.err.env_metrics"
	default:
		return "flash.err.save_settings"
	}
}

func readSettings(w http.ResponseWriter, r *http.Request, ref, section string) (api.Identity, []byte, bool) {
	w.Header().Set("Cache-Control", "no-store")
	id, ok := api.IdentityFrom(r.Context())
	fail := func(err error) (api.Identity, []byte, bool) {
		if r.ProtoMajor == 1 && r.Method == http.MethodPut {
			w.Header().Set("Connection", "close")
			_ = http.NewResponseController(w).SetReadDeadline(time.Now())
		}
		writeAPIError(w, r, err)
		return id, nil, false
	}
	if !ok {
		return fail(errAPIIdentityMissing)
	}
	if err := api.CheckRuntimeAccess(id, section); err != nil {
		return fail(err)
	}
	if r.URL.RawQuery != "" || ref == "" {
		return fail(api.Invalid("expected an application reference without query parameters"))
	}
	if r.Method == http.MethodGet {
		return id, nil, true
	}
	return readAppWrite(w, r, ref, func(_ string, raw []byte) ([]byte, error) { return raw, nil })
}

func (s *Server) apiRuntimeSettings(w http.ResponseWriter, r *http.Request, ref, section string) {
	id, raw, ok := readSettings(w, r, ref, section)
	if !ok {
		return
	}
	out, err := s.apiSvc.SaveRuntime(r.Context(), id, ref, section, raw)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	logFrom(r).Info("application settings saved", "app_id", out.ID, "section", section, "user_id", id.UserID, "token_id", id.TokenID, "org_id", id.OrgID)
	writeAPIJSON(w, out)
}

// The provisioner receives an app resolved before the reservation. Re-read
// env_text after acquiring it or a concurrent batch can be silently shadowed.
type envProvisioner struct{ apiProvisioner }

func (p envProvisioner) LinkDatabase(ctx context.Context, app db.Application, in api.LinkDatabaseInput) (api.LinkResult, error) {
	key := api.EnvReservationLock(app.ID)
	if err := oplock.Acquire(ctx, key); err != nil {
		return api.LinkResult{}, err
	}
	defer oplock.Release(key)
	current, err := p.s.q.GetApplication(ctx, app.ID)
	if err != nil {
		return api.LinkResult{}, err
	}
	if current.EnvironmentID != app.EnvironmentID {
		return api.LinkResult{}, api.NotFound("application")
	}
	return p.apiProvisioner.LinkDatabase(ctx, current, in)
}

func (s *Server) reserveAppForm(lock func(int64) string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(r, "appID")
		if !ok {
			http.NotFound(w, r)
			return
		}
		s.reservedForm(w, r, lock(id), next)
	}
}

func (s *Server) reservePort(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.reservedForm(w, r, api.PortReservationLock, next)
	}
}

// Checks span several statements in different tables. Consume the form before
// taking the reservation and load the app inside it, not before the wait.
func (s *Server) reservedForm(w http.ResponseWriter, r *http.Request, key string, next http.HandlerFunc) {
	if err := r.ParseForm(); err != nil {
		s.flashErrT(w, r, "flash.err.internal")
		return
	}
	if err := oplock.Acquire(r.Context(), key); err != nil {
		s.flashErrT(w, r, "flash.err.internal")
		return
	}
	defer oplock.Release(key)
	next(w, r)
}
