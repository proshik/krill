package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
)

func (c *Client) Monitoring(ctx context.Context, window *string) (json.RawMessage, error) {
	path := "/api/v1/monitoring"
	if window != nil {
		path += "?range=" + url.QueryEscape(*window)
	}
	var out json.RawMessage
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}
