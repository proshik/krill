package server

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/notify"
	"github.com/proshik/krill/internal/web/i18n"
	"github.com/proshik/krill/internal/web/templates"
)

const telegramType = "telegram"

func digestTime(minute int) string { return fmt.Sprintf("%02d:%02d", minute/60, minute%60) }

func notificationWebActor(r *http.Request) api.NotificationActor {
	c, _ := r.Cookie(auth.CookieName)
	var token string
	if c != nil {
		token = c.Value
	}
	return api.NotificationSession(auth.OrgID(r.Context()), auth.UserID(r.Context()), token, auth.IsInstanceAdmin(r.Context()))
}

func (s *Server) listNotifications(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	o, role, ok := s.loadOrg(w, r)
	if !ok {
		return
	}
	a := notificationWebActor(r)
	settings, err := s.notifications.Settings(r.Context(), a)
	if err != nil {
		logFrom(r).Error("notifications settings unavailable")
		http.Error(w, "notifications unavailable", http.StatusServiceUnavailable)
		return
	}
	v := templates.NotifyView{Settings: settings, CanInfra: auth.IsInstanceAdmin(r.Context()), Protected: r.TLS != nil || s.secureViaGateway(r)}
	if v.CanInfra {
		v.Infrastructure, err = s.notifications.Infrastructure(r.Context(), a)
		if err != nil {
			writeAPIError(w, r, err)
			return
		}
	}
	if s.notify != nil {
		via, perr := s.notify.TelegramProxy()
		if perr != nil {
			v.ProxyErrKey = proxyErrKey(perr)
		} else if via != "" {
			v.ProxySet = true
			if v.CanInfra {
				v.ProxyVia = via
			}
		}
	}
	render(w, r, http.StatusOK, templates.Notifications(o, role, v))
}

func notificationForm(w http.ResponseWriter, r *http.Request, allowed ...string) bool {
	if r.URL.RawQuery != "" {
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, api.NotificationBodyLimit)
	if r.ParseForm() != nil {
		return false
	}
	for name, values := range r.PostForm {
		found := false
		for _, key := range allowed {
			if name == key {
				found = true
				break
			}
		}
		if !found || len(values) != 1 {
			return false
		}
	}
	return true
}

func notificationRevision(r *http.Request) (int64, bool) {
	raw := r.PostForm.Get("revision")
	n, err := strconv.ParseInt(raw, 10, 64)
	return n, err == nil && n >= 0 && strconv.FormatInt(n, 10) == raw
}

func (s *Server) notificationFlash(w http.ResponseWriter, r *http.Request, err error, success string) {
	if err != nil {
		var e *api.Error
		key := "notif.operation_failed"
		if errors.As(err, &e) {
			switch e.Message {
			case "stale_revision":
				key = "notif.stale"
			case "protected_input_required":
				key = "notif.protected"
			case "recipient_mismatch":
				key = "notif.recipient_mismatch"
			case "notification_busy":
				key = "flash.err.notif_test_cooldown"
			case "channel_not_ready":
				key = "notif.not_configured"
			case "confirmation_required":
				key = "notif.confirmation_required"
			case "invalid_notification_policy", "invalid_notification_threshold", "invalid_notification_request":
				key = "notif.invalid"
			default:
				logFrom(r).Warn("notification operation refused", "code", e.Code)
			}
		}
		s.setFlash(w, r, "err", i18n.T(r.Context(), key))
	} else {
		logFrom(r).Info("notification operation completed", "result", success)
		s.setFlash(w, r, "ok", i18n.T(r.Context(), success))
	}
	http.Redirect(w, r, "/orgs/"+strconv.FormatInt(auth.OrgID(r.Context()), 10)+"/notifications", http.StatusSeeOther)
}

func (s *Server) saveNotifications(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !notificationForm(w, r, "revision", "enabled", "notify_deploy", "notify_deploy_success", "notify_backup", "notify_health", "lang", "digest_enabled", "digest_time", "digest_tz") {
		s.notificationFlash(w, r, api.Invalid("invalid_notification_request"), "")
		return
	}
	rev, ok := notificationRevision(r)
	if !ok {
		s.notificationFlash(w, r, api.Conflict("stale_revision"), "")
		return
	}
	f := r.PostForm.Get
	_, err := s.notifications.Save(r.Context(), notificationWebActor(r), api.NotificationSave{Revision: rev, NotificationPolicy: api.NotificationPolicy{
		Enabled: f("enabled") == "on", NotifyDeploy: f("notify_deploy") == "on", NotifyDeploySuccess: f("notify_deploy_success") == "on", NotifyBackup: f("notify_backup") == "on", NotifyHealth: f("notify_health") == "on",
		Lang: f("lang"), DigestEnabled: f("digest_enabled") == "on", DigestTime: f("digest_time"), DigestTZ: f("digest_tz"),
	}})
	s.notificationFlash(w, r, err, "notif.saved")
}

