package server

import (
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/proshik/krill/internal/api"
)

func sourceWrite(w http.ResponseWriter, r *http.Request) (api.Identity, []byte, bool) {
	w.Header().Set("Cache-Control", "no-store")
	return readAuthorizedAppWrite(w, r, "", func(id api.Identity) error {
		if err := api.CheckSourceAccess(id, true); err != nil {
			return err
		}
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			return api.Invalid("source operations do not accept query parameters")
		}
		return nil
	}, func(_ string, b []byte) ([]byte, error) { return b, nil })
}

func (s *Server) apiCreateGitApp(w http.ResponseWriter, r *http.Request) {
	id, raw, ok := sourceWrite(w, r)
	if !ok {
		return
	}
	env, err := strconv.ParseUint(chi.URLParam(r, "resourceID"), 10, 63)
	if err != nil || env == 0 {
		writeAPIError(w, r, api.Invalid("expected a positive environment id"))
		return
	}
	out, err := s.apiSvc.CreateGitApp(r.Context(), id, int64(env), raw)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	logFrom(r).Info("api Git app creation", "token_id", id.TokenID, "user_id", id.UserID,
		"org_id", id.OrgID, "app_id", out.ID, "created", out.Created)
	writeAPIJSON(w, out)
}

func (s *Server) apiAppSource(w http.ResponseWriter, r *http.Request, ref string) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet {
		id, ok := api.IdentityFrom(r.Context())
		if !ok {
			writeAPIError(w, r, errAPIIdentityMissing)
			return
		}
		if err := api.CheckSourceAccess(id, false); err != nil {
			writeAPIError(w, r, err)
			return
		}
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			writeAPIError(w, r, api.Invalid("source operations do not accept query parameters"))
			return
		}
		out, err := s.apiSvc.AppSource(r.Context(), id, ref, []byte(`{}`))
		if err != nil {
			writeAPIError(w, r, err)
			return
		}
		writeAPIJSON(w, out)
		return
	}
	id, raw, ok := sourceWrite(w, r)
	if !ok {
		return
	}
	out, err := s.apiSvc.SaveAppSource(r.Context(), id, ref, raw)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	logFrom(r).Info("api source save", "token_id", id.TokenID, "user_id", id.UserID,
		"org_id", id.OrgID, "app_id", out.ID, "changed", out.Changed)
	writeAPIJSON(w, out)
}
