package server

import (
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/proshik/krill/internal/api"
)

func (s *Server) apiPlacement(w http.ResponseWriter, r *http.Request, ref string) {
	w.Header().Set("Cache-Control", "no-store")
	id, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	if err := api.CheckRuntimeAccess(id, "placement"); err != nil {
		w.Header().Set("Connection", "close")
		writeAPIError(w, r, err)
		return
	}
	if r.URL.RawQuery != "" || ref == "" {
		writeAPIError(w, r, api.Invalid("expected an application reference without query parameters"))
		return
	}
	var raw []byte
	call := s.apiSvc.AppPlacement
	if r.Method == http.MethodPut {
		rc := http.NewResponseController(w)
		if err := rc.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			w.Header().Set("Connection", "close")
			writeAPIError(w, r, api.Unavailable("cannot bound placement request"))
			return
		}
		var err error
		raw, err = io.ReadAll(http.MaxBytesReader(w, r.Body, api.RuntimeBodyLimit))
		if err != nil {
			w.Header().Set("Connection", "close")
			writeAPIError(w, r, api.Invalid("expected a placement request body"))
			return
		}
		_ = rc.SetReadDeadline(time.Time{})
		call = s.apiSvc.SavePlacement
	}
	out, err := call(r.Context(), id, ref, raw)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	if out.LabelSync != nil {
		logFrom(r).Info("application placement saved", "app_id", out.ID, "user_id", id.UserID, "token_id", id.TokenID, "org_id", id.OrgID, "label_sync", out.LabelSync.Status)
	}
	writeAPIJSON(w, out)
}
