package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"time"
	"unicode/utf8"
)

type StateBackupRunView struct {
	Trigger    string    `json:"trigger"`
	Status     string    `json:"status"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	SizeBytes  *int64    `json:"size_bytes,omitempty"`
	Error      string    `json:"error,omitempty"`
	Warning    string    `json:"warning,omitempty"`
}

type StateBackupTarget struct {
	Endpoint  string `json:"endpoint"`
	Bucket    string `json:"bucket"`
	Region    string `json:"region"`
	Prefix    string `json:"prefix"`
	Recipient string `json:"recipient"`
	Schedule  string `json:"schedule"`
	Retention int    `json:"retention"`
}

type StateBackupTargetPreview struct {
	Target              StateBackupTarget `json:"target"`
	Confirmation        string            `json:"confirmation,omitempty"`
	RequiresCredentials bool              `json:"requires_credentials"`
}

func (c *Client) SetStateBackupPolicy(ctx context.Context, rev, schedule string, retention int) error {
	return c.writeStateBackupSettings(ctx, "/settings", map[string]any{
		"kind": "policy", "expected_revision": rev, "schedule": schedule, "retention": retention,
	})
}

func (c *Client) SetStateBackupEnabled(ctx context.Context, rev string, enabled, skip bool) error {
	return c.writeStateBackupSettings(ctx, "/enabled", map[string]any{
		"expected_revision": rev, "enabled": enabled, "confirm_skip_snapshot": skip,
	})
}

func (c *Client) writeStateBackupSettings(ctx context.Context, suffix string, in map[string]any) error {
	raw, err := c.submitStateBackupSettings(ctx, suffix, in)
	if err != nil {
		return err
	}
	var status string
	if !decodeStateBackupObject(raw, map[string]any{"status": &status}) || status != "saved" {
		return ErrSubmissionUnknown
	}
	return nil
}

func (c *Client) submitStateBackupSettings(ctx context.Context, suffix string, in map[string]any) ([]byte, error) {
	payload, err := json.Marshal(in)
	if err != nil {
		return nil, errors.New("cannot encode state backup request")
	}
	defer clear(payload)
	req, err := c.newRequest(ctx, http.MethodPut, stateBackupPath+suffix, bytes.NewReader(payload))
	if err != nil {
		return nil, ErrSubmissionUnknown
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	res, err := c.hc.Do(req)
	if err != nil {
		return nil, ErrSubmissionUnknown
	}
	defer res.Body.Close()
	const limit = 16 << 10
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(raw) > limit || !utf8.Valid(raw) {
		return nil, ErrSubmissionUnknown
	}
	if res.StatusCode != http.StatusOK {
		return nil, stateBackupWriteError(res.StatusCode, raw)
	}
	return raw, nil
}

func decodeStateBackupObject(raw []byte, fields map[string]any, optional ...string) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return false
	}
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok || fields[key] == nil {
			return false
		}
		var value json.RawMessage
		if d.Decode(&value) != nil || bytes.Equal(value, []byte("null")) || json.Unmarshal(value, fields[key]) != nil {
			return false
		}
		delete(fields, key)
	}
	if _, err := d.Token(); err != nil || d.Decode(new(json.RawMessage)) != io.EOF {
		return false
	}
	for key := range fields {
		if !slices.Contains(optional, key) {
			return false
		}
	}
	return true
}

func stateBackupWriteError(status int, raw []byte) error {
	if status == http.StatusNotFound && bytes.Equal(raw, []byte("404 page not found\n")) {
		return &APIError{HTTPStatus: status, Code: "http_404", Message: http.StatusText(status)}
	}
	var code, msg, requestID string
	if !decodeStateBackupObject(raw, map[string]any{"code": &code, "message": &msg, "request_id": &requestID}, "request_id") {
		return ErrSubmissionUnknown
	}
	switch {
	case status == http.StatusBadRequest && code == "invalid", status == http.StatusConflict && code == "conflict":
		for _, allowed := range []string{"stale_revision", "operator_confirmation_required", "protected_input_required", "backup_busy", "update_busy",
			"not_configured", "storage_check_failed", "recipient_requires_new_namespace", "invalid_recipient", "invalid_target", "invalid_schedule", "invalid_retention"} {
			if msg == allowed {
				return &APIError{Code: code, Message: msg, HTTPStatus: status}
			}
		}
	case status == http.StatusUnauthorized && code == "unauthorized", status == http.StatusForbidden && code == "forbidden",
		status == http.StatusNotFound && code == "not_found", status == http.StatusLocked && (code == "ingress_locked" || code == "ingress_gateway_locked"):
	default:
		return ErrSubmissionUnknown
	}
	return stateBackupRequestError(&APIError{HTTPStatus: status})
}

type ProtectedStateBackupClient struct{ client *Client }

func NewProtectedStateBackupClient(server, token, userAgent string) (*ProtectedStateBackupClient, error) {
	u, err := url.Parse(server)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") || u.RawPath != "" {
		return nil, errors.New("protected_input_required: choose a saved HTTPS origin")
	}
	c, err := New(server, token, userAgent)
	if err != nil {
		return nil, errors.New("protected_input_required: invalid saved context")
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	c.hc = &http.Client{
		CheckRedirect: noRedirect, Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext, TLSHandshakeTimeout: 5 * time.Second,
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, Protocols: protocols, DisableKeepAlives: true,
		},
	}
	return &ProtectedStateBackupClient{client: c}, nil
}

func (c *ProtectedStateBackupClient) Overview(ctx context.Context) (StateBackupOverview, error) {
	return c.client.StateBackupOverview(ctx)
}

func (c *ProtectedStateBackupClient) Preview(ctx context.Context, rev string, target StateBackupTarget) (StateBackupTargetPreview, error) {
	var preview StateBackupTargetPreview
	raw, err := c.client.submitStateBackupSettings(ctx, "/settings", map[string]any{"kind": "preview", "expected_revision": rev, "target": target})
	if err != nil {
		return preview, err
	}
	var status string
	var rawPreview, rawTarget json.RawMessage
	t := &preview.Target
	if !decodeStateBackupObject(raw, map[string]any{"status": &status, "preview": &rawPreview}) || status != "preview" ||
		!decodeStateBackupObject(rawPreview, map[string]any{"confirmation": &preview.Confirmation, "target": &rawTarget, "requires_credentials": &preview.RequiresCredentials}) || preview.Confirmation == "" ||
		!decodeStateBackupObject(rawTarget, map[string]any{"endpoint": &t.Endpoint, "bucket": &t.Bucket, "region": &t.Region, "prefix": &t.Prefix, "recipient": &t.Recipient, "schedule": &t.Schedule, "retention": &t.Retention}) {
		return StateBackupTargetPreview{}, ErrSubmissionUnknown
	}
	return preview, nil
}

func (c *ProtectedStateBackupClient) Apply(ctx context.Context, rev string, preview StateBackupTargetPreview, access, secret []byte) error {
	return c.client.writeStateBackupSettings(ctx, "/target", map[string]any{"expected_revision": rev, "confirmation": preview.Confirmation, "target": preview.Target,
		"access_key": string(access), "secret_key": string(secret)})
}
