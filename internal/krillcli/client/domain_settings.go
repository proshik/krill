package client

import (
	"context"
	"errors"
	"net/http"
	"net/url"
)

type DomainSettings struct {
	Saved       ConfigDomain `json:"saved"`
	PrimaryHost string       `json:"primary_host"`
	HostApps    int          `json:"host_apps"`
	Revision    string       `json:"revision"`
	Changed     bool         `json:"changed"`
	LabelSync   string       `json:"label_sync"`
	Route       string       `json:"route"`
}

type DomainChange struct {
	Host             string `json:"host"`
	ExpectedRevision string `json:"expected_revision"`
	Setting          string `json:"setting"`
	Value            bool   `json:"value"`
}

func (c *Client) DomainSettings(ctx context.Context, ref, host string) (DomainSettings, error) {
	var out DomainSettings
	err := c.refShaped(ctx, ref, "domain-settings", "domain settings", url.Values{"host": {host}}, &out)
	return out, c.domainRouteError(ctx, err)
}

func (c *Client) SetDomain(ctx context.Context, ref string, in DomainChange) (DomainSettings, error) {
	var out DomainSettings
	err := c.do(ctx, http.MethodPut, appPath(ref, "domain-settings"), in, &out)
	return out, c.domainRouteError(ctx, err)
}

func (c *Client) domainRouteError(ctx context.Context, err error) error {
	var ae *APIError
	if !errors.As(err, &ae) || !isRouterNotFound(ae) {
		return err
	}
	if _, probeErr := c.Whoami(ctx); probeErr != nil {
		return probeErr
	}
	return &UsageError{Err: errors.New("the Agent API is available but domain settings are not; check for fixed Link ingress, an older Krill release or a proxy restriction")}
}
