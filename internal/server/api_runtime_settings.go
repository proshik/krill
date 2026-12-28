package server

import (
	"context"
	"net/http"
	"time"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/oplock"
)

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
