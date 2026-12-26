package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/mcpsrv"
	"github.com/proshik/krill/internal/org"
)

func (s *Server) mountIngressCommands(r chi.Router, verbs ...string) {
	r.Get("/link/ingress/operations/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, _ := api.IdentityFrom(r.Context())
		raw, _ := json.Marshal(map[string]string{"operation_id": chi.URLParam(r, "id")})
		out, err := s.apiSvc.LinkIngressCommand(r.Context(), id, "operation", raw)
		writeLinkResponse(w, r, out, err)
	})
	for _, verb := range verbs {
		r.Post("/link/ingress/"+verb, func(w http.ResponseWriter, r *http.Request) {
			id, _ := api.IdentityFrom(r.Context())
			if !id.CanOperateLink() {
				w.Header().Set("Connection", "close")
				writeAPIError(w, r, api.Forbidden("Link ingress requires a live operator"))
				return
			}
			rc := http.NewResponseController(w)
			if err := rc.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
				writeAPIError(w, r, api.Unavailable("cannot bound ingress request"))
				return
			}
			raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
			if err == nil {
				_ = rc.SetReadDeadline(time.Time{})
			} else {
				w.Header().Set("Connection", "close")
			}
			if err != nil || r.URL.RawQuery != "" {
				writeAPIError(w, r, api.Invalid("expected one valid Link ingress request"))
				return
			}
			out, err := s.apiSvc.LinkIngressCommand(r.Context(), id, verb, raw)
			if err == nil && out.Accepted {
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
			}
			writeLinkMutation(w, r, id, out, err)
		})
	}
}

// During a held return there is no gateway publisher, Link service, login or ordinary API.
func IngressReturnHTTP(pool *pgxpool.Pool, cfg config.Config, svc *api.Service) http.Handler {
	if !cfg.AgentAPIEnabled {
		return http.NotFoundHandler()
	}
	q := db.New(pool)
	orgs := org.NewService(q)
	s := New(cfg, auth.NewService(q), orgs, q, nil, nil, nil, nil)
	s.apiAuth = api.NewAuthenticator(q, orgs)
	s.apiLimiter = newTokenLimiter(apiTokenRateLimit, apiTokenRateWindow)
	s.apiSvc = svc
	routes := s.newRouter()
	mcp := mcpsrv.NewIngressReturn(svc, cfg.MCPSessionTimeout).Handler()
	routes.With(s.RequireAPIToken).Handle("/mcp", mcp)
	routes.With(s.RequireAPIToken).Handle("/mcp/*", mcp)
	routes.Route("/api/v1", func(r chi.Router) {
		r.Use(s.RequireAPIToken)
		s.mountIngressCommands(r, "return")
		r.Handle("/*", http.HandlerFunc(installedIngressAPIDenied))
	})
	return routes
}
