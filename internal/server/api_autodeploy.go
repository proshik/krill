package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	db "github.com/proshik/krill/internal/database/gen"
)

func (s *Server) apiAutoDeploy(w http.ResponseWriter, r *http.Request, ref string, credential bool) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet {
		id, ok := api.IdentityFrom(r.Context())
		if !ok {
			writeAPIError(w, r, errAPIIdentityMissing)
			return
		}
		out, err := s.apiSvc.AppAutoDeploy(r.Context(), id, ref, nil)
		if err != nil {
			writeAPIError(w, r, err)
			return
		}
		writeAPIJSON(w, out)
		return
	}
	protected := r.TLS != nil || s.secureViaGateway(r)
	r.Body = http.MaxBytesReader(w, r.Body, api.AutoDeployBodyLimit)
	id, raw, ok := readAuthorizedAppWrite(w, r, ref, func(id api.Identity) error {
		if err := api.CheckAutoDeployAccess(id, true, credential); err != nil {
			return err
		}
		if credential {
			return api.AutoDeployProtected(protected)
		}
		return nil
	}, func(_ string, raw []byte) ([]byte, error) {
		return raw, nil
	})
	if !ok {
		return
	}
	defer clear(raw)
	out, err := s.apiSvc.SaveAppAutoDeploy(r.Context(), id, ref, raw, credential, protected)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	logFrom(r).Info("api auto-deploy settings processed", "app_id", out.AppID, "org_id", id.OrgID, "user_id", id.UserID, "token_id", id.TokenID, "credential_change", credential, "changed", out.Changed, "enabled", out.Enabled)
	writeAPIJSON(w, out)
}

func panelAutoDeployGrant(ctx context.Context, tx pgx.Tx, r *http.Request, orgID int64, owner bool) error {
	cookie, err := r.Cookie(auth.CookieName)
	if err != nil {
		return api.Forbidden("application settings access expired")
	}
	var allowed bool
	err = tx.QueryRow(ctx, `WITH grants AS MATERIALIZED (
 SELECT s.expires_at FROM sessions s JOIN users u ON u.id=s.user_id
 JOIN members m ON m.user_id=u.id AND m.organization_id=$1
 WHERE s.token=$2 AND s.user_id=$3 AND NOT u.must_change_password
 AND (m.role='owner' OR (NOT $4::bool AND m.role='admin')) FOR SHARE OF s,u,m
 ) SELECT EXISTS (SELECT 1 FROM grants WHERE expires_at>clock_timestamp())`, orgID, cookie.Value, auth.UserID(ctx), owner).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return api.Forbidden("application settings access expired")
	}
	return nil
}

func (s *Server) panelAutoDeploy(w http.ResponseWriter, r *http.Request, enabled, credential bool) {
	w.Header().Set("Cache-Control", "no-store")
	if credential && auth.RoleOf(r.Context()) != auth.RoleOwner {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	c, ok := s.loadAppCtx(w, r)
	if !ok {
		return
	}
	back := appURL(c) + "?tab=settings#s-auto"
	protected := r.TLS != nil || s.secureViaGateway(r)
	if credential && api.AutoDeployProtected(protected) != nil {
		s.flashErrT(w, r, "flash.err.autodeploy_protected")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, api.AutoDeployBodyLimit)
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil && (!errors.Is(err, http.ErrNotSupported) || r.Context().Value(http.ServerContextKey) != nil) {
		http.Error(w, "cannot bound application request", http.StatusServiceUnavailable)
		return
	}
	defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
	if err := r.ParseForm(); err != nil {
		logFrom(r).Warn("invalid auto-deploy form", "app_id", c.App.ID)
		s.flashErrT(w, r, "flash.err.autodeploy")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	_ = rc.SetReadDeadline(time.Time{})
	keys := []string{"kind", "expected_revision", "confirm"}
	if credential {
		keys = append(keys, "secret", "secure_channel_ready")
	}
	valid := len(r.PostForm) == len(keys)
	for _, key := range keys {
		valid = valid && len(r.PostForm[key]) == 1
	}
	if !valid {
		s.flashErrT(w, r, "flash.err.autodeploy")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	in := api.AutoDeployChange{
		Kind: r.PostForm.Get("kind"), Revision: r.PostForm.Get("expected_revision"), Confirm: r.PostForm.Get("confirm") == "true",
		Enabled: enabled, Credential: r.PostForm.Get("secret"), ChannelReady: r.PostForm.Get("secure_channel_ready") == "true",
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	release, err := s.lockStockWrite(ctx)
	if err != nil {
		s.flashErrT(w, r, "flash.err.autodeploy")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	defer release()
	out, err := api.SavePanelAutoDeploy(ctx, s.deployer, db.GetApplicationChainRow{
		AppID: c.App.ID, EnvID: c.Env.ID, ProjectID: c.Project.ID, OrgID: c.Org.ID,
	}, in, credential, protected, func(ctx context.Context, tx pgx.Tx) error {
		return panelAutoDeployGrant(ctx, tx, r, c.Org.ID, credential)
	})
	if err != nil {
		var e *api.Error
		if errors.As(err, &e) {
			switch e.Code {
			case api.CodeNotFound:
				http.NotFound(w, r)
				return
			case api.CodeForbidden:
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			logFrom(r).Warn("auto-deploy settings refused", "app_id", c.App.ID, "code", e.Code)
		}
		if errors.Is(err, api.ErrAutoDeployOutcomeUnknown) {
			s.flashErrT(w, r, "flash.err.autodeploy_unknown")
		} else {
			s.flashErrT(w, r, "flash.err.autodeploy")
		}
	} else {
		logFrom(r).Info("auto-deploy settings processed", "app_id", out.AppID, "credential_change", credential, "changed", out.Changed, "enabled", out.Enabled)
		key := "flash.ok.autodeploy_disabled"
		if credential {
			key = "flash.ok.autodeploy_secret"
		} else if enabled {
			key = "flash.ok.autodeploy_enabled"
		}
		s.flashOK(w, r, key)
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}
