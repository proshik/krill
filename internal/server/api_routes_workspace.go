package server

import "github.com/go-chi/chi/v5"

func (s *Server) mountStockWorkspace(r chi.Router) {
	r.Get("/whoami", s.apiWhoami)
	r.Get("/environments/{environmentID}/schema", s.apiReadSystems("schema"))
	r.Get("/environments/{environmentID}/systems", s.apiReadSystems("systems"))
	r.Get("/topology", s.apiReadSystems("topology"))
	for _, action := range []string{"create", "rename", "add", "remove", "move", "delete"} {
		r.Post("/systems/"+action, s.apiChangeSystems(action))
	}
}
