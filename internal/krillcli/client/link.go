package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
)

func (c *Client) LinkIngressStatus(ctx context.Context) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.do(ctx, http.MethodGet, "/api/v1/link/ingress", nil, &out)
	return out, err
}

func (c *Client) IngressOperation(ctx context.Context, id string) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.do(ctx, http.MethodGet, "/api/v1/link/ingress/operations/"+url.PathEscape(id), nil, &out)
	return out, err
}

func (c *Client) IngressCommand(ctx context.Context, verb string, body map[string]any) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.do(ctx, http.MethodPost, "/api/v1/link/ingress/"+url.PathEscape(verb), body, &out)
	return out, err
}

func (c *Client) LinkTraffic(ctx context.Context, peer string, serviceID *int64, destination *string) (json.RawMessage, error) {
	query := url.Values{"peer": {peer}}
	if serviceID != nil {
		query.Set("service_id", strconv.FormatInt(*serviceID, 10))
	}
	if destination != nil {
		query.Set("destination", *destination)
	}
	var out json.RawMessage
	err := c.do(ctx, http.MethodGet, "/api/v1/link/traffic?"+query.Encode(), nil, &out)
	return out, err
}
