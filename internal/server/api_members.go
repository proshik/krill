package server

import (
	"io"
	"mime"
	"net/http"
	"net/url"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/proshik/krill/internal/api"
)

func (s *Server) apiMembers(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		const invalid = "invalid membership request"
		const requestHeader = "Krill-Member-Request"
		correlation := r.Header.Values(requestHeader)
		if len(correlation) > 1 || len(correlation) == 1 && !validMemberCorrelation(correlation[0]) {
			writeAPIError(w, r, api.Invalid(invalid))
			return
		}
		if len(correlation) == 1 {
			w.Header().Set(requestHeader, correlation[0])
		}
		id, ok := api.IdentityFrom(r.Context())
		if !ok {
			apiUnauthorized(w)
			return
		}
		if err := s.apiSvc.CheckMemberAccess(r.Context(), id, action != ""); err != nil {
			writeAPIError(w, r, err)
			return
		}
		if action == "" {
			var after int64
			if r.URL.RawQuery != "" {
				v, err := url.ParseQuery(r.URL.RawQuery)
				var valid bool
				if err == nil && len(v) == 1 && len(v["after"]) == 1 {
					after, valid = api.MemberDecimal(v.Get("after"))
				}
				if !valid {
					writeAPIError(w, r, api.Invalid("invalid member cursor"))
					return
				}
			}
			page, err := s.apiSvc.ListOrganizationMembers(r.Context(), id, after)
			if err != nil {
				writeAPIError(w, r, err)
				return
			}
			writeAPIJSON(w, page)
			return
		}
		if r.URL.RawQuery != "" {
			writeAPIError(w, r, api.Invalid("membership writes do not accept query parameters"))
			return
		}
		var mid int64
		if action != api.MemberAdd {
			mid, ok = api.MemberDecimal(chi.URLParam(r, "memberID"))
			if !ok {
				writeAPIError(w, r, api.Invalid(invalid))
				return
			}
		}
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || media != "application/json" {
			writeAPIError(w, r, api.Invalid(invalid))
			return
		}
		ctl := http.NewResponseController(w)
		_ = ctl.SetReadDeadline(time.Now().Add(5 * time.Second))
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, api.MemberBodyLimit))
		_ = ctl.SetReadDeadline(time.Time{})
		if err != nil {
			writeAPIError(w, r, api.Invalid(invalid))
			return
		}
		out, err := s.apiSvc.ChangeOrganizationMembers(r.Context(), id, action, mid, body)
		if err != nil {
			writeAPIError(w, r, err)
			return
		}
		logFrom(r).Info("member operation", "action", action, "org_id", id.OrgID, "member_id", out.MemberID, "changed", out.Changed)
		writeAPIJSON(w, out)
	}
}

func validMemberCorrelation(value string) bool {
	if len(value) != 32 {
		return false
	}
	for _, c := range value {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
