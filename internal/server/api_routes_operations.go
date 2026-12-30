package server

import "github.com/go-chi/chi/v5"

func (s *Server) mountStockOperations(r chi.Router) {
	s.mountNotificationsAPI(r)
	r.Get("/updates", s.updateHandler("status"))
	r.Get("/updates/operations/{id}", s.updateHandler("operation"))
	for _, verb := range []string{"check", "install", "rollback"} {
		r.Post("/updates/"+verb, s.updateHandler(verb))
	}
}
