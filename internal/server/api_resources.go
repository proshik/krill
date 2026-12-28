package server

import (
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/proshik/krill/internal/api"
)

func (s *Server) apiResources(w http.ResponseWriter, r *http.Request, ref string) {
	id, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if err := api.CheckRuntimeAccess(id, "resources"); err != nil {
		w.Header().Set("Connection", "close")
		writeAPIError(w, r, err)
		return
	}
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		w.Header().Set("Connection", "close")
		writeAPIError(w, r, api.Unavailable("cannot bound settings request"))
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, api.RuntimeBodyLimit))
	if err != nil || r.URL.RawQuery != "" || ref == "" {
		w.Header().Set("Connection", "close")
		writeAPIError(w, r, api.Invalid("expected a settings request body"))
		return
	}
	_ = rc.SetReadDeadline(time.Time{})
	out, err := s.apiSvc.SaveResources(r.Context(), id, ref, raw)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	logFrom(r).Info("application resources saved", "app_id", out.ID, "user_id", id.UserID, "token_id", id.TokenID, "org_id", id.OrgID)
	writeAPIJSON(w, out)
}
