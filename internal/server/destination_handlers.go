package server

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/web/templates"
)

func (s *Server) panelDestinations() *api.DestinationService {
	return s.apiSvc.PanelDestinations(s.q, s.draftTx, s.lockStockWrite, s.cfg.AllowPrivateEgress)
}

func panelDestinationGrant(r *http.Request, orgID int64) api.DestinationGrant {
	return func(ctx context.Context, tx pgx.Tx) error {
		_, err := draftAccess(ctx, tx, r, orgID, true)
		if errors.Is(err, errDraftAccess) {
			return api.Forbidden("destination_access_denied")
		}
		return err
	}
}

func (s *Server) listDestinations(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	o, role, ok := s.loadOrg(w, r)
	if !ok {
		return
	}
	dests, err := s.panelDestinations().Views(r.Context(), o.ID, 0)
	if err != nil {
		logFrom(r).Error("could not list backup destinations")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	render(w, r, http.StatusOK, templates.Destinations(o, role, dests))
}

func destinationForm(w http.ResponseWriter, r *http.Request, allowed ...string) bool {
	w.Header().Set("Cache-Control", "no-store")
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/x-www-form-urlencoded" || r.URL.RawQuery != "" || r.URL.ForceQuery {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, api.DestinationInputLimit)
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return false
	}
	for k, values := range r.PostForm {
		present := false
		for _, key := range allowed {
			if key == k {
				present = true
				break
			}
		}
		if !present || len(values) != 1 {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return false
		}
	}
	return true
}

func (s *Server) createDestination(w http.ResponseWriter, r *http.Request) {
	o, _, ok := s.loadOrg(w, r)
	if !ok || !destinationForm(w, r, "name", "endpoint", "region", "bucket", "access_key", "secret_key", "return") {
		return
	}
	f := r.PostForm
	out, err := s.panelDestinations().CreateFromPanel(r.Context(), o.ID, api.DestinationTarget{
		Name: f.Get("name"), Endpoint: f.Get("endpoint"), Region: f.Get("region"), Bucket: f.Get("bucket"),
	}, api.DestinationCredentials{AccessKey: f.Get("access_key"), SecretKey: f.Get("secret_key")}, panelDestinationGrant(r, o.ID))
	if err != nil {
		s.panelDestinationError(w, r, err)
		return
	}
	logFrom(r).Info("backup destination create accepted", "destination_id", out.ID, "created", out.Created)
	s.flashOK(w, r, "flash.ok.dest_created")
	back := "/orgs/" + strconv.FormatInt(o.ID, 10) + "/destinations"
	if ret := safeReturnPath(r, f.Get("return")); ret != "" && !strings.ContainsAny(ret, "\\\r\n\t") {
		back = ret
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

func (s *Server) deleteDestination(w http.ResponseWriter, r *http.Request) {
	o, _, ok := s.loadOrg(w, r)
	if !ok {
		return
	}
	id, ok := pathID(r, "destID")
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !destinationForm(w, r, "confirm_id", "expected_revision") {
		return
	}
	confirm, _ := api.ParseDestinationID(r.PostForm.Get("confirm_id"))
	_, err := s.panelDestinations().Delete(r.Context(), o.ID, id, api.DestinationDelete{
		ConfirmID: confirm, ExpectedRevision: r.PostForm.Get("expected_revision"),
	}, panelDestinationGrant(r, o.ID))
	if err != nil {
		s.panelDestinationError(w, r, err)
		return
	}
	logFrom(r).Info("backup destination deleted", "destination_id", id)
	s.flashOK(w, r, "flash.ok.dest_deleted")
	http.Redirect(w, r, "/orgs/"+strconv.FormatInt(o.ID, 10)+"/destinations", http.StatusSeeOther)
}

func (s *Server) panelDestinationError(w http.ResponseWriter, r *http.Request, err error) {
	var e *api.Error
	if errors.As(err, &e) {
		switch e.Code {
		case api.CodeNotFound:
			http.NotFound(w, r)
			return
		case api.CodeForbidden:
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		case api.CodeIngressLocked:
			http.Error(w, api.IngressGatewayLockedMessage, http.StatusLocked)
			return
		}
		key := "flash.err.bucket_access"
		switch e.Message {
		case "destination_encryption_required":
			key = "flash.err.dest_protected"
		case "destination_mismatch":
			key = "flash.err.dest_name_exists"
		case "destination_in_use":
			key = "flash.err.dest_in_use"
		case "destination_confirmation_required", "destination_revision_changed":
			key = "flash.err.stale_draft"
		case "invalid_destination_target", "invalid_destination_pair":
			key = "flash.err.dest_fields_required"
		}
		s.flashErrT(w, r, key)
		return
	}
	logFrom(r).Error("backup destination operation failed")
	http.Error(w, "internal error", http.StatusInternalServerError)
}
