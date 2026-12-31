package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
)

const MemberBodyLimit = 4096
const memberReceiptLimit = 64 << 10
const memberRequestHeader = "Krill-Member-Request"

var ErrMemberOutcomeUnknown = errors.New("membership change outcome unknown; reread members in the same context before taking further action; do not retry automatically")

type MemberView struct {
	MemberID int64  `json:"member_id"`
	Role     string `json:"role"`
	Self     bool   `json:"self"`
	Revision string `json:"revision"`
}

type MemberPage struct {
	Members   []MemberView `json:"members"`
	NextAfter int64        `json:"next_after"`
}

type MemberReceipt struct {
	MemberID int64  `json:"member_id"`
	Role     string `json:"role"`
	Revision string `json:"revision"`
	Changed  bool   `json:"changed"`
	Removed  bool   `json:"removed"`
}

func memberObject(data []byte, fields ...string) (map[string]json.RawMessage, bool) {
	if !decodeWorkspaceResponse(data, new(map[string]json.RawMessage)) {
		return nil, false
	}
	var parts map[string]json.RawMessage
	if json.Unmarshal(data, &parts) != nil || len(parts) != len(fields) {
		return nil, false
	}
	for _, field := range fields {
		if _, ok := parts[field]; !ok {
			return nil, false
		}
	}
	return parts, true
}

func memberEditable(role string) bool { return role == "member" || role == "admin" }

func (c *Client) Members(ctx context.Context, after int64) (MemberPage, error) {
	var out MemberPage
	if after < 0 {
		return out, &UsageError{Err: errors.New("invalid membership cursor")}
	}
	path := "/members"
	if after > 0 {
		path += "?after=" + strconv.FormatInt(after, 10)
	}
	data, err := c.memberHTTP(ctx, http.MethodGet, path, nil)
	if err != nil {
		return out, err
	}
	bad := errors.New("invalid membership response")
	parts, ok := memberObject(data, "members", "next_after")
	if !ok {
		return out, bad
	}
	var rows []json.RawMessage
	if json.Unmarshal(parts["members"], &rows) != nil || rows == nil || len(rows) > 100 || json.Unmarshal(parts["next_after"], &out.NextAfter) != nil {
		return out, bad
	}
	out.Members = make([]MemberView, 0, len(rows))
	last := after
	self := false
	for _, raw := range rows {
		var m MemberView
		if _, ok := memberObject(raw, "member_id", "role", "self", "revision"); !ok || json.Unmarshal(raw, &m) != nil || m.MemberID <= last || !ValidWorkspaceRevision(m.Revision) || m.Role != "owner" && !memberEditable(m.Role) || m.Self && self {
			return MemberPage{}, bad
		}
		last = m.MemberID
		self = self || m.Self
		out.Members = append(out.Members, m)
	}
	if out.NextAfter != 0 && (len(rows) != 100 || out.NextAfter != last) {
		return MemberPage{}, bad
	}
	return out, nil
}

func (c *Client) ChangeMember(ctx context.Context, action string, id int64, body []byte) (MemberReceipt, error) {
	var out MemberReceipt
	bad := &UsageError{Err: errors.New("invalid membership request; check the role, target revision and confirmation")}
	if len(body) > MemberBodyLimit {
		return out, bad
	}
	method, path := http.MethodPost, "/members"
	var keys []string
	switch action {
	case "add":
		if id != 0 {
			return out, bad
		}
		keys = []string{"confirm", "request_id", "role"}
	case "set-role", "remove":
		if id <= 0 {
			return out, bad
		}
		path += "/" + strconv.FormatInt(id, 10)
		keys = []string{"confirm", "expected_revision"}
		if action == "set-role" {
			method = http.MethodPut
			path += "/role"
			keys = append(keys, "role")
		} else {
			path += "/remove"
		}
	default:
		return out, bad
	}
	if _, ok := memberObject(body, keys...); !ok {
		return out, bad
	}
	var input struct {
		Confirm   bool   `json:"confirm"`
		Role      string `json:"role"`
		Revision  string `json:"expected_revision"`
		RequestID string `json:"request_id"`
	}
	if json.Unmarshal(body, &input) != nil || !input.Confirm || action != "remove" && !memberEditable(input.Role) || action != "add" && !ValidWorkspaceRevision(input.Revision) || action == "add" && !ValidWorkspaceRevision(input.RequestID) {
		return out, bad
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	data, err := c.memberHTTP(ctx, method, path, body)
	if err != nil {
		return out, err
	}
	if _, ok := memberObject(data, "member_id", "role", "revision", "changed", "removed"); !ok || json.Unmarshal(data, &out) != nil || out.MemberID <= 0 || !ValidWorkspaceRevision(out.Revision) || (!memberEditable(out.Role) && !(action == "add" && !out.Changed && out.Role == "owner")) || id != 0 && out.MemberID != id || out.Removed != (action == "remove") || (action == "set-role" || action == "add" && out.Changed) && out.Role != input.Role || action == "remove" && (!out.Changed || out.Revision != input.Revision) || action == "set-role" && out.Changed != (out.Revision != input.Revision) {
		return MemberReceipt{}, ErrMemberOutcomeUnknown
	}
	return out, nil
}

func (c *Client) memberHTTP(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.hc.Timeout)
	defer cancel()
	req, err := c.newRequest(ctx, method, "/api/v1"+path, bytes.NewReader(body))
	if err != nil {
		return nil, ErrMemberOutcomeUnknown
	}
	req.GetBody = nil
	var nonce string
	if body != nil {
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return nil, ErrMemberOutcomeUnknown
		}
		nonce = hex.EncodeToString(random[:])
		req.Header.Set(memberRequestHeader, nonce)
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return nil, ErrMemberOutcomeUnknown
	}
	defer res.Body.Close()
	status := res.StatusCode
	if status != http.StatusOK && (status < 400 || status >= 500 || status == 408 || status == 499) {
		return nil, ErrMemberOutcomeUnknown
	}
	if body == nil && status != http.StatusOK {
		return nil, workspaceHTTPError(status)
	}
	media, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return nil, ErrMemberOutcomeUnknown
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, memberReceiptLimit+1))
	if err != nil || len(data) > memberReceiptLimit {
		return nil, ErrMemberOutcomeUnknown
	}
	if nonce != "" {
		values := res.Header.Values(memberRequestHeader)
		if len(values) != 1 || values[0] != nonce {
			return nil, ErrMemberOutcomeUnknown
		}
	}
	if status != http.StatusOK {
		code := map[int]string{400: "invalid", 401: "unauthorized", 403: "forbidden", 404: "not_found", 409: "conflict", 423: "ingress_locked"}[status]
		if code == "" || !memberErrorCode(data, code) {
			return nil, ErrMemberOutcomeUnknown
		}
		if status == 409 {
			return nil, &APIError{HTTPStatus: status, Code: "conflict", Message: "membership conflict; reread members before another change"}
		}
		return nil, workspaceHTTPError(status)
	}
	return data, nil
}

func memberErrorCode(raw []byte, code string) bool {
	parts, ok := memberObject(raw, "code", "message", "request_id")
	if !ok {
		return false
	}
	var wireCode, message, id string
	return json.Unmarshal(parts["code"], &wireCode) == nil && wireCode == code && json.Unmarshal(parts["message"], &message) == nil && message != "" && json.Unmarshal(parts["request_id"], &id) == nil
}
