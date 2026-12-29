package server

import (
	"github.com/go-chi/chi/v5"
	"github.com/proshik/krill/internal/api"
)

func (s *Server) mountStockDatabases(r chi.Router) {
	// Provisioning (provision-level tokens only): create, never delete.
	r.Post("/environments/{project}/{env}/databases", s.apiCreateDatabase)
}

func (s *Server) configureStockData(svc *api.Service) {
	svc.SetProvisioner(envProvisioner{apiProvisioner{s: s}})
	svc.SetBackups(apiBackups{s: s})
}
