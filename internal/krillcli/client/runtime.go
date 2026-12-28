package client

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"unicode/utf8"
)

type RuntimeSaved struct {
	ID       int64  `json:"id"`
	Revision string `json:"revision"`
}

const RuntimeBodyLimit = 64 << 10

func (c *Client) SaveRuntime(ctx context.Context, ref, section string, raw []byte) (RuntimeSaved, error) {
	var out RuntimeSaved
	switch section {
	case "volumes", "ports", "healthcheck", "env-batch":
	default:
		return out, &UsageError{Err: errors.New("unknown runtime section")}
	}
	if len(raw) > RuntimeBodyLimit || !utf8.Valid(raw) || !json.Valid(raw) {
		return out, &UsageError{Err: errors.New("expected a JSON settings request on stdin (64 KiB maximum)")}
	}
	// Preserve duplicate keys for the server's strict decoder. A proxy can echo
	// the body in a refusal, redirect or invalid response; never print that text.
	path, err := c.appPath(ctx, ref, section)
	if err != nil {
		return out, err
	}
	req, err := c.newRequest(ctx, http.MethodPut, path, bytes.NewReader(raw))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.hc.Do(req)
	if err != nil {
		return out, errors.New("settings request failed; check app config before retrying")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		msg := "settings request refused"
		switch res.StatusCode {
		case 400:
			msg = "invalid settings, revision or app path; use the numeric application id if ambiguous"
		case 401, 403:
			msg = "insufficient access for these settings"
		case 404:
			msg = "application, setting or runtime route not found; check the server version"
		case 409:
			msg = "settings conflict; inspect app config and dependencies before retrying"
		case 423:
			msg = "settings locked by ingress"
		}
		return out, &APIError{HTTPStatus: res.StatusCode, Code: http.StatusText(res.StatusCode), Message: msg}
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&out); err != nil || out.ID <= 0 || len(out.Revision) != 64 {
		return RuntimeSaved{}, errors.New("unconfirmed settings response; check app config")
	}
	if _, err := hex.DecodeString(out.Revision); err != nil {
		return RuntimeSaved{}, errors.New("invalid settings revision; check app config")
	}
	return out, nil
}
