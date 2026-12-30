package server

import "github.com/go-chi/chi/v5"

func (s *Server) mountStockApps(r chi.Router) {
	r.Post("/environments/{project}/{env}/apps", s.apiCreateApp)
	r.Post("/environments/{resourceID}/git-apps", s.apiCreateGitApp)
	r.Route("/apps", func(r chi.Router) {
		r.Get("/", s.apiListApps)
		// Everything below takes an app reference that may itself
		// contain slashes (project/environment/app), so the
		// remainder of the path is split by the trailing verb
		// (see SplitAppRef) rather than by a chi path param.
		r.Get("/*", s.apiAppRouter)
		r.Post("/*", s.apiAppRouter)
		r.Put("/*", s.apiAppRouter)
	})
}
