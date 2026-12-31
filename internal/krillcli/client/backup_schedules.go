package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const backupSchedulePath = "/api/v1/backups/schedules"

var ErrBackupScheduleUnknown error = backupScheduleUnknown{}

type backupScheduleUnknown struct{}

func (backupScheduleUnknown) Error() string {
	return "backup schedule outcome unknown; read the exact target or operation before retrying"
}
func (backupScheduleUnknown) Unwrap() error { return ErrSubmissionUnknown }

var backupScheduleID = regexp.MustCompile(`^[0-9a-f]{32}$`)
var backupScheduleRevision = regexp.MustCompile(`^[0-9a-f]{64}$`)

func ValidBackupScheduleKind(kind string) bool {
	return kind == "database" || kind == "volume" || kind == "bucket"
}

type BackupScheduleView struct {
	Kind          string `json:"kind"`
	ID            int64  `json:"id"`
	SourceID      int64  `json:"source_id"`
	DestinationID int64  `json:"destination_id"`
	Project       string `json:"project"`
	Environment   string `json:"environment"`
	Source        string `json:"source"`
	Owner         string `json:"owner"`
	Destination   string `json:"destination"`
	Bucket        string `json:"bucket"`
	Scope         string `json:"scope"`
	Prefix        string `json:"prefix"`
	Schedule      string `json:"schedule"`
	Retention     int32  `json:"retention"`
	Enabled       bool   `json:"enabled"`
	Legacy        bool   `json:"legacy"`
	Revision      string `json:"revision"`
}

type BackupSchedulePreview struct {
	OperationID  string             `json:"operation_id"`
	Confirmation string             `json:"confirmation"`
	ExpiresAt    string             `json:"expires_at"`
	PolicyHash   string             `json:"policy_hash"`
	Action       string             `json:"action"`
	Policy       BackupScheduleView `json:"policy"`
}

type BackupScheduleReceipt struct {
	OperationID string             `json:"operation_id"`
	Action      string             `json:"action"`
	Policy      BackupScheduleView `json:"policy"`
	Changed     bool               `json:"changed"`
	Scheduler   string             `json:"scheduler"`
}

func decodeBackupScheduleView(raw []byte) (BackupScheduleView, bool) {
	var v BackupScheduleView
	ok := decodeStateBackupObject(raw, map[string]any{
		"kind": &v.Kind, "id": &v.ID, "source_id": &v.SourceID, "destination_id": &v.DestinationID,
		"project": &v.Project, "environment": &v.Environment, "source": &v.Source, "owner": &v.Owner, "destination": &v.Destination,
		"bucket": &v.Bucket, "scope": &v.Scope, "prefix": &v.Prefix, "schedule": &v.Schedule, "retention": &v.Retention,
		"enabled": &v.Enabled, "legacy": &v.Legacy, "revision": &v.Revision,
	})
	return v, ok && ValidBackupScheduleKind(v.Kind) && v.ID >= 0 && v.SourceID > 0 && v.DestinationID > 0 && v.Retention > 0 &&
		v.Project != "" && v.Environment != "" && v.Source != "" && v.Owner != "" && v.Destination != "" && v.Bucket != "" && v.Scope != "" &&
		strings.HasSuffix(v.Scope, "/") && backupScheduleRevision.MatchString(v.Revision)
}

func (v BackupScheduleView) policyHash() string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func DecodeBackupSchedulePreview(raw []byte) (BackupSchedulePreview, bool) {
	var p BackupSchedulePreview
	var policy json.RawMessage
	if !utf8.Valid(raw) || !workspaceUnicodeEscapesPaired(raw) || !decodeStateBackupObject(raw, map[string]any{"operation_id": &p.OperationID, "confirmation": &p.Confirmation, "expires_at": &p.ExpiresAt, "policy_hash": &p.PolicyHash, "action": &p.Action, "policy": &policy}) ||
		!backupScheduleID.MatchString(p.OperationID) || !backupScheduleID.MatchString(p.Confirmation) {
		return p, false
	}
	_, err := time.Parse(time.RFC3339Nano, p.ExpiresAt)
	v, ok := decodeBackupScheduleView(policy)
	p.Policy = v
	return p, ok && err == nil && v.policyHash() == p.PolicyHash && (p.Action == "create" && v.ID == 0 && v.Enabled && !v.Legacy && v.Retention <= 1000 || (p.Action == "enabled" || p.Action == "delete") && v.ID > 0)
}

