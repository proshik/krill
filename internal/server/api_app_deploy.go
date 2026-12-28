package server

import (
	"net/http"

	"github.com/proshik/krill/internal/api"
)

func (s *Server) apiApplySettings(w http.ResponseWriter, r *http.Request, ref string) {
	id, in, ok := readAppWrite(w, r, ref, api.DecodeApplySettings)
	if !ok {
		return
	}
	res, err := s.apiSvc.ApplySettings(r.Context(), id, ref, in.ApplySettingsInput)
	if err != nil {
		writeAPIError(w, r, api.AppWriteError(err))
		return
	}
	logFrom(r).Info("api apply settings queued", "app_ref", ref, "deployment_id", res.DeploymentID, "token_id", id.TokenID, "user_id", id.UserID)
	writeAPIJSON(w, res)
}

func (s *Server) apiRollback(w http.ResponseWriter, r *http.Request, ref string) {
	id, in, ok := readAppWrite(w, r, ref, api.DecodeRollback)
	if !ok {
		return
	}
	res, err := s.apiSvc.Rollback(r.Context(), id, ref, in.RollbackInput)
	if err != nil {
		writeAPIError(w, r, api.AppWriteError(err))
		return
	}
	logFrom(r).Info("api rollback queued", "app_ref", ref, "deployment_id", res.DeploymentID, "source_deployment_id", res.SourceDeploymentID, "token_id", id.TokenID, "user_id", id.UserID)
	writeAPIJSON(w, res)
}
