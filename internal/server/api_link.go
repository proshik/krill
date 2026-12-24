package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/proshik/krill/internal/api"
)

func linkRead[Out any](call func(context.Context, api.Identity) (Out, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := api.IdentityFrom(r.Context())
		if !ok {
			writeAPIError(w, r, errAPIIdentityMissing)
			return
		}
		out, err := call(r.Context(), id)
		writeLinkResponse(w, r, out, err)
	}
}

func linkMutation[In any](call func(context.Context, api.Identity, In) error) http.HandlerFunc {
	return linkWrite(func(ctx context.Context, id api.Identity, in In) (map[string]string, error) {
		return map[string]string{"status": "ok"}, call(ctx, id, in)
	})
}

func linkWrite[In, Out any](call func(context.Context, api.Identity, In) (Out, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := api.IdentityFrom(r.Context())
		if !ok {
			writeAPIError(w, r, errAPIIdentityMissing)
			return
		}
		var in In
		if !decodeLinkRequest(w, r, &in) {
			return
		}
		out, err := call(r.Context(), id, in)
		writeLinkMutation(w, r, id, out, err)
	}
}

// Decode exactly one bounded JSON body. Never echo parser diagnostics: a
// request containing a credential may be malformed.
func decodeLinkRequest(w http.ResponseWriter, r *http.Request, in any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(in); err != nil || d.Decode(new(json.RawMessage)) != io.EOF {
		writeAPIError(w, r, api.Invalid("expected one valid JSON request"))
		return false
	}
	return true
}

func writeLinkResponse(w http.ResponseWriter, r *http.Request, out any, err error) {
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(out); err != nil {
		logFrom(r).Warn("link API response write failed", "err", err)
	}
}

func writeLinkMutation(w http.ResponseWriter, r *http.Request, id api.Identity, out any, err error) {
	if err == nil {
		// Log the route pattern, not a body or raw path containing an argument.
		logFrom(r).Info("link API mutation accepted", "route", chi.RouteContext(r.Context()).RoutePattern(),
			"token_id", id.TokenID, "user_id", id.UserID, "org_id", id.OrgID)
	}
	writeLinkResponse(w, r, out, err)
}

func (s *Server) apiLinkTraffic(w http.ResponseWriter, r *http.Request) {
	linkRead(func(ctx context.Context, id api.Identity) (api.LinkTrafficSnapshot, error) {
		if !id.CanOperateLink() {
			return s.apiSvc.LinkTraffic(ctx, id, api.LinkTrafficInput{})
		}
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return api.LinkTrafficSnapshot{}, api.Invalid("invalid traffic query")
		}
		var in api.LinkTrafficInput
		for key, values := range query {
			if len(values) != 1 {
				return api.LinkTrafficSnapshot{}, api.Invalid("traffic filters must not be repeated")
			}
			switch key {
			case "peer":
				in.Peer = values[0]
			case "destination":
				in.Destination = &values[0]
			case "service_id":
				v, err := strconv.ParseInt(values[0], 10, 64)
				if err != nil {
					return api.LinkTrafficSnapshot{}, api.Invalid("expected service_id as a 64-bit integer")
				}
				in.ServiceID = &v
			default:
				return api.LinkTrafficSnapshot{}, api.Invalid("unknown traffic filter")
			}
		}
		return s.apiSvc.LinkTraffic(ctx, id, in)
	})(w, r)
}

func (s *Server) apiAppLink(w http.ResponseWriter, r *http.Request, ref string) {
	linkRead(func(ctx context.Context, id api.Identity) (api.AppLinkStatus, error) {
		return s.apiSvc.AppLink(ctx, id, ref)
	})(w, r)
}

func (s *Server) apiSetAppEgress(w http.ResponseWriter, r *http.Request, ref string) {
	id, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	var in api.EgressInput
	if !decodeLinkRequest(w, r, &in) {
		return
	}
	out, err := s.apiSvc.SetAppEgress(r.Context(), id, ref, in)
	writeLinkMutation(w, r, id, out, err)
}

func linkEmptyMutation(call func(*http.Request, api.Identity) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := api.IdentityFrom(r.Context())
		if !ok {
			writeAPIError(w, r, errAPIIdentityMissing)
			return
		}
		err := call(r, id)
		writeLinkMutation(w, r, id, map[string]string{"status": "ok"}, err)
	}
}

func (s *Server) apiRemoveLinkPeer(w http.ResponseWriter, r *http.Request) {
	linkEmptyMutation(func(r *http.Request, id api.Identity) error {
		return s.apiSvc.RemoveLinkPeer(r.Context(), id, api.LinkPeerInput{Name: chi.URLParam(r, "name")})
	})(w, r)
}

func (s *Server) apiUnpairLink(w http.ResponseWriter, r *http.Request) {
	linkEmptyMutation(func(r *http.Request, id api.Identity) error {
		return s.apiSvc.UnpairLink(r.Context(), id)
	})(w, r)
}
