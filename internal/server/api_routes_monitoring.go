package server

import (
	"github.com/go-chi/chi/v5"
	"github.com/proshik/krill/internal/api"
)

func (s *Server) mountStockDiagnostics(r chi.Router) {
	r.Get("/deployments/{deployID}", s.apiDeploymentStatus)
}

func (s *Server) configureStockDiagnostics(svc *api.Service) {
	svc.SetInstanceURL(s.baseURL)
	svc.SetMetricsInterval(s.cfg.MetricsInterval)
	svc.SetGateway(apiGateway{s: s})
}
