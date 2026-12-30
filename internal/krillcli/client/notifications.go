package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"time"
	"unicode"
	"unicode/utf8"
)

const notificationsPath = "/api/v1/notifications"

var notificationReceiptID = regexp.MustCompile(`^[a-f0-9]{32}$`)

type NotificationPolicy struct {
	Revision            int64  `json:"revision"`
	Enabled             bool   `json:"enabled"`
	NotifyDeploy        bool   `json:"notify_deploy"`
	NotifyDeploySuccess bool   `json:"notify_deploy_success"`
	NotifyBackup        bool   `json:"notify_backup"`
	NotifyHealth        bool   `json:"notify_health"`
	Lang                string `json:"lang"`
	DigestEnabled       bool   `json:"digest_enabled"`
	DigestTime          string `json:"digest_time"`
	DigestTZ            string `json:"digest_tz"`
}

type NotificationSettings struct {
	NotificationPolicy
	Configured bool `json:"configured"`
}

type NotificationPreview struct {
	Ready         bool   `json:"ready"`
	DigestEnabled bool   `json:"digest_enabled"`
	DigestTime    string `json:"digest_time"`
	DigestTZ      string `json:"digest_tz"`
}

type NotificationInfrastructure struct {
	Revision        int64 `json:"revision"`
	Enabled         bool  `json:"enabled"`
	DiskThreshold   int16 `json:"disk_threshold"`
	MemoryThreshold int16 `json:"memory_threshold"`
}

type NotificationPlan struct {
	ID       string   `json:"id"`
	Kind     string   `json:"kind"`
	Revision int64    `json:"revision"`
	Parts    []string `json:"parts"`
}

type NotificationReceipt struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Revision int64  `json:"revision"`
	Parts    int16  `json:"parts"`
	Accepted int16  `json:"accepted"`
	State    string `json:"state"`
}

func notificationPolicyFields(v *NotificationPolicy) map[string]any {
	return map[string]any{"revision": &v.Revision, "enabled": &v.Enabled, "notify_deploy": &v.NotifyDeploy, "notify_deploy_success": &v.NotifyDeploySuccess,
		"notify_backup": &v.NotifyBackup, "notify_health": &v.NotifyHealth, "lang": &v.Lang, "digest_enabled": &v.DigestEnabled, "digest_time": &v.DigestTime, "digest_tz": &v.DigestTZ}
}

func validNotificationSchedule(clock, tz string) bool {
	t, err := time.Parse("15:04", clock)
	if err != nil || t.Format("15:04") != clock || tz == "" || tz == "Local" || len(tz) > 128 {
		return false
	}
	_, err = time.LoadLocation(tz)
	return err == nil
}

func validNotificationPolicy(v NotificationPolicy) bool {
	return v.Revision >= 0 && (v.Lang == "en" || v.Lang == "ru") && validNotificationSchedule(v.DigestTime, v.DigestTZ)
}

func DecodeNotificationPolicy(raw []byte) (NotificationPolicy, error) {
	var v NotificationPolicy
	if len(raw) > 4096 || !utf8.Valid(raw) || !decodeStateBackupObject(raw, notificationPolicyFields(&v)) || !validNotificationPolicy(v) {
		return NotificationPolicy{}, errors.New("invalid notification policy JSON")
	}
	return v, nil
}

func (c *Client) Notifications(ctx context.Context) (NotificationSettings, error) {
	return c.notificationSettings(ctx, http.MethodGet, nil)
}

func (c *Client) SaveNotifications(ctx context.Context, in NotificationPolicy) (NotificationSettings, error) {
	out, err := c.notificationSettings(ctx, http.MethodPut, in)
	if err != nil {
		return out, err
	}
	in.Revision++
	if out.NotificationPolicy != in {
		return NotificationSettings{}, ErrSubmissionUnknown
	}
	return out, nil
}

func (c *Client) notificationSettings(ctx context.Context, method string, in any) (NotificationSettings, error) {
	var out NotificationSettings
	raw, err := c.notificationRequest(ctx, method, "", in)
	if err != nil {
		return out, err
	}
	fields := notificationPolicyFields(&out.NotificationPolicy)
	fields["configured"] = &out.Configured
	if !decodeStateBackupObject(raw, fields) || !validNotificationPolicy(out.NotificationPolicy) {
		return NotificationSettings{}, ErrSubmissionUnknown
	}
	return out, nil
}

