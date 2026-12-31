package server

import (
	"github.com/go-chi/chi/v5"
	"github.com/proshik/krill/internal/api"
)

func (s *Server) mountStockWorkspace(r chi.Router) {
	r.Get("/whoami", s.apiWhoami)
	r.Get("/members", s.apiMembers(""))
	r.Post("/members", s.apiMembers(api.MemberAdd))
	r.Put("/members/{memberID}/role", s.apiMembers(api.MemberRole))
	r.Post("/members/{memberID}/remove", s.apiMembers(api.MemberRemove))
	r.Get("/workspace", s.apiWorkspaceRead(false))
	r.Get("/workspace/search", s.apiWorkspaceRead(true))
	r.Post("/projects", s.apiWorkspaceWrite(api.WorkspaceCreateProject))
	r.Post("/projects/{projectID}/environments", s.apiWorkspaceWrite(api.WorkspaceCreateEnvironment))
	r.Post("/projects/{projectID}/rename", s.apiWorkspaceWrite(api.WorkspaceRenameProject))
	r.Get("/environments/{environmentID}/schema", s.apiReadSystems("schema"))
	r.Get("/environments/{environmentID}/systems", s.apiReadSystems("systems"))
	r.Get("/topology", s.apiReadSystems("topology"))
	for _, action := range []string{"create", "rename", "add", "remove", "move", "delete"} {
		r.Post("/systems/"+action, s.apiChangeSystems(action))
	}
}
