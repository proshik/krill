package client

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type DBInstanceSummary struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Engine    string `json:"engine"`
	Version   string `json:"version"`
	Placement string `json:"placement"`
	State     string `json:"state"`
}

type DBInstanceConsumer struct {
	Kind          string `json:"kind"`
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	ProjectID     int64  `json:"project_id"`
	EnvironmentID int64  `json:"environment_id"`
}

type DBInstanceDetail struct {
	DBInstanceSummary
	Consumers          []DBInstanceConsumer `json:"consumers"`
	ConsumersTruncated bool                 `json:"consumers_truncated"`
}

type DBInstancePlacement struct {
	Kind               string   `json:"kind"`
	ConfiguredNodeID   string   `json:"configured_node_id,omitempty"`
	ConfiguredHostname string   `json:"configured_hostname,omitempty"`
	ObservedNodeIDs    []string `json:"observed_node_ids"`
	Observation        string   `json:"observation"`
}

type DBInstanceReceipt struct {
	InstanceID int64     `json:"instance_id"`
	RequestID  string    `json:"request_id"`
	Action     string    `json:"action"`
	AcceptedAt time.Time `json:"accepted_at"`
	State      string    `json:"state"`
	Reason     string    `json:"reason,omitempty"`
}

type DBInstanceDiagnostics struct {
	Observation string             `json:"observation"`
	ObservedAt  time.Time          `json:"observed_at"`
	Revision    string             `json:"revision,omitempty"`
	Desired     *uint64            `json:"desired,omitempty"`
	Running     *int               `json:"running,omitempty"`
	Active      *int               `json:"active,omitempty"`
	Reason      string             `json:"reason,omitempty"`
	Latest      *DBInstanceReceipt `json:"latest_operation,omitempty"`
}

const dbInstancesPath = "/api/v1/db-instances"

func dbInstancePath(id int64) string { return dbInstancesPath + "/" + strconv.FormatInt(id, 10) }

func (c *Client) ListDBInstances(ctx context.Context, after int64) ([]DBInstanceSummary, error) {
	return dbInstanceRequest[[]DBInstanceSummary](ctx, c, dbInstancesPath+"?after_id="+strconv.FormatInt(after, 10), nil)
}

func (c *Client) GetDBInstance(ctx context.Context, id int64) (DBInstanceDetail, error) {
	out, err := dbInstanceRequest[DBInstanceDetail](ctx, c, dbInstancePath(id), nil)
	if err == nil && out.ID != id {
		return DBInstanceDetail{}, errDBInstanceResponse
	}
	return out, err
}

func (c *Client) DBInstancePlacement(ctx context.Context, id int64) (DBInstancePlacement, error) {
	return dbInstanceRequest[DBInstancePlacement](ctx, c, dbInstancePath(id)+"/placement", nil)
}

func (c *Client) DBInstanceDiagnostics(ctx context.Context, id int64) (DBInstanceDiagnostics, error) {
	return dbInstanceRequest[DBInstanceDiagnostics](ctx, c, dbInstancePath(id)+"/diagnostics", nil)
}

func (c *Client) GetDBInstanceOperation(ctx context.Context, id int64, request string) (DBInstanceReceipt, error) {
	key := dbInstanceUUID(request)
	if key == "" {
		return DBInstanceReceipt{}, &UsageError{Err: errors.New("expected a nonzero operation UUID")}
	}
	out, err := dbInstanceRequest[DBInstanceReceipt](ctx, c, dbInstancePath(id)+"/operations/"+key, nil)
	return checkDBInstanceReceipt(out, err, id, key, "")
}

func (c *Client) CreateDBInstance(ctx context.Context, raw []byte) (DBInstanceSummary, error) {
	return dbInstanceRequest[DBInstanceSummary](ctx, c, dbInstancesPath, raw)
}

func (c *Client) RunDBInstanceOperation(ctx context.Context, id int64, action string, raw []byte) (DBInstanceReceipt, error) {
	var input struct {
		RequestID string `json:"request_id"`
	}
	if !validDBInstanceJSON(raw) || json.Unmarshal(raw, &input) != nil || dbInstanceUUID(input.RequestID) == "" {
		return DBInstanceReceipt{}, &UsageError{Err: errors.New("expected confirmed JSON with a nonzero request UUID")}
	}
	out, err := dbInstanceRequest[DBInstanceReceipt](ctx, c, dbInstancePath(id)+"/"+url.PathEscape(action), raw)
	return checkDBInstanceReceipt(out, err, id, dbInstanceUUID(input.RequestID), action)
}

var ErrDBInstanceOutcomeUnknown = errors.New("database instance outcome unknown; check the operation receipt and current instance before taking further action")
var errDBInstanceResponse = errors.New("database instance response unavailable or incomplete")

func checkDBInstanceReceipt(out DBInstanceReceipt, err error, id int64, key, action string) (DBInstanceReceipt, error) {
	if err != nil {
		return DBInstanceReceipt{}, err
	}
	if out.InstanceID != id || dbInstanceUUID(out.RequestID) != key || action != "" && out.Action != action {
		return DBInstanceReceipt{}, ErrDBInstanceOutcomeUnknown
	}
	return out, nil
}