func (s *Server) saveNotificationInfrastructure(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !auth.IsInstanceAdmin(r.Context()) {
		http.NotFound(w, r)
		return
	}
	if !notificationForm(w, r, "revision", "notify_infra", "disk_threshold", "mem_threshold") {
		s.notificationFlash(w, r, api.Invalid("invalid_notification_request"), "")
		return
	}
	rev, ok := notificationRevision(r)
	if !ok {
		s.notificationFlash(w, r, api.Conflict("stale_revision"), "")
		return
	}
	disk, derr := strconv.ParseInt(r.PostForm.Get("disk_threshold"), 10, 16)
	mem, merr := strconv.ParseInt(r.PostForm.Get("mem_threshold"), 10, 16)
	if derr != nil || merr != nil || strconv.FormatInt(disk, 10) != r.PostForm.Get("disk_threshold") || strconv.FormatInt(mem, 10) != r.PostForm.Get("mem_threshold") {
		s.notificationFlash(w, r, api.Invalid("invalid_notification_threshold"), "")
		return
	}
	_, err := s.notifications.SaveInfrastructure(r.Context(), notificationWebActor(r), api.NotificationInfrastructure{Revision: rev, Enabled: r.PostForm.Get("notify_infra") == "on", DiskThreshold: int16(disk), MemoryThreshold: int16(mem)})
	s.notificationFlash(w, r, err, "notif.saved")
}

func (s *Server) notificationProtected(w http.ResponseWriter, r *http.Request) (string, bool) {
	w.Header().Set("Cache-Control", "no-store")
	kind := chi.URLParam(r, "kind")
	if !api.ValidNotificationKind(kind) || ((kind == api.NotificationEnableInfra || kind == api.NotificationInfraDigest) && !auth.IsInstanceAdmin(r.Context())) {
		http.NotFound(w, r)
		return "", false
	}
	if r.TLS == nil && !s.secureViaGateway(r) {
		s.notificationFlash(w, r, api.Conflict("protected_input_required"), "")
		return "", false
	}
	return kind, true
}

func (s *Server) prepareNotification(w http.ResponseWriter, r *http.Request) {
	kind, ok := s.notificationProtected(w, r)
	if !ok {
		return
	}
	o, role, ok := s.loadOrg(w, r)
	if !ok {
		return
	}
	allowed := []string{"revision", "chat_id"}
	if kind == api.NotificationPair {
		allowed = append(allowed, "bot_token")
	}
	if !notificationForm(w, r, allowed...) {
		s.notificationFlash(w, r, api.Invalid("invalid_notification_request"), "")
		return
	}
	rev, ok := notificationRevision(r)
	if !ok {
		s.notificationFlash(w, r, api.Conflict("stale_revision"), "")
		return
	}
	plan, err := s.notifications.Prepare(r.Context(), notificationWebActor(r), api.NotificationPrepare{Kind: kind, Revision: rev, ChatID: r.PostForm.Get("chat_id"), BotToken: r.PostForm.Get("bot_token")})
	if err != nil {
		s.notificationFlash(w, r, err, "")
		return
	}
	render(w, r, http.StatusOK, templates.ConfirmNotification(o, role, plan))
}

func (s *Server) confirmNotification(w http.ResponseWriter, r *http.Request) {
	kind, ok := s.notificationProtected(w, r)
	if !ok {
		return
	}
	o, role, ok := s.loadOrg(w, r)
	if !ok {
		return
	}
	if !notificationForm(w, r, "revision", "operation", "confirmed") || r.PostForm.Get("confirmed") != "1" {
		s.notificationFlash(w, r, api.Conflict("confirmation_required"), "")
		return
	}
	rev, ok := notificationRevision(r)
	if !ok {
		s.notificationFlash(w, r, api.Conflict("stale_revision"), "")
		return
	}
	receipt, err := s.notifications.Confirm(r.Context(), notificationWebActor(r), api.NotificationConfirm{ID: r.PostForm.Get("operation"), Kind: kind, Revision: rev})
	if err != nil {
		s.notificationFlash(w, r, err, "")
		return
	}
	logFrom(r).Info("notification confirmation processed", "kind", kind, "state", receipt.State)
	render(w, r, http.StatusOK, templates.NotificationResult(o, role, receipt))
}

func (s *Server) notificationResult(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.TLS == nil && !s.secureViaGateway(r) {
		http.NotFound(w, r)
		return
	}
	o, role, ok := s.loadOrg(w, r)
	if !ok {
		return
	}
	receipt, err := s.notifications.Receipt(r.Context(), notificationWebActor(r), chi.URLParam(r, "receiptID"))
	if err != nil {
		var e *api.Error
		if errors.As(err, &e) && (e.Code == api.CodeNotFound || e.Code == api.CodeForbidden) {
			http.NotFound(w, r)
			return
		}
		s.notificationFlash(w, r, err, "")
		return
	}
	render(w, r, http.StatusOK, templates.NotificationResult(o, role, receipt))
}

func proxyErrKey(err error) string {
	switch {
	case errors.Is(err, notify.ErrProxyScheme):
		return "notif.proxy_err_scheme"
	case errors.Is(err, notify.ErrProxyHost):
		return "notif.proxy_err_host"
	case errors.Is(err, notify.ErrProxyPath):
		return "notif.proxy_err_path"
	}
	return "notif.proxy_err_url"
}
