package server

import (
	"net/http"

	"github.com/proshik/krill/internal/api"
)

func (s *Server) apiApplySettings(w http.ResponseWriter, r *http.Request, ref string) {
	id, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	var in api.ApplySettingsInput
	if err := decodeAPIBody(r, &in); err != nil {
		writeAPIError(w, r, err)
		return
	}
	res, err := s.apiSvc.ApplySettings(r.Context(), id, ref, in)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	logFrom(r).Info("api apply settings queued", "app_ref", ref, "deployment_id", res.DeploymentID, "token_id", id.TokenID)
	writeAPIJSON(w, res)
}

func (s *Server) apiRollback(w http.ResponseWriter, r *http.Request, ref string) {
	id, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	var in api.RollbackInput
	if err := decodeAPIBody(r, &in); err != nil {
		writeAPIError(w, r, err)
		return
	}
	res, err := s.apiSvc.Rollback(r.Context(), id, ref, in)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	logFrom(r).Info("api rollback queued", "app_ref", ref, "deployment_id", res.DeploymentID, "source_deployment_id", res.SourceDeploymentID, "token_id", id.TokenID)
	writeAPIJSON(w, res)
}
