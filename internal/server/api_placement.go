package server

import "net/http"

func (s *Server) apiPlacement(w http.ResponseWriter, r *http.Request, ref string) {
	id, raw, ok := readSettings(w, r, ref, "placement")
	if !ok {
		return
	}
	call := s.apiSvc.AppPlacement
	if r.Method == http.MethodPut {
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