func decodeBackupScheduleReceipt(raw []byte) (BackupScheduleReceipt, bool) {
	var receipt BackupScheduleReceipt
	var policy json.RawMessage
	if !decodeStateBackupObject(raw, map[string]any{"operation_id": &receipt.OperationID, "action": &receipt.Action, "policy": &policy, "changed": &receipt.Changed, "scheduler": &receipt.Scheduler}) || !backupScheduleID.MatchString(receipt.OperationID) {
		return receipt, false
	}
	v, ok := decodeBackupScheduleView(policy)
	receipt.Policy = v
	return receipt, ok && v.ID > 0 && (receipt.Action == "enabled" || receipt.Changed && (receipt.Action == "create" || receipt.Action == "delete")) &&
		(receipt.Scheduler == "not_required" && (!receipt.Changed || v.Schedule == "") ||
			receipt.Changed && v.Schedule != "" && (receipt.Scheduler == "applied" || receipt.Scheduler == "pending"))
}

func scheduleMemberPath(kind string, id int64) string {
	return "/" + kind + "/" + strconv.FormatInt(id, 10)
}

func (c *Client) InspectBackupSchedule(ctx context.Context, kind string, id int64) (BackupScheduleView, error) {
	if !ValidBackupScheduleKind(kind) || id < 1 {
		return BackupScheduleView{}, &APIError{HTTPStatus: 400, Code: "invalid", Message: "invalid backup schedule target"}
	}
	raw, err := c.backupScheduleRequest(ctx, http.MethodGet, scheduleMemberPath(kind, id), nil)
	if err != nil {
		return BackupScheduleView{}, err
	}
	v, ok := decodeBackupScheduleView(raw)
	if !ok || v.Kind != kind || v.ID != id {
		return BackupScheduleView{}, ErrBackupScheduleUnknown
	}
	return v, nil
}

func (c *Client) PreviewBackupSchedule(ctx context.Context, data []byte) (BackupSchedulePreview, error) {
	raw, err := c.backupScheduleRequest(ctx, http.MethodPost, "/preview", data)
	if err != nil {
		return BackupSchedulePreview{}, err
	}
	p, ok := DecodeBackupSchedulePreview(raw)
	var expectation struct {
		Action        string `json:"action"`
		Kind          string `json:"kind"`
		ID            int64  `json:"id"`
		SourceID      int64  `json:"source_id"`
		DestinationID int64  `json:"destination_id"`
		Prefix        string `json:"prefix"`
		Retention     int32  `json:"retention"`
		Enabled       *bool  `json:"enabled"`
		Revision      string `json:"expected_revision"`
		Cron          string `json:"cron"`
		Preset        string `json:"preset"`
	}
	if !ok || json.Unmarshal(data, &expectation) != nil || p.Action != expectation.Action || p.Policy.Kind != expectation.Kind || p.Policy.ID != expectation.ID {
		return BackupSchedulePreview{}, ErrBackupScheduleUnknown
	}
	v := p.Policy
	if p.Action == "create" {
		cron := expectation.Cron
		if expectation.Preset != "" {
			cron = map[string]string{"off": "", "hourly": "0 * * * *", "daily": "0 3 * * *", "weekly": "0 3 * * 0", "monthly": "0 3 1 * *"}[expectation.Preset]
		}
		if expectation.SourceID != v.SourceID || expectation.DestinationID != v.DestinationID || expectation.Prefix != v.Prefix || expectation.Retention != v.Retention || cron != v.Schedule {
			return BackupSchedulePreview{}, ErrBackupScheduleUnknown
		}
	} else if v.Revision != expectation.Revision || p.Action == "enabled" && (expectation.Enabled == nil || *expectation.Enabled != v.Enabled) {
		return BackupSchedulePreview{}, ErrBackupScheduleUnknown
	}
	return p, nil
}

