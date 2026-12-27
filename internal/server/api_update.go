package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/proshik/krill/internal/api"
)

func (s *Server) updateHandler(verb string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, _ := api.IdentityFrom(r.Context())
		if !id.CanOperateLink() {
			w.Header().Set("Connection", "close")
			writeAPIError(w, r, api.Forbidden("updates require a live operator"))
			return
		}
		if r.URL.RawQuery != "" {
			writeAPIError(w, r, api.Invalid("unexpected query parameters"))
			return
		}
		var raw []byte
		if r.Method == http.MethodPost {
			rc := http.NewResponseController(w)
			if err := rc.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
				writeAPIError(w, r, api.Unavailable("cannot bound update request"))
				return
			}
			var err error
			raw, err = io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
			if err != nil {
				w.Header().Set("Connection", "close")
				writeAPIError(w, r, api.Invalid("cannot read update arguments"))
				return
			}
			_ = rc.SetReadDeadline(time.Time{})
		} else if verb == "operation" {
			raw, _ = json.Marshal(map[string]string{"id": chi.URLParam(r, "id")})
		}
		out, started, err := s.updateAPI.Call(r.Context(), id, verb, raw)
		if err != nil {
			writeAPIError(w, r, err)
			return
		}
		if r.Method == http.MethodPost {
			logFrom(r).Info("instance update request", "action", verb, "started", started, "user_id", id.UserID, "token_id", id.TokenID)
		}
		w.Header().Set("Content-Type", "application/json")
		if started {
			w.WriteHeader(http.StatusAccepted)
		}
		if err := json.NewEncoder(w).Encode(out); err != nil {
			logFrom(r).Warn("update response write failed")
		}
	}
}
