package server

import (
	"context"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/proshik/krill/internal/api"
)

func notificationAPI[In, Out any](s *Server, write, infra, protected bool, decode func([]byte) (In, error), call func(context.Context, api.NotificationActor, In) (Out, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, ok := api.IdentityFrom(r.Context())
		if !ok {
			writeAPIError(w, r, errAPIIdentityMissing)
			return
		}
		actor := api.NotificationPAT(id)
		if err := actor.Authorize(write, infra); err != nil {
			writeAPIError(w, r, err)
			return
		}
		if protected && r.TLS == nil && !s.secureViaGateway(r) {
			writeAPIError(w, r, api.Conflict("protected_input_required"))
			return
		}
		if r.URL.RawQuery != "" {
			writeAPIError(w, r, api.Invalid("invalid_notification_request"))
			return
		}
		var in In
		if decode != nil {
			raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, api.NotificationBodyLimit))
			if err != nil {
				writeAPIError(w, r, api.Invalid("invalid_notification_request"))
				return
			}
			defer clear(raw)
			in, err = decode(raw)
			if err != nil {
				writeAPIError(w, r, err)
				return
			}
		}
		out, err := call(r.Context(), actor, in)
		if write && err == nil {
			writeLinkMutation(w, r, id, out, err)
			return
		}
		writeLinkResponse(w, r, out, err)
	}
}

func mountNotificationReads[Out any](s *Server, r chi.Router, path string, infra bool, call func(context.Context, api.NotificationActor) (Out, error)) {
	r.Get(path, notificationAPI(s, false, infra, false, nil, func(ctx context.Context, a api.NotificationActor, _ struct{}) (Out, error) { return call(ctx, a) }))
}

func (s *Server) mountNotificationsAPI(r chi.Router) {
	n := s.notifications
	mountNotificationReads(s, r, "/notifications", false, n.Settings)
	mountNotificationReads(s, r, "/notifications/preview", false, n.Preview)
	mountNotificationReads(s, r, "/notifications/infrastructure", true, n.Infrastructure)
	r.Put("/notifications", notificationAPI(s, true, false, false, api.DecodeNotificationSave, n.Save))
	r.Put("/notifications/infrastructure", notificationAPI(s, true, true, false, api.DecodeNotificationInfrastructure, n.SaveInfrastructure))
	r.Post("/notifications/prepare", notificationAPI(s, true, false, true, api.DecodeNotificationPrepare, n.Prepare))
	r.Post("/notifications/confirm", notificationAPI(s, true, false, true, api.DecodeNotificationConfirm, n.Confirm))
	r.Get("/notifications/operations/{receiptID}", func(w http.ResponseWriter, r *http.Request) {
		notificationAPI(s, true, false, true, nil, func(ctx context.Context, a api.NotificationActor, _ struct{}) (api.NotificationReceipt, error) {
			return n.Receipt(ctx, a, chi.URLParam(r, "receiptID"))
		})(w, r)
	})
}