func (c *Client) ApplyBackupSchedule(ctx context.Context, p BackupSchedulePreview) (BackupScheduleReceipt, error) {
	body := map[string]any{"operation_id": p.OperationID, "confirmation": p.Confirmation, "policy_hash": p.Policy.policyHash()}
	method, suffix := http.MethodPost, ""
	switch p.Action {
	case "enabled":
		method, suffix = http.MethodPut, scheduleMemberPath(p.Policy.Kind, p.Policy.ID)+"/enabled"
	case "delete":
		suffix = scheduleMemberPath(p.Policy.Kind, p.Policy.ID) + "/delete"
		body["confirm_id"] = p.Policy.ID
	case "create":
	default:
		return BackupScheduleReceipt{}, ErrBackupScheduleUnknown
	}
	data, _ := json.Marshal(body)
	defer clear(data)
	raw, err := c.backupScheduleRequest(ctx, method, suffix, data)
	if err != nil {
		return BackupScheduleReceipt{}, err
	}
	receipt, ok := decodeBackupScheduleReceipt(raw)
	if !ok || receipt.OperationID != p.OperationID || receipt.Action != p.Action {
		return BackupScheduleReceipt{}, ErrBackupScheduleUnknown
	}
	check := receipt.Policy
	if p.Action == "create" {
		if check.Revision == p.Policy.Revision {
			return BackupScheduleReceipt{}, ErrBackupScheduleUnknown
		}
		check.ID, check.Revision = p.Policy.ID, p.Policy.Revision
	} else if p.Action == "enabled" {
		if (check.Revision != p.Policy.Revision) != receipt.Changed {
			return BackupScheduleReceipt{}, ErrBackupScheduleUnknown
		}
		check.Revision = p.Policy.Revision
	}
	if check != p.Policy {
		return BackupScheduleReceipt{}, ErrBackupScheduleUnknown
	}
	return receipt, nil
}

func (c *Client) BackupScheduleOperation(ctx context.Context, id string) (BackupScheduleReceipt, error) {
	if !backupScheduleID.MatchString(id) {
		return BackupScheduleReceipt{}, &APIError{HTTPStatus: 400, Code: "invalid", Message: "invalid backup schedule operation ID"}
	}
	raw, err := c.backupScheduleRequest(ctx, http.MethodGet, "/operations/"+id, nil)
	if err != nil {
		return BackupScheduleReceipt{}, err
	}
	receipt, ok := decodeBackupScheduleReceipt(raw)
	if !ok || receipt.OperationID != id {
		return BackupScheduleReceipt{}, ErrBackupScheduleUnknown
	}
	return receipt, nil
}

func (c *Client) backupScheduleRequest(ctx context.Context, method, suffix string, data []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var body io.Reader
	if data != nil {
		body = bytes.NewReader(data)
	}
	req, err := c.newRequest(ctx, method, backupSchedulePath+suffix, body)
	if err != nil {
		return nil, ErrBackupScheduleUnknown
	}
	req.GetBody = nil
	if data != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, ErrBackupScheduleUnknown
	}
	defer resp.Body.Close()
	const limit = 16 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(raw) > limit || !utf8.Valid(raw) || !workspaceUnicodeEscapesPaired(raw) {
		return nil, ErrBackupScheduleUnknown
	}
	if resp.StatusCode == http.StatusOK && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		return raw, nil
	}
	var code, message, requestID string
	if !decodeStateBackupObject(raw, map[string]any{"code": &code, "message": &message, "request_id": &requestID}, "request_id") {
		return nil, ErrBackupScheduleUnknown
	}
	switch resp.StatusCode {
	case 400:
		if code == "invalid" {
			return nil, &APIError{HTTPStatus: 400, Code: code, Message: "invalid backup schedule request"}
		}
	case 409:
		if code == "conflict" {
			switch message {
			case "backup_schedule_changed", "backup_schedule_busy", "backup_schedule_overlap", "backup_schedule_self_copy", "backup_schedule_confirmation_required":
				return nil, &APIError{HTTPStatus: 409, Code: code, Message: message}
			}
		}
	case 401, 403, 404, 423, 429:
		expected := map[int]string{401: "unauthorized", 403: "forbidden", 404: "not_found", 423: "ingress_gateway_locked", 429: "rate_limited"}
		if code == expected[resp.StatusCode] {
			return nil, &APIError{HTTPStatus: resp.StatusCode, Code: code, Message: "backup schedule request refused"}
		}
	}
	return nil, ErrBackupScheduleUnknown
}
