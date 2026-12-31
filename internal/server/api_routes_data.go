package server

import (
	"github.com/go-chi/chi/v5"
	"github.com/proshik/krill/internal/api"
)

func (s *Server) mountStockDatabases(r chi.Router) {
	r.Get("/db-instances", s.apiListDBInstances)
	r.Post("/db-instances", s.apiCreateDBInstance)
	r.Get("/db-instances/{resourceID}", s.apiGetDBInstance)
	r.Get("/db-instances/{resourceID}/placement", s.apiDBInstancePlacement)
	r.Get("/db-instances/{resourceID}/diagnostics", s.apiDBInstanceDiagnostics)
	r.Get("/db-instances/{resourceID}/operations/{requestID}", s.apiGetDBInstanceOperation)
	for _, action := range []string{"deploy", "start", "stop"} {
		r.Post("/db-instances/{resourceID}/"+action, s.apiDBInstanceAction(action))
	}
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
		svc.SetDBInstanceService(s.dbsvc)
	}
	svc.SetBackups(apiBackups{s: s})
	svc.SetBackupSchedules(s.schedules())
	svc.SetDestinations(api.NewDestinations(s.q, s.draftTx, svc.LockResourceWrite, s.cfg.AllowPrivateEgress))
}