func (c *Client) NotificationPreview(ctx context.Context) (NotificationPreview, error) {
	var v NotificationPreview
	raw, err := c.notificationRequest(ctx, http.MethodGet, "/preview", nil)
	if err != nil {
		return v, err
	}
	if !decodeStateBackupObject(raw, map[string]any{"ready": &v.Ready, "digest_enabled": &v.DigestEnabled, "digest_time": &v.DigestTime, "digest_tz": &v.DigestTZ}) || !validNotificationSchedule(v.DigestTime, v.DigestTZ) {
		return NotificationPreview{}, ErrSubmissionUnknown
	}
	return v, nil
}

func (c *Client) NotificationInfrastructure(ctx context.Context) (NotificationInfrastructure, error) {
	return c.notificationInfrastructure(ctx, http.MethodGet, nil)
}

func (c *Client) SaveNotificationInfrastructure(ctx context.Context, in NotificationInfrastructure) (NotificationInfrastructure, error) {
	out, err := c.notificationInfrastructure(ctx, http.MethodPut, in)
	if err != nil {
		return out, err
	}
	in.Revision++
	if out != in {
		return NotificationInfrastructure{}, ErrSubmissionUnknown
	}
	return out, nil
}

func (c *Client) notificationInfrastructure(ctx context.Context, method string, in any) (NotificationInfrastructure, error) {
	var v NotificationInfrastructure
	raw, err := c.notificationRequest(ctx, method, "/infrastructure", in)
	if err != nil {
		return v, err
	}
	if !decodeStateBackupObject(raw, map[string]any{"revision": &v.Revision, "enabled": &v.Enabled, "disk_threshold": &v.DiskThreshold, "memory_threshold": &v.MemoryThreshold}) ||
		v.Revision < 0 || v.DiskThreshold < 50 || v.DiskThreshold > 99 || v.MemoryThreshold < 50 || v.MemoryThreshold > 200 {
		return NotificationInfrastructure{}, ErrSubmissionUnknown
	}
	return v, nil
}

func notificationKind(kind string) (delivery, valid bool) {
	switch kind {
	case "test", "digest", "infrastructure-digest":
		return true, true
	case "pair", "enable-infrastructure":
		return false, true
	default:
		return false, false
	}
}

func (c *Client) PrepareNotification(ctx context.Context, kind string, rev int64, chat, bot []byte) (NotificationPlan, error) {
	var v NotificationPlan
	if err := c.requireProtectedInput(); err != nil {
		return v, err
	}
	in := map[string]any{"kind": kind, "revision": rev, "chat_id": string(chat)}
	if kind == "pair" {
		in["bot_token"] = string(bot)
	}
	raw, err := c.notificationRequest(ctx, http.MethodPost, "/prepare", in)
	if err != nil {
		return v, err
	}
	defer clear(raw)
	var parts []json.RawMessage
	if !decodeStateBackupObject(raw, map[string]any{"id": &v.ID, "kind": &v.Kind, "revision": &v.Revision, "parts": &parts}) ||
		!notificationReceiptID.MatchString(v.ID) || v.Kind != kind || v.Revision != rev {
		return NotificationPlan{}, ErrSubmissionUnknown
	}
	delivery, valid := notificationKind(kind)
	if !valid || delivery != (len(parts) > 0) || len(parts) > 8 || kind == "test" && len(parts) != 1 {
		return NotificationPlan{}, ErrSubmissionUnknown
	}
	for _, p := range parts {
		var part string
		if bytes.Equal(p, []byte("null")) || json.Unmarshal(p, &part) != nil || len(part) == 0 || len(part) > 14000 {
			return NotificationPlan{}, ErrSubmissionUnknown
		}
		for _, r := range part {
			if (unicode.IsControl(r) && r != '\n') || unicode.Is(unicode.Cf, r) {
				return NotificationPlan{}, ErrSubmissionUnknown
			}
		}
		v.Parts = append(v.Parts, part)
	}
	return v, nil
}

func (c *Client) ConfirmNotification(ctx context.Context, p NotificationPlan) (NotificationReceipt, error) {
	v, err := c.notificationReceipt(ctx, http.MethodPost, "/confirm", p.ID, map[string]any{"id": p.ID, "kind": p.Kind, "revision": p.Revision})
	if err != nil {
		return v, err
	}
	if v.Kind != p.Kind || v.Revision != p.Revision || int(v.Parts) != len(p.Parts) {
		return NotificationReceipt{}, ErrSubmissionUnknown
	}
	return v, nil
}

