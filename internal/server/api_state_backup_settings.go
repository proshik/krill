package server

import (
	"context"
	"io"
	"net/http"

	"github.com/proshik/krill/internal/api"
)

func stateBackupWrite[In any](s *Server, w http.ResponseWriter, r *http.Request, protectedOnly bool,
	decode func([]byte) (In, error), call func(context.Context, api.Identity, In, bool) (api.StateBackupSettingsResult, error)) {
	w.Header().Set("Cache-Control", "no-store")
	id, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	if err := s.stateBackupAPI.AuthorizeSettings(id); err != nil {
		writeAPIError(w, r, err)
		return
	}
	protected := r.TLS != nil || s.secureViaGateway(r)
	if protectedOnly && !protected {
		writeAPIError(w, r, api.Conflict("protected_input_required"))
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, api.StateBackupBodyLimit))
	if err != nil {
		writeAPIError(w, r, api.Invalid("invalid state backup settings request"))
		return
	}
	defer clear(raw)
	in, err := decode(raw)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	out, err := call(r.Context(), id, in, protected)
	if out.Preview != nil {
		writeLinkResponse(w, r, out, err)
		return
	}
	writeLinkMutation(w, r, id, out, err)
}

func (s *Server) apiStateBackupSettings(w http.ResponseWriter, r *http.Request) {
	stateBackupWrite(s, w, r, false, api.DecodeStateBackupSettings, s.stateBackupAPI.Writes(s.apiSvc).Settings)
}

func (s *Server) apiStateBackupEnabled(w http.ResponseWriter, r *http.Request) {
	stateBackupWrite(s, w, r, false, api.DecodeStateBackupEnabled,
		func(ctx context.Context, id api.Identity, in api.StateBackupEnabledInput, _ bool) (api.StateBackupSettingsResult, error) {
			return s.stateBackupAPI.Writes(s.apiSvc).Enabled(ctx, id, in)
		})
}

func (s *Server) apiStateBackupTarget(w http.ResponseWriter, r *http.Request) {
	stateBackupWrite(s, w, r, true, api.DecodeStateBackupTarget, s.stateBackupAPI.Writes(s.apiSvc).ApplyTarget)
}
