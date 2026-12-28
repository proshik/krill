package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/oplock"
)

func (s *Server) apiRuntimeSettings(w http.ResponseWriter, r *http.Request, ref, section string) {
	id, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if err := api.CheckRuntimeAccess(id, section); err != nil {
		w.Header().Set("Connection", "close")
		writeAPIError(w, r, err)
		return
	}
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		w.Header().Set("Connection", "close")
		writeAPIError(w, r, api.Unavailable("cannot bound settings request"))
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, api.RuntimeBodyLimit))
	if err != nil || r.URL.RawQuery != "" || ref == "" {
		w.Header().Set("Connection", "close")
		writeAPIError(w, r, api.Invalid("expected a settings request body"))
		return
	}
	_ = rc.SetReadDeadline(time.Time{})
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
