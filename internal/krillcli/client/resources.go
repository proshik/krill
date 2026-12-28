package client

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"unicode/utf8"
)

func (c *Client) SaveResources(ctx context.Context, ref string, raw []byte) (RuntimeSaved, error) {
	var out RuntimeSaved
	if !WellFormedRef(ref) || path.Clean(ref) != ref || path.Clean("/"+ref) != "/"+ref {
		return out, &UsageError{Err: errors.New("APP must be an ID or project/environment/app")}
	}
	if len(raw) > RuntimeBodyLimit || !utf8.Valid(raw) || !json.Valid(raw) {
		return out, &UsageError{Err: errors.New("expected JSON on stdin (64 KiB maximum)")}
	}
	// Keep duplicate fields intact for the strict decoder. Do not echo proxy errors.
	err := c.do(ctx, http.MethodPut, appPath(ref, "resources"), json.RawMessage(raw), &out)
	if ae, ok := errors.AsType[*APIError](err); ok {
		msg := "resource settings request refused"
		switch ae.HTTPStatus {
		case 400:
			msg = "invalid resource settings or missing expected_revision"
		case 401, 403:
			msg = "live operator rights required"
		case 404:
			msg = "application or resource route not found; check server version"
		case 409:
			msg = "settings conflict; inspect app config before retrying"
		case 423:
			msg = "settings locked by ingress"
		}
		return RuntimeSaved{}, &APIError{HTTPStatus: ae.HTTPStatus, Code: http.StatusText(ae.HTTPStatus), Message: msg}
	}
	if err != nil || out.ID <= 0 || len(out.Revision) != 64 {
		return RuntimeSaved{}, errors.New("resource save unconfirmed; check app config before retrying")
	}
	if _, err := hex.DecodeString(out.Revision); err != nil {
		return RuntimeSaved{}, errors.New("invalid settings revision; check app config")
	}
	return out, nil
}
