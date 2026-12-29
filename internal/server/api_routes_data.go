package server

import (
	"github.com/go-chi/chi/v5"
	"github.com/proshik/krill/internal/api"
)

func (s *Server) mountStockDatabases(r chi.Router) {
	r.Get("/environments/{project}/{env}/databases", s.apiLogicalDatabases)
	r.Get("/environments/{project}/{env}/databases/{resourceID}", s.apiLogicalDatabase)
	r.Get("/environments/{project}/{env}/databases/{resourceID}/stats", s.apiDatabaseStats)
	// Provisioning (provision-level tokens only): create, never delete.
	r.Post("/environments/{project}/{env}/databases", s.apiCreateDatabase)
}

func (s *Server) configureStockData(svc *api.Service) {
	svc.SetProvisioner(envProvisioner{apiProvisioner{s: s}})
	if s.dbsvc != nil {
		svc.SetConnectionStats(s.dbsvc.ConnectionStats)
	}
	svc.SetBackups(apiBackups{s: s})
}
