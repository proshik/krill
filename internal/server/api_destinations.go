package server

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/proshik/krill/internal/api"
)

func destinationRequest(w http.ResponseWriter, r *http.Request, write, input, secure bool) (api.Identity, bool) {
	w.Header().Set("Cache-Control", "no-store")
	id, ok := api.IdentityFrom(r.Context())
	var err error
	switch {
	case !ok:
		err = errAPIIdentityMissing
	default:
		err = api.CheckDestinationAccess(id, write, input)
		if err == nil && input && !secure {
			err = api.Conflict("protected_input_required")
		}
		if err == nil && (r.URL.RawQuery != "" || r.URL.ForceQuery) {
			err = api.Invalid("invalid_destination_request")
		}
	}
	if err != nil {
		if write && r.ProtoMajor == 1 {
			w.Header().Set("Connection", "close")
			_ = http.NewResponseController(w).SetReadDeadline(time.Now())
		}
		writeAPIError(w, r, err)
		return id, false
	}
	return id, true
}

func destinationBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		writeAPIError(w, r, api.Invalid("invalid_destination_request"))
		return nil, false
	}
	control := http.NewResponseController(w)
	err = control.SetReadDeadline(time.Now().Add(5 * time.Second))
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		writeAPIError(w, r, api.Unavailable("destination_unavailable"))
		return nil, false
	}
	if err == nil {
		defer control.SetReadDeadline(time.Time{})
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, api.DestinationInputLimit))
	if err != nil {
		clear(raw)
		writeAPIError(w, r, api.Invalid("invalid_destination_request"))
		return nil, false
	}
	return raw, true
}

func (s *Server) apiDestinationViews(w http.ResponseWriter, r *http.Request) {
	id, ok := destinationRequest(w, r, false, false, false)
	if !ok {
		return
	}
	var resourceID int64
	if text := chi.URLParam(r, "resourceID"); text != "" {
		var err error
		resourceID, err = api.ParseDestinationID(text)
		if err != nil {
			writeAPIError(w, r, err)
			return
		}
	}
	out, err := s.apiSvc.DestinationViews(r.Context(), id, resourceID)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	if resourceID > 0 {
		writeAPIJSON(w, out[0])
		return
	}
	writeAPIJSON(w, out)
}

func (s *Server) apiPreviewDestination(w http.ResponseWriter, r *http.Request) {
	id, ok := destinationRequest(w, r, true, false, false)
	if !ok {
		return
	}
	raw, ok := destinationBody(w, r)
	if !ok {
		return
	}
	defer clear(raw)
	target, err := api.DecodeDestinationTarget(raw)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	out, err := s.apiSvc.PreviewDestination(r.Context(), id, target)
	writeLinkResponse(w, r, out, err)
}

func (s *Server) apiApplyDestination(w http.ResponseWriter, r *http.Request) {
	id, ok := destinationRequest(w, r, true, true, r.TLS != nil || s.secureViaGateway(r))
	if !ok {
		return
	}
	raw, ok := destinationBody(w, r)
	if !ok {
		return
	}
	defer clear(raw)
	input, err := api.DecodeDestinationApply(raw)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	out, err := s.apiSvc.ApplyDestination(r.Context(), id, input)
	if err == nil {
		logFrom(r).Info("backup destination create accepted", "org_id", id.OrgID, "token_id", id.TokenID, "user_id", id.UserID, "destination_id", out.ID, "created", out.Created)
	}
	writeLinkResponse(w, r, out, err)
}

func (s *Server) apiDeleteDestination(w http.ResponseWriter, r *http.Request) {
	id, ok := destinationRequest(w, r, true, false, false)
	if !ok {
		return
	}
	destID, err := api.ParseDestinationID(chi.URLParam(r, "resourceID"))
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	raw, ok := destinationBody(w, r)
	if !ok {
		return
	}
	defer clear(raw)
	in, err := api.DecodeDestinationDelete(raw)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	out, err := s.apiSvc.DeleteDestination(r.Context(), id, destID, in)
	if err == nil {
		logFrom(r).Info("backup destination deleted", "org_id", id.OrgID, "token_id", id.TokenID, "user_id", id.UserID, "destination_id", destID)
	}
	writeLinkResponse(w, r, out, err)
}
