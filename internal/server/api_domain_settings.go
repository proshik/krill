package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/hostshare"
)

func (s *Server) domainSettings(ctx context.Context, appID int64, host string, change *api.DomainChange) (hostshare.EditResult, string, error) {
	var result hostshare.EditResult
	if !validHost(host) {
		return result, "", api.Invalid("a valid domain host is required")
	}
	if s.hosts == nil {
		return result, "", api.Unavailable("domain settings are unavailable")
	}
	var err error
	if change == nil {
		result.Settings, err = s.hosts.DomainSettings(ctx, appID, host)
	} else {
		result, err = s.hosts.SetDomainSetting(ctx, appID, host, change.ExpectedRevision, change.Setting, change.Value)
	}
	if err != nil {
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			err = api.NotFound("no such domain on this application")
		case errors.Is(err, hostshare.ErrStaleDomain):
			err = api.Conflict(hostshare.ErrStaleDomain.Error())
		case errors.Is(err, hostshare.ErrViaRelayUnavailable):
			err = api.Conflict("Link ingress owns this route")
		default:
			if conflict := hostConflict(ctx, err); conflict != nil {
				err = conflict
			}
		}
		return result, "", err
	}
	sync := "not_requested"
	if len(result.Affected) > 0 && s.engine != nil {
		sync = "requested"
		log := slog.Default().With("domain_id", result.Domain.ID, "request_id", middleware.GetReqID(ctx))
		for _, ref := range result.Affected {
			if !s.syncAppLabelsCtx(ctx, log, ref.ID, ref.Port) {
				sync = "failed"
			}
		}
	}
	return result, sync, nil
}

func (s *Server) apiDomainSettings(w http.ResponseWriter, r *http.Request, ref string) {
	id, _ := api.IdentityFrom(r.Context())
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet {
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(query) != 1 || len(query["host"]) != 1 {
			writeAPIError(w, r, api.Invalid("expected one host"))
			return
		}
		out, err := s.apiSvc.DomainSettings(r.Context(), id, ref, query.Get("host"))
		if err != nil {
			writeAPIError(w, r, err)
			return
		}
		writeAPIJSON(w, out)
		return
	}
	if !id.CanWrite() {
		w.Header().Set("Connection", "close")
		writeAPIError(w, r, api.Forbidden("domain changes require write access"))
		return
	}
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		w.Header().Set("Connection", "close")
		writeAPIError(w, r, api.Unavailable("cannot bound domain settings request"))
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err == nil {
		_ = rc.SetReadDeadline(time.Time{})
	} else {
		w.Header().Set("Connection", "close")
	}
	if err != nil || r.URL.RawQuery != "" {
		writeAPIError(w, r, api.Invalid("expected one domain change"))
		return
	}
	in, err := api.DecodeDomainChange(raw, nil)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	out, err := s.apiSvc.SetDomain(r.Context(), id, ref, in)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	logFrom(r).Info("api domain setting saved", "app_ref", ref, "host", out.Saved.Host, "setting", in.Setting, "changed", out.Changed, "label_sync", out.LabelSync, "user_id", id.UserID, "token_id", id.TokenID)
	writeAPIJSON(w, out)
}
