package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const DomainAssignmentBodyLimit = 4096

var (
	ErrDomainAssignmentUnknown = errors.New("domain assignment outcome unknown; read current state and check the route before further action; do not retry automatically")
	errDomainAssignmentRead    = errors.New("could not verify domain assignment response")
	domainRevisionPattern      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	domainHostPattern          = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?\.)+[A-Za-z]{2,}$`)
	domainPathSegment          = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)
)

type DomainAssignment struct {
	AppID       int64                 `json:"app_id"`
	DomainID    int64                 `json:"domain_id"`
	PrimaryHost string                `json:"primary_host"`
	HostApps    int                   `json:"host_apps"`
	Revision    string                `json:"revision"`
	Saved       DomainAssignmentRoute `json:"saved"`
}

type DomainAssignmentRoute struct {
	Host       string   `json:"host"`
	Mode       string   `json:"mode"`
	Paths      []string `json:"paths"`
	Primary    bool     `json:"primary"`
	TLS        bool     `json:"tls"`
	Exposed    bool     `json:"exposed"`
	Redirect   bool     `json:"redirect_to_primary"`
	Protection []string `json:"protection"`
}

type DomainAssignmentSaved struct {
	AppID       int64                 `json:"app_id"`
	DomainID    int64                 `json:"domain_id"`
	PrimaryHost string                `json:"primary_host"`
	HostApps    int                   `json:"host_apps"`
	Revision    string                `json:"revision"`
	Saved       DomainAssignmentRoute `json:"saved"`
	Changed     bool                  `json:"changed"`
	LabelSync   string                `json:"label_sync"`
	Route       string                `json:"route"`
}

type DomainAssignmentRemoved struct {
	AppID     int64  `json:"app_id"`
	DomainID  int64  `json:"domain_id"`
	Host      string `json:"host"`
	Removed   bool   `json:"removed"`
	LabelSync string `json:"label_sync"`
	Route     string `json:"route"`
}

type DomainDetachIntent struct {
	Host        string `json:"host"`
	DomainID    int64  `json:"expected_domain_id"`
	Revision    string `json:"expected_revision"`
	ConfirmHost string `json:"confirm_host"`
}

type domainPathsIntent struct {
	Host        string   `json:"host"`
	DomainID    int64    `json:"expected_domain_id"`
	Revision    string   `json:"expected_revision"`
	Mode        string   `json:"mode"`
	Paths       []string `json:"paths"`
	ConfirmHost *string  `json:"confirm_host,omitempty"`
}

func domainWireHost(s string) bool { return len(s) <= 253 && domainHostPattern.MatchString(s) }

func validDomainAssignment(in DomainAssignment, appID int64, host string) bool {
	s := in.Saved
	return in.AppID > 0 && (appID == 0 || in.AppID == appID) && in.DomainID > 0 && in.HostApps > 0 && domainWireHost(in.PrimaryHost) &&
		domainRevisionPattern.MatchString(in.Revision) && s.Host == host && s.Primary == (s.Host == in.PrimaryHost) && !(s.Primary && s.Redirect) &&
		s.Paths != nil && (s.Mode == "prefixes" && len(s.Paths) > 0 || s.Mode == "all_paths" && len(s.Paths) == 0) &&
		slices.IsSorted(s.Paths) && len(slices.Compact(slices.Clone(s.Paths))) == len(s.Paths) && !slices.Contains(s.Paths, "") &&
		s.Protection != nil && slices.Equal(s.Protection, slices.Compact(slices.Clone(s.Protection))) &&
		slices.IndexFunc(s.Protection, func(p string) bool { return p != "basic_auth" && p != "ip_allowlist" }) == -1
}

func validDomainSync(sync, route string) bool {
	return route == "unverified" && (sync == "not_requested" || sync == "requested" || sync == "failed")
}

func (c *Client) DomainAssignment(ctx context.Context, ref, host string) (DomainAssignment, error) {
	var out DomainAssignment
	id, err := autoDeployID(ref)
	if err != nil {
		return out, err
	}
	if !domainWireHost(host) {
		return out, &UsageError{Err: errors.New("expected an exact domain host")}
	}
	encoded, _ := escapeAppRef(ref)
	path := "/api/v1/apps/" + encoded + "/domain-paths?" + url.Values{"host": {host}}.Encode()
	if err := c.domainAssignmentRequest(ctx, http.MethodGet, path, nil, &out); err != nil {
		return DomainAssignment{}, err
	}
	if !validDomainAssignment(out, id, host) {
		return DomainAssignment{}, errDomainAssignmentRead
	}
	return out, nil
}

func (c *Client) domainAssignmentTarget(ctx context.Context, ref, host string, domainID int64, revision string) (int64, string, error) {
	id, err := autoDeployID(ref)
	if err != nil {
		return 0, "", err
	}
	if !domainWireHost(host) || domainID <= 0 || !domainRevisionPattern.MatchString(revision) {
		return 0, "", &UsageError{Err: errors.New("expected an exact host, positive domain id and revision from domain-paths")}
	}
	if id == 0 {
		out, err := c.DomainAssignment(ctx, ref, host)
		if err != nil {
			return 0, "", err
		}
		if out.DomainID != domainID || out.Revision != revision {
			return 0, "", &APIError{HTTPStatus: http.StatusConflict, Code: "conflict", Message: "domain assignment changed; read it again before taking further action"}
		}
		id = out.AppID
	}
	encoded, _ := escapeAppRef(ref)
	return id, "/api/v1/apps/" + encoded, nil
}

func (c *Client) ReplaceDomainPaths(ctx context.Context, ref string, raw []byte) (DomainAssignmentSaved, error) {
	var out DomainAssignmentSaved
	var in domainPathsIntent
	bad := &UsageError{Err: errors.New("expected a complete domain path replacement JSON object on stdin")}
	if len(raw) > DomainAssignmentBodyLimit || !validDomainJSONUnicode(raw) || !decodeLinkReply(raw, &in, true) || in.Paths == nil {
		return out, bad
	}
	paths := make([]string, 0, len(in.Paths))
	switch in.Mode {
	case "all_paths":
		if len(in.Paths) != 0 || in.ConfirmHost == nil || *in.ConfirmHost != in.Host {
			return out, bad
		}
	case "prefixes":
		if len(in.Paths) == 0 || in.ConfirmHost != nil {
			return out, bad
		}
		for _, path := range in.Paths {
			p, ok := strings.CutPrefix(strings.TrimSuffix(path, "/"), "/")
			if !ok || p == "" {
				return out, bad
			}
			for segment := range strings.SplitSeq(p, "/") {
				if segment == "." || segment == ".." || !domainPathSegment.MatchString(segment) {
					return out, bad
				}
			}
			paths = append(paths, "/"+p)
		}
		slices.Sort(paths)
		paths = slices.Compact(paths)
	default:
		return out, bad
	}
	id, path, err := c.domainAssignmentTarget(ctx, ref, in.Host, in.DomainID, in.Revision)
	if err != nil {
		return out, err
	}
	if err := c.domainAssignmentRequest(ctx, http.MethodPut, path+"/domain-paths", raw, &out); err != nil {
		return DomainAssignmentSaved{}, err
	}
	base := DomainAssignment{AppID: out.AppID, DomainID: out.DomainID, PrimaryHost: out.PrimaryHost, HostApps: out.HostApps, Revision: out.Revision, Saved: out.Saved}
	if !validDomainAssignment(base, id, in.Host) || out.DomainID != in.DomainID || out.Changed != (out.Revision != in.Revision) || out.Saved.Mode != in.Mode || !slices.Equal(out.Saved.Paths, paths) || out.Saved.Redirect || !validDomainSync(out.LabelSync, out.Route) {
		return DomainAssignmentSaved{}, ErrDomainAssignmentUnknown
	}
	return out, nil
}

func (c *Client) DetachDomain(ctx context.Context, ref string, in DomainDetachIntent) (DomainAssignmentRemoved, error) {
	var out DomainAssignmentRemoved
	if in.ConfirmHost != in.Host {
		return out, &UsageError{Err: errors.New("confirm the exact target host")}
	}
	id, path, err := c.domainAssignmentTarget(ctx, ref, in.Host, in.DomainID, in.Revision)
	if err != nil {
		return out, err
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return out, err
	}
	if err := c.domainAssignmentRequest(ctx, http.MethodPost, path+"/domain-detach", raw, &out); err != nil {
		return DomainAssignmentRemoved{}, err
	}
	if !out.Removed || out.Host != in.Host || out.AppID != id || out.DomainID != in.DomainID || !validDomainSync(out.LabelSync, out.Route) {
		return DomainAssignmentRemoved{}, ErrDomainAssignmentUnknown
	}
	return out, nil
}

func (c *Client) domainAssignmentRequest(ctx context.Context, method, path string, raw []byte, out any) error {
	var body io.Reader
	failure := errDomainAssignmentRead
	if method != http.MethodGet {
		failure = ErrDomainAssignmentUnknown
		body = bytes.NewReader(raw)
	}
	request, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return errors.New("could not construct domain assignment request")
	}
	if body != nil {
		request.GetBody = nil
		request.Header.Set("Content-Type", "application/json")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	response, err := c.hc.Do(request)
	if err != nil {
		return failure
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		if !linkDefiniteRefusal(response.StatusCode) || body != nil && !domainAssignmentRefusal(response) {
			return failure
		}
		return &APIError{HTTPStatus: response.StatusCode, Code: "domain_assignment_refused", Message: fmt.Sprintf("domain assignment request refused (HTTP %d); check access and read state before taking further action", response.StatusCode)}
	}
	limit := int64(16 << 10)
	if body == nil {
		// Legacy multipart fields allowed 32 + 10 MiB; JSON can expand each byte sixfold.
		limit += 6 * (42 << 20)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(data)) > limit || !validDomainJSONUnicode(data) || !decodeLinkReply(data, out, true) {
		return failure
	}
	return nil
}

func domainAssignmentRefusal(response *http.Response) bool {
	var expected string
	switch response.StatusCode {
	case http.StatusBadRequest:
		expected = "invalid"
	case http.StatusUnauthorized:
		expected = "unauthorized"
	case http.StatusForbidden:
		expected = "forbidden"
	case http.StatusNotFound:
		expected = "not_found"
	case http.StatusConflict:
		expected = "conflict"
	case http.StatusLocked:
		expected = "ingress_gateway_locked"
	case http.StatusTooManyRequests:
		expected = "rate_limited"
	default:
		return false
	}
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return false
	}
	var msg struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		RequestID string `json:"request_id,omitempty"`
	}
	const limit = 4096
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	return err == nil && len(data) <= limit && validDomainJSONUnicode(data) && decodeLinkReply(data, &msg, true) &&
		msg.Code == expected && strings.TrimSpace(msg.Message) != "" &&
		(expected == "unauthorized" || expected == "rate_limited" || strings.TrimSpace(msg.RequestID) != "")
}

func validDomainJSONUnicode(raw []byte) bool {
	if !utf8.Valid(raw) {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if i >= len(raw) || raw[i] != 'u' {
			continue
		}
		if i+5 > len(raw) {
			return false
		}
		unit, err := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		if err != nil || unit >= 0xdc00 && unit <= 0xdfff {
			return false
		}
		i += 4
		if unit >= 0xd800 && unit <= 0xdbff {
			if i+7 > len(raw) || string(raw[i+1:i+3]) != `\u` {
				return false
			}
			low, err := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
			if err != nil || low < 0xdc00 || low > 0xdfff {
				return false
			}
			i += 6
		}
	}
	return true
}
