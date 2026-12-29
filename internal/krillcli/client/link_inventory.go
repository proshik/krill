package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
)

func (c *Client) LinkInventory(ctx context.Context) (json.RawMessage, error) {
	var out json.RawMessage
	if err := c.do(ctx, http.MethodGet, "/api/v1/link/inventory", nil, &out); err != nil {
		if e, ok := errors.AsType[*APIError](err); ok {
			msg := http.StatusText(e.HTTPStatus)
			if e.IsNotFound() {
				msg = "Link inventory unavailable; check API settings, server version and ingress mode"
			}
			return nil, &APIError{HTTPStatus: e.HTTPStatus, Code: "link_inventory", Message: msg, RetryAfter: e.RetryAfter}
		}
		return nil, errors.New("could not read Link inventory")
	}
	return out, nil
}
