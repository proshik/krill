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
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"
)

type RuntimeSaved struct {
	ID       int64  `json:"id"`
	Revision string `json:"revision"`
}

const RuntimeBodyLimit = 64 << 10

func (c *Client) SaveRuntime(ctx context.Context, ref, section string, raw []byte) (RuntimeSaved, error) {
	switch section {
	case "volumes", "ports", "healthcheck", "env-batch":
		return c.saveSettings(ctx, ref, section, raw)
	default:
		return RuntimeSaved{}, &UsageError{Err: errors.New("unknown runtime section")}
	}
}

func (c *Client) saveSettings(ctx context.Context, ref, section string, raw []byte) (RuntimeSaved, error) {
	var out RuntimeSaved
	err := c.settingsRequest(ctx, http.MethodPut, ref, section, raw, &out)
	if err != nil {
		return RuntimeSaved{}, err
	}
	if !out.valid(ref) {
		return RuntimeSaved{}, errUnconfirmed
	}
	return out, nil
}

func (out RuntimeSaved) valid(ref string) bool {
	id, err := strconv.ParseInt(ref, 10, 64)
	_, badRevision := hex.DecodeString(out.Revision)
	return out.ID > 0 && (err != nil || id == out.ID) && len(out.Revision) == 64 && badRevision == nil
}

var errUnconfirmed = errors.New("settings response unconfirmed; re-read the settings before retrying")

func (c *Client) settingsRequest(ctx context.Context, method, ref, section string, raw []byte, out any) error {
	var body io.Reader
	if method == http.MethodPut {
		if len(raw) > RuntimeBodyLimit || !utf8.Valid(raw) || !json.Valid(raw) {
			return &UsageError{Err: errors.New("expected a JSON settings request on stdin (64 KiB maximum)")}
		}
		// Send original bytes, including duplicate keys, to the strict server decoder.
		body = bytes.NewReader(raw)
	}
	path, err := c.appPath(ctx, ref, section)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, c.hc.Timeout)
	defer cancel()
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return errUnconfirmed
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Client.Do parses Location before CheckRedirect, losing the HTTP status
	// on a malformed redirect. Drafts need exactly one exchange, never Location.
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return errUnconfirmed
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return settingsError(res, section)
	}
	// Placement lists the eligible nodes and label results as well as the selection.
	const maxReceipt = 4 * RuntimeBodyLimit
	data, err := io.ReadAll(io.LimitReader(res.Body, maxReceipt+1))
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err != nil || len(data) > maxReceipt || !receiptObject(data, section == "placement") || decoder.Decode(out) != nil {
		return errUnconfirmed
	}
	return nil
}

// encoding/json folds even non-ASCII aliases such as the long s onto struct fields.
var receiptKey = regexp.MustCompile(`^[a-z_]+$`)

// Do not accept last-key-wins receipts, including inside label_sync.
func receiptObject(data []byte, placement bool) bool {
	d := json.NewDecoder(bytes.NewReader(data))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	seen := map[string]bool{}
	for d.More() {
		tok, err := d.Token()
		key, ok := tok.(string)
		if err != nil || !ok || seen[key] || !receiptKey.MatchString(key) {
			return false
		}
		seen[key] = true
		var value json.RawMessage
		if d.Decode(&value) != nil || string(value) == "null" || key == "label_sync" && (!placement || !receiptObject(value, false)) {
			return false
		}
	}
	_, err := d.Token()
	return err == nil && d.Decode(new(json.RawMessage)) == io.EOF
}

// chi generates host/random-counter IDs; a trusted proxy can also supply a trace ID.
var settingsRequestID = regexp.MustCompile(`^(?:[A-Za-z0-9.-]{1,253}/[A-Za-z0-9]{10}-[0-9]{6,20}|[a-fA-F0-9]{32}|[a-fA-F0-9]{8}(?:-[a-fA-F0-9]{4}){3}-[a-fA-F0-9]{12})$`)

func settingsError(res *http.Response, section string) error {
	// A proxy can reflect a secret in the body, Location or any envelope field.
	e := parseAPIError(res)
	switch e.Code {
	case "invalid", "unauthorized", "forbidden", "not_found", "conflict", "ingress_locked", "ingress_gateway_locked", "rate_limited", "internal", "unavailable":
	default:
		e.Code = "http_" + strconv.Itoa(e.HTTPStatus)
	}
	if !settingsRequestID.MatchString(e.RequestID) {
		e.RequestID = ""
	}
	msg := "settings request refused"
	switch e.HTTPStatus {
	case 400:
		msg = "invalid settings, revision or app path; use the numeric application id if ambiguous"
	case 401, 403:
		msg = "insufficient access for these settings"
	case 404:
		msg = "application, setting or route not found; check the server version"
	case 409:
		msg = "settings conflict; inspect app config and dependencies before retrying"
		if section == "placement" {
			msg = "placement conflict; re-read placement and check eligible nodes, deployment and volume owners"
		}
	case 423:
		msg = "settings locked by ingress"
	}
	e.Message = fmt.Sprintf("HTTP %d: %s", e.HTTPStatus, msg)
	if values := res.Header.Values("Retry-After"); !e.retryAfterSet && len(values) == 1 {
		if at, err := http.ParseTime(values[0]); err == nil {
			e.RetryAfter = max(0, at.Sub(time.Now().Truncate(time.Second)))
			e.retryAfterSet = true
		}
	}
	if e.retryAfterSet {
		e.Message += fmt.Sprintf(" (Retry-After: %d)", e.RetryAfter/time.Second)
	}
	return e
}
