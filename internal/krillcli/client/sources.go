package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/distribution/reference"
)

type SavedAppSource struct {
	ID             int64  `json:"id"`
	SourceType     string `json:"source_type"`
	Revision       string `json:"revision"`
	Redacted       bool   `json:"redacted,omitempty"`
	GitURL         string `json:"git_url,omitempty"`
	GitBranch      string `json:"git_branch,omitempty"`
	DockerfilePath string `json:"dockerfile_path,omitempty"`
	Image          string `json:"image,omitempty"`
	Tag            string `json:"tag,omitempty"`
}

type SourceSaved struct {
	ID         int64  `json:"id"`
	Revision   string `json:"revision"`
	Changed    *bool  `json:"changed"`
	NextAction string `json:"next_action"`
}

type GitAppCreated struct {
	ID            int64  `json:"id"`
	EnvironmentID int64  `json:"environment_id"`
	Domain        string `json:"domain"`
	Created       *bool  `json:"created"`
}

var (
	ErrSourceOutcomeUnknown = errors.New("source write outcome unknown; verify the saved state before sending another write")
	errSourceRead           = errors.New("source response could not be verified")
	sourceReceiptHost       = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,}$`)
	sourceReceiptTag        = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$`)
)

func (c *Client) AppSource(ctx context.Context, ref string) (SavedAppSource, error) {
	var out SavedAppSource
	path, err := c.appPath(ctx, ref, "source")
	if err != nil {
		return out, err
	}
	data, err := c.sourceRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return out, err
	}
	if !decodeWorkspaceResponse(data, &out) || !sourceReceiptID(out.ID, ref) || !ValidWorkspaceRevision(out.Revision) || !out.validCoordinates() {
		return SavedAppSource{}, errSourceRead
	}
	return out, nil
}

func (s SavedAppSource) validCoordinates() bool {
	text := func(v string) bool { return strings.IndexFunc(v, unicode.IsControl) < 0 && len(v) <= 1024 }
	switch s.SourceType {
	case "dockerfile":
		if s.Image != "" || s.Tag != "" || !text(s.GitBranch) || !text(s.DockerfilePath) ||
			!s.Redacted && (s.GitURL == "" || s.GitBranch == "" || s.DockerfilePath == "") {
			return false
		}
		if s.GitURL == "" {
			return true
		}
		u, err := url.Parse(s.GitURL)
		return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Opaque == "" && !strings.ContainsAny(s.GitURL, "?#%@\\")
	case "image":
		if s.GitURL != "" || s.GitBranch != "" || s.DockerfilePath != "" || !s.Redacted && (s.Image == "" || s.Tag == "") {
			return false
		}
		n, err := reference.ParseNormalizedNamed(s.Image)
		return (s.Image == "" || err == nil && reference.IsNameOnly(n)) && (s.Tag == "" || sourceReceiptTag.MatchString(s.Tag))
	default:
		return false
	}
}

func (c *Client) SaveAppSource(ctx context.Context, ref string, raw []byte) (SourceSaved, error) {
	var out SourceSaved
	path, err := c.appPath(ctx, ref, "source")
	if err != nil {
		return out, err
	}
	data, err := c.sourceRequest(ctx, http.MethodPut, path, raw)
	if err != nil {
		return out, err
	}
	expected := sourceRequestField(raw, "expected_revision")
	if !decodeWorkspaceResponse(data, &out) || !sourceReceiptID(out.ID, ref) || !ValidWorkspaceRevision(out.Revision) || out.Changed == nil ||
		!ValidWorkspaceRevision(expected) || *out.Changed != (out.Revision != expected) ||
		(*out.Changed && out.NextAction != "deploy") || (!*out.Changed && out.NextAction != "none") {
		return SourceSaved{}, ErrSourceOutcomeUnknown
	}
	return out, nil
}

func (c *Client) CreateGitApp(ctx context.Context, envID int64, raw []byte) (GitAppCreated, error) {
	var out GitAppCreated
	if envID <= 0 {
		return out, &UsageError{Err: errors.New("ENV_ID must be a positive environment id")}
	}
	data, err := c.sourceRequest(ctx, http.MethodPost, fmt.Sprintf("/api/v1/environments/%d/git-apps", envID), raw)
	if err != nil {
		return out, err
	}
	domain := strings.ToLower(strings.TrimSpace(sourceRequestField(raw, "domain")))
	if !decodeWorkspaceResponse(data, &out) || out.ID <= 0 || out.EnvironmentID != envID || out.Created == nil ||
		out.Domain != domain || !sourceReceiptHost.MatchString(out.Domain) || len(out.Domain) > 253 {
		return GitAppCreated{}, ErrSourceOutcomeUnknown
	}
	return out, nil
}

func sourceRequestField(raw []byte, key string) string {
	var fields map[string]json.RawMessage
	var value string
	if json.Unmarshal(raw, &fields) != nil || json.Unmarshal(fields[key], &value) != nil {
		return ""
	}
	return value
}

func sourceReceiptID(id int64, ref string) bool {
	n, err := strconv.ParseInt(ref, 10, 64)
	return id > 0 && (err != nil || n == id)
}

func (c *Client) sourceRequest(ctx context.Context, method, path string, raw []byte) ([]byte, error) {
	unknown := errSourceRead
	var body io.Reader
	if method != http.MethodGet {
		unknown = ErrSourceOutcomeUnknown
		if len(raw) > RuntimeBodyLimit || !utf8.Valid(raw) || !json.Valid(raw) {
			return nil, &UsageError{Err: errors.New("expected a JSON source request on stdin (64 KiB maximum)")}
		}
		body = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(ctx, c.hc.Timeout)
	defer cancel()
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return nil, unknown
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.GetBody = nil
	}
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return nil, unknown
	}
	defer res.Body.Close()
	if status := res.StatusCode; status != 200 {
		if status < 400 || status >= 500 || status == 408 || status == 499 {
			return nil, fmt.Errorf("HTTP %d: %w", status, unknown)
		}
		return nil, settingsError(res, "source")
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, RuntimeBodyLimit+1))
	if err != nil || len(data) > RuntimeBodyLimit {
		return nil, unknown
	}
	return data, nil
}