func (c *Client) NotificationReceipt(ctx context.Context, id string) (NotificationReceipt, error) {
	if !notificationReceiptID.MatchString(id) {
		return NotificationReceipt{}, errors.New("invalid notification operation reference")
	}
	return c.notificationReceipt(ctx, http.MethodGet, "/operations/"+id, id, nil)
}

func (c *Client) notificationReceipt(ctx context.Context, method, suffix, id string, in any) (NotificationReceipt, error) {
	var v NotificationReceipt
	if err := c.requireProtectedInput(); err != nil {
		return v, err
	}
	raw, err := c.notificationRequest(ctx, method, suffix, in)
	if err != nil {
		return v, err
	}
	if !decodeStateBackupObject(raw, map[string]any{"id": &v.ID, "kind": &v.Kind, "revision": &v.Revision, "parts": &v.Parts, "accepted": &v.Accepted, "state": &v.State}) || v.ID != id || v.Revision < 0 || v.Accepted < 0 || v.Accepted > v.Parts || v.Parts > 8 {
		return NotificationReceipt{}, ErrSubmissionUnknown
	}
	delivery, valid := notificationKind(v.Kind)
	if !valid || delivery != (v.Parts > 0) || v.Kind == "test" && v.Parts != 1 {
		return NotificationReceipt{}, ErrSubmissionUnknown
	}
	switch v.State {
	case "saved":
		if !delivery && v.Parts == 0 {
			return v, nil
		}
	case "sent":
		if delivery && v.Accepted == v.Parts {
			return v, nil
		}
	case "pending", "rejected":
		if delivery && v.Accepted == 0 {
			return v, nil
		}
	case "partial":
		if delivery && v.Accepted > 0 && v.Accepted < v.Parts {
			return v, nil
		}
	case "unknown":
		if delivery && v.Accepted < v.Parts {
			return v, nil
		}
	}
	return NotificationReceipt{}, ErrSubmissionUnknown
}

func (c *Client) notificationRequest(ctx context.Context, method, suffix string, in any) ([]byte, error) {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, errors.New("cannot encode notification request")
		}
		defer clear(raw)
		body = bytes.NewReader(raw)
	}
	req, err := c.newRequest(ctx, method, notificationsPath+suffix, body)
	if err != nil {
		return nil, ErrSubmissionUnknown
	}
	req.GetBody = nil
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.hc.Do(req)
	if err != nil {
		return nil, ErrSubmissionUnknown
	}
	defer res.Body.Close()
	const limit = 128 << 10
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(raw) > limit || !utf8.Valid(raw) {
		return nil, ErrSubmissionUnknown
	}
	if res.StatusCode != http.StatusOK {
		defer clear(raw)
		return nil, notificationRequestError(res.StatusCode, raw)
	}
	return raw, nil
}

func notificationRequestError(status int, raw []byte) error {
	if status == http.StatusNotFound && bytes.Equal(raw, []byte("404 page not found\n")) {
		return &APIError{HTTPStatus: status, Code: "http_404", Message: "notification route not available"}
	}
	var code, msg, requestID string
	if !decodeStateBackupObject(raw, map[string]any{"code": &code, "message": &msg, "request_id": &requestID}, "request_id") {
		return ErrSubmissionUnknown
	}
	safe := false
	switch status {
	case 401:
		safe = code == "unauthorized"
	case 403:
		safe = code == "forbidden"
	case 404:
		safe = code == "not_found"
	case 423:
		safe = code == "ingress_locked" || code == "ingress_gateway_locked"
	case 429:
		safe = code == "rate_limited"
	case 400, 409:
		if (status == 400 && code == "invalid") || (status == 409 && code == "conflict") {
			switch msg {
			case "invalid_notification_request", "invalid_notification_policy", "invalid_notification_threshold", "stale_revision", "confirmation_required", "protected_input_required", "channel_not_ready", "recipient_mismatch", "notification_busy", "notification_preview_too_large":
				return &APIError{HTTPStatus: status, Code: code, Message: msg}
			}
		}
	}
	if safe {
		return &APIError{HTTPStatus: status, Code: code, Message: http.StatusText(status)}
	}
	return ErrSubmissionUnknown
}
