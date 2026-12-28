package server

import "net/http"

func (s *Server) apiResources(w http.ResponseWriter, r *http.Request, ref string) {
	id, raw, ok := readSettings(w, r, ref, "resources")
	if !ok {
		return
	}
	out, err := s.apiSvc.SaveResources(r.Context(), id, ref, raw)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	logFrom(r).Info("application resources saved", "app_id", out.ID, "user_id", id.UserID, "token_id", id.TokenID, "org_id", id.OrgID)
	writeAPIJSON(w, out)
}
