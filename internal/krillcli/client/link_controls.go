package client

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type LinkStatus struct {
	Role         string                     `json:"role"`
	LinkHost     string                     `json:"link_host,omitempty"`
	Certificates map[string]LinkCertificate `json:"certificates,omitempty"`
	Peers        []LinkPeer                 `json:"peers,omitempty"`
	OpenCodes    []LinkOpenCode             `json:"open_codes,omitempty"`
	Destinations []string                   `json:"destinations,omitempty"`
	OrgGrants    []int64                    `json:"org_grants,omitempty"`
	Client       *LinkClientStatus          `json:"client,omitempty"`
	Errors       []string                   `json:"errors,omitempty"`
}

type LinkCertificate struct {
	SHA256   string    `json:"sha256"`
	NotAfter time.Time `json:"not_after"`
}

type LinkPeer struct {
	Name            string          `json:"name"`
	Certificate     LinkCertificate `json:"certificate"`
	Connected       bool            `json:"connected"`
	RefusalCategory string          `json:"refusal_category,omitempty"`
}

type LinkOpenCode struct {
	PeerName  string    `json:"peer_name"`
	ExpiresAt time.Time `json:"expires_at"`
}

type LinkClientStatus struct {
	State         string `json:"state"`
	RelaySNI      string `json:"relay_sni,omitempty"`
	RelayCASHA256 string `json:"relay_ca_sha256,omitempty"`
	ErrorCategory string `json:"error_category,omitempty"`
}

type AppLinkStatus struct {
	Connected bool     `json:"connected"`
	Saved     []string `json:"saved"`
	Offered   []string `json:"offered"`
	Pending   bool     `json:"pending"`
}

type LinkEgressResult struct {
	Pending bool `json:"pending"`
}

type linkDestinations struct {
	Destinations []string `json:"destinations"`
}

func (c *Client) LinkStatus(ctx context.Context) (LinkStatus, error) {
	return c.linkStatus(ctx, c.hc)
}

func (c *Client) linkStatus(ctx context.Context, hc *http.Client) (LinkStatus, error) {
	var out LinkStatus
	if _, err := c.linkRequestWith(ctx, hc, http.MethodGet, "/api/v1/link", nil, &out); err != nil {
		return LinkStatus{}, err
	}
	switch out.Role {
	case "off", "relay":
		return out, nil
	case "client":
		if out.Client != nil && out.Client.State != "" {
			return out, nil
		}
	}
	return LinkStatus{}, errLinkInvalidReply
}

func (c *Client) LinkIdentity(ctx context.Context) (Whoami, error) {
	out, _, err := c.linkIdentity(ctx, c.hc)
	return out, err
}

func (c *Client) linkIdentity(ctx context.Context, hc *http.Client) (Whoami, http.Header, error) {
	var out Whoami
	header, err := c.linkRequestWith(ctx, hc, http.MethodGet, "/api/v1/whoami", nil, &out)
	if err != nil {
		return Whoami{}, nil, err
	}
	if out.UserID <= 0 || out.OrgID <= 0 || out.Level == "" || out.Role == "" {
		return Whoami{}, nil, errLinkInvalidReply
	}
	return out, header, nil
}

type LinkAppTarget struct {
	ID   int64  `json:"id"`
	Path string `json:"path"`
}

func (c *Client) LookupLinkApp(ctx context.Context, ref string) (LinkAppTarget, error) {
	path, err := c.linkAppPath(ctx, ref, "")
	if err != nil {
		return LinkAppTarget{}, err
	}
	var out LinkAppTarget
	if err := c.linkRequest(ctx, http.MethodGet, path, nil, &out); err != nil {
		return LinkAppTarget{}, err
	}
	if strings.Contains(ref, "/") && out.Path != ref {
		return LinkAppTarget{}, &UsageError{Err: errors.New("server returned a different application path; verify the numeric application id")}
	}
	if out.ID <= 0 || out.Path == "" {
		return LinkAppTarget{}, errLinkInvalidReply
	}
	return out, nil
}

func (c *Client) linkAppPath(ctx context.Context, ref, verb string) (string, error) {
	if !WellFormedRef(ref) {
		return "", &UsageError{Err: errors.New("APP must be a numeric id or project/environment/app")}
	}
	escaped, needsExact := escapeAppRef(ref)
	path := "/api/v1/apps/" + escaped
	if verb == "" {
		return path, nil
	}
	if needsExact {
		_, header, err := c.linkIdentity(ctx, c.hc)
		if err != nil {
			return "", err
		}
		if header.Get("Krill-App-References") != "exact" {
			return "", &UsageError{Err: errors.New("server does not confirm exact path support; use the verified numeric application id")}
		}
	}
	return path + "/" + verb, nil
}

func (c *Client) linkMutation(ctx context.Context, method, path string, in any) error {
	var out struct {
		Status string `json:"status"`
	}
	if err := c.linkRequest(ctx, method, path, in, &out); err != nil {
		return err
	}
	if out.Status != "ok" {
		return ErrLinkOutcomeUnknown
	}
	return nil
}

func (c *Client) SetLinkRole(ctx context.Context, role, host string) error {
	return c.linkMutation(ctx, http.MethodPut, "/api/v1/link/role", map[string]string{"role": role, "link_host": host})
}

func (c *Client) RemoveLinkPeer(ctx context.Context, name string) error {
	return c.linkMutation(ctx, http.MethodPost, "/api/v1/link/peers/"+url.PathEscape(name)+"/remove", nil)
}

func (c *Client) UnpairLink(ctx context.Context) error {
	return c.linkMutation(ctx, http.MethodPost, "/api/v1/link/unpair", nil)
}

func (c *Client) SetLinkDestinations(ctx context.Context, ds []string) error {
	return c.linkMutation(ctx, http.MethodPut, "/api/v1/link/destinations", linkDestinations{Destinations: ds})
}

func (c *Client) SetLinkOrgGrants(ctx context.Context, orgs []int64) error {
	return c.linkMutation(ctx, http.MethodPut, "/api/v1/link/org-grants", struct {
		Orgs []int64 `json:"orgs"`
	}{Orgs: orgs})
}

func (c *Client) AppLink(ctx context.Context, ref string) (AppLinkStatus, error) {
	path, err := c.linkAppPath(ctx, ref, "link")
	if err != nil {
		return AppLinkStatus{}, err
	}
	var out AppLinkStatus
	if err := c.linkRequest(ctx, http.MethodGet, path, nil, &out); err != nil {
		return AppLinkStatus{}, err
	}
	return out, nil
}

func (c *Client) SetAppEgress(ctx context.Context, ref string, ds []string) (LinkEgressResult, error) {
	path, err := c.linkAppPath(ctx, ref, "egress")
	if err != nil {
		return LinkEgressResult{}, err
	}
	var out LinkEgressResult
	if err := c.linkRequest(ctx, http.MethodPut, path, linkDestinations{Destinations: ds}, &out); err != nil {
		return LinkEgressResult{}, err
	}
	return out, nil
}
