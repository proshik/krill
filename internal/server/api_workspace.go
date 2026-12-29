package server

import (
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"
	"github.com/proshik/krill/internal/api"
)

func (s *Server) apiWorkspaceRead(search bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, ok := api.IdentityFrom(r.Context())
		if !ok {
			writeAPIError(w, r, errAPIIdentityMissing)
			return
		}
		if err := api.CheckWorkspaceAccess(id, false); err != nil {
			writeAPIError(w, r, err)
			return
		}
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			writeAPIError(w, r, api.Invalid("invalid workspace query"))
			return
		}
		var projectID int64
		for key, values := range query {
			if len(values) != 1 || (key != "project_id" && !(search && key == "q")) {
				writeAPIError(w, r, api.Invalid("invalid workspace query"))
				return
			}
			if key == "project_id" {
				projectID, err = api.WorkspaceProjectID(values[0])
				if err != nil {
					writeAPIError(w, r, err)
					return
				}
			}
		}
		if search {
			out, err := s.apiSvc.WorkspaceSearch(r.Context(), id, query.Get("q"), projectID)
			writeDatabaseResult(w, r, out, err)
			return
		}
		out, err := s.apiSvc.WorkspaceCatalog(r.Context(), id, projectID)
		writeDatabaseResult(w, r, out, err)
	}
}

func (s *Server) apiWorkspaceWrite(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var projectID int64
		id, raw, ok := readAuthorizedAppWrite(w, r, "", func(id api.Identity) error { return api.CheckWorkspaceAccess(id, true) }, func(_ string, raw []byte) ([]byte, error) {
			if r.URL.RawQuery != "" {
				return nil, api.Invalid("workspace writes do not accept query parameters")
			}
			if action != api.WorkspaceCreateProject {
				var err error
				projectID, err = api.WorkspaceProjectID(chi.URLParam(r, "projectID"))
				if err != nil {
					return nil, err
				}
			}
			return raw, nil
		})
		if !ok {
			return
		}
		out, err := s.apiSvc.ChangeWorkspace(r.Context(), id, action, projectID, raw)
		if err == nil {
			logFrom(r).Info("agent workspace action", "action", action, "resource_id", out.ID, "project_id", out.ProjectID, "token_id", id.TokenID, "org_id", id.OrgID, "user_id", id.UserID)
		}
		writeDatabaseResult(w, r, out, err)
	}
}