func dbInstanceUUID(value string) string {
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' {
		return ""
	}
	digits := strings.ReplaceAll(value, "-", "")
	if len(digits) != 32 || digits == "00000000000000000000000000000000" {
		return ""
	}
	if _, err := hex.DecodeString(digits); err != nil {
		return ""
	}
	return strings.ToLower(value)
}

func dbInstanceRequest[T any](ctx context.Context, c *Client, path string, raw []byte) (T, error) {
	var zero, out T
	method := http.MethodGet
	hc := c.hc
	failure := errDBInstanceResponse
	_, expectsReceipt := any(zero).(DBInstanceReceipt)
	if raw != nil || expectsReceipt {
		failure = ErrDBInstanceOutcomeUnknown
	}
	var body io.Reader
	if raw != nil {
		method, hc = http.MethodPost, c.long
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 115*time.Second)
		defer cancel()
		body = bytes.NewReader(raw)
	}
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return zero, failure
	}
	if raw != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := hc.Do(req)
	if err != nil {
		return zero, failure
	}
	defer res.Body.Close()
	status := res.StatusCode
	if (raw != nil || expectsReceipt) && (status >= 500 || status == http.StatusRequestTimeout || status == 499 || status >= 300 && status < 400) {
		return zero, failure
	}
	if status >= 400 {
		return zero, settingsError(res, "database instance")
	}
	if status != http.StatusOK && !(raw != nil && (expectsReceipt && status == http.StatusAccepted || !expectsReceipt && status == http.StatusCreated)) {
		return zero, failure
	}
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(data) > limit || !validDBInstanceJSON(data) {
		return zero, failure
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(&out) != nil || !validDBInstanceResponse(out, data) {
		return zero, failure
	}
	if expectsReceipt && status == http.StatusAccepted && any(out).(DBInstanceReceipt).State != "accepted" {
		return zero, failure
	}
	return out, nil
}

func validDBInstanceJSON(data []byte) bool {
	if !utf8.Valid(data) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	return dbInstanceJSONValue(d, 0) && d.Decode(new(json.RawMessage)) == io.EOF
}

func dbInstanceJSONValue(d *json.Decoder, depth int) bool {
	if depth > 8 {
		return false
	}
	tok, err := d.Token()
	if err != nil || tok == nil {
		return false
	}
	switch tok {
	case json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
			key, err := d.Token()
			name, ok := key.(string)
			if err != nil || !ok || seen[name] || !receiptKey.MatchString(name) || !dbInstanceJSONValue(d, depth+1) {
				return false
			}
			seen[name] = true
		}
	case json.Delim('['):
		for d.More() {
			if !dbInstanceJSONValue(d, depth+1) {
				return false
			}
		}
	default:
		return true
	}
	_, err = d.Token()
	return err == nil
}

func validDBInstanceSummary(v DBInstanceSummary) bool {
	if v.ID <= 0 || v.Name == "" || v.Engine == "" || v.Version == "" || v.Placement != "pinned" && v.Placement != "manager_default" {
		return false
	}
	switch v.State {
	case "unknown", "busy", "not_deployed", "degraded", "stopping_or_stopped", "running", "starting":
		return true
	}
	return false
}

func validDBInstanceReceipt(v DBInstanceReceipt) bool {
	if v.InstanceID <= 0 || dbInstanceUUID(v.RequestID) == "" || v.AcceptedAt.IsZero() || v.Action != "deploy" && v.Action != "start" && v.Action != "stop" {
		return false
	}
	switch v.State {
	case "accepted", "succeeded", "failed", "unknown", "noop":
		return true
	}
	return false
}

func validDBInstanceResponse(out any, data []byte) bool {
	switch v := out.(type) {
	case []DBInstanceSummary:
		if v == nil {
			return false
		}
		for _, item := range v {
			if !validDBInstanceSummary(item) {
				return false
			}
		}
	case DBInstanceSummary:
		return validDBInstanceSummary(v)
	case DBInstanceDetail:
		var flags struct {
			ConsumersTruncated *bool `json:"consumers_truncated"`
		}
		if !validDBInstanceSummary(v.DBInstanceSummary) || v.Consumers == nil || json.Unmarshal(data, &flags) != nil || flags.ConsumersTruncated == nil {
			return false
		}
		for _, c := range v.Consumers {
			if c.ID <= 0 || c.ProjectID <= 0 || c.EnvironmentID <= 0 || c.Name == "" || c.Kind != "app" && c.Kind != "database" && c.Kind != "bucket" {
				return false
			}
		}
	case DBInstanceReceipt:
		return validDBInstanceReceipt(v)
	case DBInstancePlacement:
		return (v.Kind == "pinned" || v.Kind == "manager_default") && v.ObservedNodeIDs != nil && (v.Observation == "observed" || v.Observation == "unavailable" || v.Observation == "no_sample")
	case DBInstanceDiagnostics:
		if v.ObservedAt.IsZero() || v.Latest != nil && !validDBInstanceReceipt(*v.Latest) {
			return false
		}
		switch v.Observation {
		case "unavailable":
			return true
		case "not_deployed":
			return v.Revision != ""
		case "observed":
			return v.Revision != "" && v.Active != nil && v.Running != nil && *v.Active >= *v.Running && *v.Running >= 0
		default:
			return false
		}
	}
	return true
}
