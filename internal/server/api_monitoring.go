package server

import (
	"net/http"
	"net/url"

	"github.com/proshik/krill/internal/api"
)

func (s *Server) apiMonitoring(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	var in api.MonitoringInput
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query) > 1 || len(query) == 1 && len(query["range"]) != 1 {
		writeAPIError(w, r, api.Invalid("expected only an optional range"))
		return
	}
	if query.Has("range") {
		in.Range = new(query.Get("range"))
	}
	out, err := s.apiSvc.Monitoring(r.Context(), id, in)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	writeAPIJSON(w, out)
}
