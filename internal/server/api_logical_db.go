package server

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/proshik/krill/internal/api"
)

func databaseRequest(w http.ResponseWriter, r *http.Request, operator bool) (api.Identity, bool) {
	w.Header().Set("Cache-Control", "no-store")
	id, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return id, false
	}
	if operator {
		if err := api.CheckDatabaseOperator(id); err != nil {
			writeAPIError(w, r, err)
			return id, false
		}
	}
	if r.URL.RawQuery != "" {
		writeAPIError(w, r, api.Invalid("unexpected query parameters"))
		return id, false
	}
	return id, true
}

func databaseEnv(r *http.Request) string {
	env := envRefParam(r)
	if r.URL.RawPath != "" {
		decoded, err := url.PathUnescape(env)
		if err != nil || strings.Count(decoded, "/") != 1 {
			return ""
		}
		return decoded
	}
	return env
}

func writeDatabaseResult(w http.ResponseWriter, r *http.Request, out any, err error) {
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	writeAPIJSON(w, out)
}

func (s *Server) apiLogicalDatabases(w http.ResponseWriter, r *http.Request) {
	id, ok := databaseRequest(w, r, false)
	if !ok {
		return
	}
	out, err := s.apiSvc.ListDatabases(r.Context(), id, databaseEnv(r))
	writeDatabaseResult(w, r, out, err)
}

func databaseID(r *http.Request) int64 {
	n, err := strconv.ParseInt(chi.URLParam(r, "resourceID"), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func (s *Server) apiLogicalDatabase(w http.ResponseWriter, r *http.Request) {
	id, ok := databaseRequest(w, r, false)
	if !ok {
		return
	}
	out, err := s.apiSvc.GetDatabase(r.Context(), id, databaseEnv(r), databaseID(r))
	writeDatabaseResult(w, r, out, err)
}

func (s *Server) apiDatabaseStats(w http.ResponseWriter, r *http.Request) {
	id, ok := databaseRequest(w, r, true)
	if !ok {
		return
	}
	out, err := s.apiSvc.DatabaseStats(r.Context(), id, databaseEnv(r), databaseID(r))
	writeDatabaseResult(w, r, out, err)
}

func (s *Server) apiDatabaseLinks(w http.ResponseWriter, r *http.Request, ref string) {
	id, ok := databaseRequest(w, r, false)
	if !ok {
		return
	}
	out, err := s.apiSvc.ListDBLinks(r.Context(), id, ref)
	writeDatabaseResult(w, r, out, err)
}

func (s *Server) apiUnlinkDatabase(w http.ResponseWriter, r *http.Request, ref string) {
	w.Header().Set("Cache-Control", "no-store")
	id, raw, ok := readAuthorizedAppWrite(w, r, ref, api.CheckDatabaseOperator, func(ref string, raw []byte) ([]byte, error) {
		if r.URL.RawQuery != "" || ref == "" {
			return nil, api.Invalid("expected an application reference without query parameters")
		}
		return raw, nil
	})
	if !ok {
		return
	}
	out, err := s.apiSvc.UnlinkDatabase(r.Context(), id, ref, raw)
	if err == nil {
		logFrom(r).Info("database binding removed", "app_id", out.AppID, "link_id", out.LinkID, "token_id", id.TokenID, "user_id", id.UserID, "org_id", id.OrgID)
	}
	writeDatabaseResult(w, r, out, err)
}
