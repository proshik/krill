package client

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"unicode/utf8"
)

type Placement struct {
	RuntimeSaved
	Mode            string   `json:"mode"`
	NodeIDs         []string `json:"node_ids"`
	EligibleNodeIDs []string `json:"eligible_node_ids"`
	LabelSync       *struct {
		Status  string   `json:"status"`
		Set     []string `json:"set,omitempty"`
		Cleared []string `json:"cleared,omitempty"`
		Failed  []string `json:"failed,omitempty"`
		Skipped []string `json:"skipped,omitempty"`
	} `json:"label_sync,omitempty"`
}

func (c *Client) AppPlacement(ctx context.Context, ref string) (Placement, error) {
	return c.placement(ctx, ref, http.MethodGet, nil)
}

func (c *Client) SavePlacement(ctx context.Context, ref string, raw []byte) (Placement, error) {
	if len(raw) > RuntimeBodyLimit || !utf8.Valid(raw) || !json.Valid(raw) {
		return Placement{}, &UsageError{Err: errors.New("expected JSON on stdin (64 KiB maximum)")}
	}
	return c.placement(ctx, ref, http.MethodPut, json.RawMessage(raw))
}

func (c *Client) placement(ctx context.Context, ref, method string, body any) (Placement, error) {
	var out Placement
	err := c.doApp(ctx, method, ref, "placement", nil, body, &out)
	if _, ok := errors.AsType[*UsageError](err); ok {
		return Placement{}, err
	}
	if ae, ok := errors.AsType[*APIError](err); ok {
		msg := "placement request refused"
		switch ae.HTTPStatus {
		case 400:
			msg = "invalid placement or application reference; check mode, node_ids and expected_revision; use the numeric application id if ambiguous"
		case 401, 403:
			msg = "live operator rights required"
		case 404:
			msg = "application or placement route not found; check server version"
		case 409:
			msg = "placement conflict; re-read placement and check eligible nodes, deployment and volume owners"
		case 423:
			msg = "placement locked by ingress"
		}
		return Placement{}, &APIError{HTTPStatus: ae.HTTPStatus, Code: http.StatusText(ae.HTTPStatus), Message: msg}
	}
	_, invalidRevision := hex.DecodeString(out.Revision)
	if err != nil || out.ID <= 0 || len(out.Revision) != 64 || invalidRevision != nil || out.NodeIDs == nil || out.EligibleNodeIDs == nil ||
		(out.Mode != "any" && out.Mode != "pin" && out.Mode != "global") || (out.LabelSync != nil) != (method == http.MethodPut) ||
		out.LabelSync != nil && out.LabelSync.Status != "complete" && out.LabelSync.Status != "partial" {
		return Placement{}, errors.New("placement unconfirmed; read placement before retrying")
	}
	return out, nil
}
