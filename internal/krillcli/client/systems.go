package client

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

var workspaceGraphFields = []string{"projects", "environments", "groups", "applications", "servers", "databases", "buckets", "links"}
var errWorkspaceResponse = errors.New("workspace response unavailable or invalid")
var ErrSystemChangeUnknown = errors.New("system change outcome unknown; read systems in the same context and server before making another change")

func (c *Client) EnvironmentSchema(ctx context.Context, envID int64) (json.RawMessage, error) {
	return c.readWorkspaceGraph(ctx, "/environments/"+strconv.FormatInt(envID, 10)+"/schema", workspaceGraphFields)
}

func (c *Client) EnvironmentSystems(ctx context.Context, envID int64) (json.RawMessage, error) {
	return c.readWorkspaceGraph(ctx, "/environments/"+strconv.FormatInt(envID, 10)+"/systems", []string{"environment_id", "groups", "revision"})
}

func (c *Client) OrganizationTopology(ctx context.Context, projectID int64) (json.RawMessage, error) {
	path := "/topology"
	if projectID != 0 {
		path += "?project_id=" + strconv.FormatInt(projectID, 10)
	}
	return c.readWorkspaceGraph(ctx, path, workspaceGraphFields)
}

func (c *Client) readWorkspaceGraph(ctx context.Context, path string, fields []string) (json.RawMessage, error) {
	data, err := c.workspaceRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var object map[string]json.RawMessage
	if !receiptObject(data, false) || json.Unmarshal(data, &object) != nil || len(object) != len(fields) {
		return nil, errWorkspaceResponse
	}
	for _, field := range fields {
		if _, ok := object[field]; !ok {
			return nil, errWorkspaceResponse
		}
	}
	return data, nil
}

type SystemChange struct {
	EnvironmentID  int64  `json:"environment_id"`
	Revision       string `json:"expected_revision"`
	SystemID       int64  `json:"system_id,omitempty"`
	Name           string `json:"name,omitempty"`
	ApplicationID  int64  `json:"application_id,omitempty"`
	SourceSystemID int64  `json:"source_system_id,omitempty"`
	Confirm        bool   `json:"confirm,omitempty"`
}

type SystemChangeReceipt struct {
	SystemID int64  `json:"system_id"`
	Revision string `json:"revision"`
	Changed  bool   `json:"changed"`
}

func (c *Client) ChangeSystem(ctx context.Context, action string, in SystemChange) (SystemChangeReceipt, error) {
	var zero SystemChangeReceipt
	switch action {
	case "create", "rename", "add", "remove", "move", "delete":
	default:
		return zero, &UsageError{Err: errors.New("unknown system change")}
	}
	body, err := json.Marshal(in)
	if err != nil {
		return zero, err
	}
	data, err := c.workspaceRequest(ctx, http.MethodPost, "/systems/"+action, body)
	if err != nil {
		return zero, err
	}
	var wire struct {
		SystemID int64  `json:"system_id"`
		Revision string `json:"revision"`
		Changed  *bool  `json:"changed"`
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if !receiptObject(data, false) || d.Decode(&wire) != nil || wire.SystemID <= 0 || (action != "create" && wire.SystemID != in.SystemID) || wire.Changed == nil || len(wire.Revision) != 64 {
		return zero, ErrSystemChangeUnknown
	}
	if _, err := hex.DecodeString(wire.Revision); err != nil {
		return zero, ErrSystemChangeUnknown
	}
	changed := *wire.Changed
	if changed != (wire.Revision != in.Revision) || (!changed && (action == "move" || action == "delete")) {
		return zero, ErrSystemChangeUnknown
	}
	return SystemChangeReceipt{SystemID: wire.SystemID, Revision: wire.Revision, Changed: changed}, nil
}

func (c *Client) workspaceRequest(ctx context.Context, method, path string, payload []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.hc.Timeout)
	defer cancel()
	var body io.Reader
	failure := errWorkspaceResponse
	limit := 4 << 20
	if method == http.MethodPost {
		body = bytes.NewReader(payload)
		failure = ErrSystemChangeUnknown
		limit = RuntimeBodyLimit
	}
	req, err := c.newRequest(ctx, method, "/api/v1"+path, body)
	if err != nil {
		return nil, failure
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.GetBody = nil
	}
	// RoundTrip does not resolve or follow Location, even for a malformed redirect.
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return nil, failure
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		if method == http.MethodPost && (res.StatusCode < 400 || res.StatusCode >= 500 || res.StatusCode == http.StatusRequestTimeout || res.StatusCode == 499) {
			return nil, fmt.Errorf("HTTP %d: %w", res.StatusCode, ErrSystemChangeUnknown)
		}
		return nil, workspaceHTTPError(res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, int64(limit)+1))
	if err != nil || len(data) > limit {
		return nil, failure
	}
	return data, nil
}

func workspaceHTTPError(status int) error {
	msg := "workspace request refused"
	switch {
	case status >= 300 && status < 400:
		msg = "workspace redirect refused; check the configured server URL"
	case status == 401 || status == 403:
		msg = "insufficient workspace access"
	case status == 404:
		msg = "workspace target or route not found"
	case status == 409:
		msg = "grouping conflict; read systems before making another change"
	case status == 423:
		msg = "workspace operation locked by ingress"
	}
	return &APIError{HTTPStatus: status, Message: fmt.Sprintf("HTTP %d: %s", status, msg)}
}
