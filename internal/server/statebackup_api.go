package server

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/proshik/krill/internal/api"
)

func (s *Server) apiStateBackupStatus(w http.ResponseWriter, r *http.Request) {
	linkRead(func(ctx context.Context, id api.Identity) (api.StateBackupResult, error) {
		return s.stateBackupAPI.Status(ctx, id, api.StateBackupInput{ID: chi.URLParam(r, "id")})
	})(w, r)
}

func (s *Server) apiStateBackupStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	var in api.StateBackupInput
	if !decodeLinkRequest(w, r, &in) {
		return
	}
	result, accepted, err := s.stateBackupAPI.Start(r.Context(), id, in)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if accepted {
		logFrom(r).Info("state backup API operation accepted", "operation_id", result.ID, "token_id", id.TokenID, "user_id", id.UserID, "org_id", id.OrgID)
		w.WriteHeader(http.StatusAccepted)
	}
	if err := json.NewEncoder(w).Encode(result); err != nil {
		logFrom(r).Warn("state backup API response write failed", "err", err)
	}
}
