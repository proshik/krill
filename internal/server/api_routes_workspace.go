package server

import "github.com/go-chi/chi/v5"

func (s *Server) mountStockWorkspace(r chi.Router) {
	r.Get("/whoami", s.apiWhoami)
}
