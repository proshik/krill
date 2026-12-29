package server

import (
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/proshik/krill/internal/api"
)

func (s *Server) apiReadSystems(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, _ := api.IdentityFrom(r.Context())
		if err := api.CheckSystemsAccess(id, action); err != nil {
			writeAPIError(w, r, err)
			return
		}
		ctx := r.Context()
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			writeAPIError(w, r, api.Invalid("invalid systems query"))
			return
		}
		var out any
		if action == "topology" {
			var projectID int64
			if len(query) > 0 {
				ids := query["project_id"]
				if len(query) != 1 || len(ids) != 1 {
					writeAPIError(w, r, api.Invalid("expected one project_id filter"))
					return
				}
				projectID, err = strconv.ParseInt(ids[0], 10, 64)
				if err != nil || projectID <= 0 {
					writeAPIError(w, r, api.Invalid("positive project_id required"))
					return
				}
			}
			out, err = s.apiSvc.OrganizationTopology(ctx, id, projectID)
		} else {
			envID, parseErr := strconv.ParseInt(chi.URLParam(r, "environmentID"), 10, 64)
			if parseErr != nil || envID <= 0 || len(query) != 0 {
				writeAPIError(w, r, api.Invalid("positive environment ID required"))
				return
			}
			if action == "schema" {
				out, err = s.apiSvc.EnvironmentGraph(ctx, id, envID)
			} else {
				out, err = s.apiSvc.ReadSystems(ctx, id, envID)
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		writeDatabaseResult(w, r, out, err)
	}
}

func (s *Server) apiChangeSystems(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		gate := func(id api.Identity) error { return api.CheckSystemsAccess(id, action) }
		id, raw, ok := readAuthorizedAppWrite(w, r, "", gate, func(_ string, raw []byte) ([]byte, error) {
			if r.URL.RawQuery != "" {
				return nil, api.Invalid("system actions do not accept query parameters")
			}
			return raw, nil
		})
		if !ok {
			return
		}
		out, err := s.apiSvc.ChangeSystems(r.Context(), id, action, raw)
		if err == nil {
			logFrom(r).Info("agent system action", "action", action, "system_id", out.SystemID, "changed", out.Changed, "token_id", id.TokenID, "org_id", id.OrgID, "user_id", id.UserID)
		}
		w.Header().Set("Cache-Control", "no-store")
		writeDatabaseResult(w, r, out, err)
	}
}
