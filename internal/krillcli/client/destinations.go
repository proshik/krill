package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const destinationPath = "/api/v1/backup-destinations"

var ErrDestinationUnknown = errors.New("destination result unknown; reread the unique name and ID in the same context before considering a new request; do not retry automatically")

type DestinationTarget struct {
	Name     string `json:"name"`
	Endpoint string `json:"endpoint"`
	Region   string `json:"region"`
	Bucket   string `json:"bucket"`
}

type DestinationView struct {
	ID int64 `json:"id"`
	DestinationTarget
	Revision  string `json:"revision"`
	Ready     bool   `json:"ready"`
	Databases int64  `json:"databases"`
	Volumes   int64  `json:"volumes"`
	Buckets   int64  `json:"buckets"`
}

type DestinationPreview struct {
	OrgID int64 `json:"org_id"`
	DestinationTarget
	Confirmation string `json:"confirmation"`
}

type DestinationCreated struct {
	ID    int64 `json:"id"`
	OrgID int64 `json:"org_id"`
	DestinationTarget
	Created bool `json:"created"`
}

type DestinationDeleted struct {
	ID       int64  `json:"id"`
	Revision string `json:"revision"`
}

var (
	destinationRevision     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	destinationConfirmation = regexp.MustCompile(`^[A-Z2-7]{26}$`)
	destinationPublicToken  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,62}$`)
)

func destinationFields(t *DestinationTarget) map[string]any {
	return map[string]any{"name": &t.Name, "endpoint": &t.Endpoint, "region": &t.Region, "bucket": &t.Bucket}
}

func destinationOrigin(text string) (string, bool) {
	if text == "" {
		return "", true
	}
	if strings.ContainsAny(text, "?#\\%") {
		return "", false
	}
	u, err := url.Parse(text)
	if err != nil || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || (u.Path != "" && u.Path != "/") || strings.HasSuffix(u.Host, ":") {
		return "", false
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.String()
	}
	if strings.ContainsFunc(host, func(r rune) bool { return r > unicode.MaxASCII || unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return "", false
	}
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return "", false
		}
		if u.Scheme == "https" && n == 443 || u.Scheme == "http" && n == 80 {
			port = ""
		} else {
			port = strconv.FormatUint(n, 10)
		}
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return u.Scheme + "://" + host, true
}

func decodeDestinationView(data []byte, id int64) (DestinationView, error) {
	var v DestinationView
	fields := destinationFields(&v.DestinationTarget)
	fields["id"], fields["revision"], fields["ready"] = &v.ID, &v.Revision, &v.Ready
	fields["databases"], fields["volumes"], fields["buckets"] = &v.Databases, &v.Volumes, &v.Buckets
	if !decodeStateBackupObject(data, fields) || v.ID <= 0 || id > 0 && v.ID != id || !destinationRevision.MatchString(v.Revision) || v.Databases < 0 || v.Volumes < 0 || v.Buckets < 0 {
		return DestinationView{}, ErrDestinationUnknown
	}
	origin, ok := destinationOrigin(v.Endpoint)
	if !ok || origin != v.Endpoint || v.Name == "" || strings.ContainsFunc(v.Name, unicode.IsControl) ||
		v.Region != "" && !destinationPublicToken.MatchString(v.Region) || v.Bucket != "" && !destinationPublicToken.MatchString(v.Bucket) {
		return DestinationView{}, ErrDestinationUnknown
	}
	return v, nil
}

func (c *Client) ListBackupDestinations(ctx context.Context) ([]DestinationView, error) {
	raw, err := c.destinationRequest(ctx, http.MethodGet, "", nil)
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	var rows []json.RawMessage
	if json.Unmarshal(raw, &rows) != nil || rows == nil {
		return nil, ErrDestinationUnknown
	}
	out := make([]DestinationView, 0, len(rows))
	for _, row := range rows {
		v, err := decodeDestinationView(row, 0)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (c *Client) GetBackupDestination(ctx context.Context, id int64) (DestinationView, error) {
	raw, err := c.destinationRequest(ctx, http.MethodGet, "/"+strconv.FormatInt(id, 10), nil)
	if err != nil {
		return DestinationView{}, err
	}
	defer clear(raw)
	return decodeDestinationView(raw, id)
}

func (c *Client) PreviewBackupDestination(ctx context.Context, t DestinationTarget) (DestinationPreview, error) {
	if err := c.requireProtectedInput(); err != nil {
		return DestinationPreview{}, err
	}
	want := t
	var ok bool
	want.Endpoint, ok = destinationOrigin(t.Endpoint)
	if !ok || strings.HasPrefix(want.Endpoint, "http:") {
		return DestinationPreview{}, &APIError{HTTPStatus: 400, Code: "invalid", Message: "invalid_destination_target"}
	}
	want.Name = strings.TrimSpace(t.Name)
	raw, err := c.destinationRequest(ctx, http.MethodPost, "/preview", t)
	if err != nil {
		return DestinationPreview{}, err
	}
	defer clear(raw)
	var out DestinationPreview
	fields := destinationFields(&out.DestinationTarget)
	fields["org_id"], fields["confirmation"] = &out.OrgID, &out.Confirmation
	if !decodeStateBackupObject(raw, fields) || out.OrgID <= 0 || !destinationConfirmation.MatchString(out.Confirmation) || out.DestinationTarget != want {
		return DestinationPreview{}, ErrDestinationUnknown
	}
	return out, nil
}

func (c *Client) ApplyBackupDestination(ctx context.Context, p DestinationPreview, access, secret []byte) (DestinationCreated, error) {
	if err := c.requireProtectedInput(); err != nil {
		return DestinationCreated{}, err
	}
	in := struct {
		DestinationTarget
		Confirmation string `json:"confirmation"`
		AccessKey    string `json:"access_key"`
		SecretKey    string `json:"secret_key"`
	}{p.DestinationTarget, p.Confirmation, string(access), string(secret)}
	raw, err := c.destinationRequest(ctx, http.MethodPost, "", in)
	if err != nil {
		return DestinationCreated{}, err
	}
	defer clear(raw)
	var out DestinationCreated
	fields := destinationFields(&out.DestinationTarget)
	fields["org_id"], fields["id"], fields["created"] = &out.OrgID, &out.ID, &out.Created
	if !decodeStateBackupObject(raw, fields) || out.ID <= 0 || out.OrgID != p.OrgID || out.DestinationTarget != p.DestinationTarget {
		return DestinationCreated{}, ErrDestinationUnknown
	}
	return out, nil
}

func (c *Client) DeleteBackupDestination(ctx context.Context, id, confirm int64, revision string) (DestinationDeleted, error) {
	raw, err := c.destinationRequest(ctx, http.MethodPost, "/"+strconv.FormatInt(id, 10)+"/delete", map[string]any{"confirm_id": confirm, "expected_revision": revision})
	if err != nil {
		return DestinationDeleted{}, err
	}
	defer clear(raw)
	var out DestinationDeleted
	if !decodeStateBackupObject(raw, map[string]any{"id": &out.ID, "revision": &out.Revision}) || out.ID != id || out.Revision != revision {
		return DestinationDeleted{}, ErrDestinationUnknown
	}
	return out, nil
}

func (c *Client) destinationRequest(ctx context.Context, method, suffix string, input any) ([]byte, error) {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return nil, errors.New("cannot encode destination request")
		}
		defer clear(data)
		body = bytes.NewReader(data)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	req, err := c.newRequest(ctx, method, destinationPath+suffix, body)
	if err != nil {
		return nil, ErrDestinationUnknown
	}
	req.GetBody = nil
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, ErrDestinationUnknown
	}
	defer resp.Body.Close()
	limit := 16 << 10
	if method == http.MethodGet && suffix == "" {
		limit = 4 << 20
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit+1)))
	if err != nil || len(raw) > limit || !utf8.Valid(raw) {
		clear(raw)
		return nil, ErrDestinationUnknown
	}
	if resp.StatusCode != http.StatusOK {
		defer clear(raw)
		return nil, destinationResponseError(resp.StatusCode, raw)
	}
	return raw, nil
}

func destinationResponseError(status int, raw []byte) error {
	if status == http.StatusNotFound && bytes.Equal(raw, []byte("404 page not found\n")) {
		return &APIError{HTTPStatus: status, Code: "http_404", Message: "backup destination endpoint not available"}
	}
	var code, message, requestID string
	if !decodeStateBackupObject(raw, map[string]any{"code": &code, "message": &message, "request_id": &requestID}, "request_id") {
		return ErrDestinationUnknown
	}
	switch {
	case status == 400 && code == "invalid", status == 409 && code == "conflict":
		switch message {
		case "invalid_destination_target", "invalid_destination_request", "invalid_destination_id", "invalid_destination_pair", "protected_input_required",
			"destination_encryption_required", "destination_confirmation_required", "destination_mismatch", "destination_revision_changed", "destination_check_failed",
			"destination_in_use", "destination_address_blocked", "destination_redirect_refused":
			return &APIError{HTTPStatus: status, Code: code, Message: message}
		}
	case status == 401 && code == "unauthorized", status == 403 && code == "forbidden", status == 404 && code == "not_found",
		status == 423 && (code == "ingress_locked" || code == "ingress_gateway_locked"), status == 429 && code == "rate_limited":
		return &APIError{HTTPStatus: status, Code: code, Message: fmt.Sprintf("backup destination request refused: %s", http.StatusText(status))}
	}
	return ErrDestinationUnknown
}
