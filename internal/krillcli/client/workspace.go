package client

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

var ErrWorkspaceChangeUnknown = errors.New("workspace change outcome unknown; read the workspace before deciding whether to repeat it")

type WorkspaceCounts struct {
	Applications int64 `json:"applications"`
	Systems      int64 `json:"systems"`
	Databases    int64 `json:"databases"`
	Buckets      int64 `json:"buckets"`
}

type WorkspaceCatalog struct {
	OrganizationID   int64  `json:"organization_id"`
	StatusSource     string `json:"status_source"`
	ProjectCount     int64  `json:"project_count"`
	EnvironmentCount int64  `json:"environment_count"`
	WorkspaceCounts
	Projects []WorkspaceProject `json:"projects"`
}

type WorkspaceProject struct {
	ID           int64                  `json:"id"`
	Name         string                 `json:"name"`
	Slug         string                 `json:"slug"`
	Path         []string               `json:"path"`
	Revision     string                 `json:"revision"`
	Environments []WorkspaceEnvironment `json:"environments"`
}

type WorkspaceEnvironment struct {
	ID        int64    `json:"id"`
	ProjectID int64    `json:"project_id"`
	Name      string   `json:"name"`
	Slug      string   `json:"slug"`
	Path      []string `json:"path"`
	WorkspaceCounts
	AppStatuses struct {
		Running   int64 `json:"running"`
		Idle      int64 `json:"idle"`
		Deploying int64 `json:"deploying"`
		Error     int64 `json:"error"`
		Unknown   int64 `json:"unknown"`
	} `json:"app_statuses"`
}

type WorkspaceSearch struct {
	OrganizationID int64            `json:"organization_id"`
	Matches        []WorkspaceMatch `json:"matches"`
}

type WorkspaceMatch struct {
	Kind          string   `json:"kind"`
	ID            int64    `json:"id"`
	Name          string   `json:"name"`
	ProjectID     int64    `json:"project_id,omitempty"`
	EnvironmentID int64    `json:"environment_id,omitempty"`
	ServerID      int64    `json:"server_id,omitempty"`
	Path          []string `json:"path"`
}

type WorkspaceChange struct {
	ID        int64    `json:"id"`
	ProjectID int64    `json:"project_id"`
	Name      string   `json:"name"`
	Slug      string   `json:"slug"`
	Path      []string `json:"path"`
	Revision  string   `json:"revision"`
	Created   *bool    `json:"created,omitempty"`
	Changed   *bool    `json:"changed,omitempty"`
}

func (c *Client) WorkspaceCatalog(ctx context.Context, projectID int64) (WorkspaceCatalog, error) {
	var out WorkspaceCatalog
	data, err := c.workspaceRequest(ctx, http.MethodGet, workspaceQuery("/workspace", projectID, nil), nil)
	if err != nil {
		return out, err
	}
	if !decodeWorkspaceResponse(data, &out) || out.OrganizationID <= 0 || out.Projects == nil || out.StatusSource != "stored" || out.ProjectCount != int64(len(out.Projects)) || (projectID > 0 && len(out.Projects) != 1) {
		return WorkspaceCatalog{}, errWorkspaceResponse
	}
	for _, p := range out.Projects {
		if p.ID <= 0 || (projectID > 0 && p.ID != projectID) || !validWorkspacePath(p.Path, p.Name, 1) || p.Environments == nil || !ValidWorkspaceRevision(p.Revision) {
			return WorkspaceCatalog{}, errWorkspaceResponse
		}
		for _, e := range p.Environments {
			if e.ID <= 0 || e.ProjectID != p.ID || !validWorkspacePath(e.Path, e.Name, 2) || e.Path[0] != p.Name {
				return WorkspaceCatalog{}, errWorkspaceResponse
			}
		}
	}
	return out, nil
}

func (c *Client) SearchWorkspace(ctx context.Context, term string, projectID int64) (WorkspaceSearch, error) {
	var out WorkspaceSearch
	data, err := c.workspaceRequest(ctx, http.MethodGet, workspaceQuery("/workspace/search", projectID, url.Values{"q": {term}}), nil)
	if err != nil {
		return out, err
	}
	if !decodeWorkspaceResponse(data, &out) || out.OrganizationID <= 0 || out.Matches == nil {
		return WorkspaceSearch{}, errWorkspaceResponse
	}
	for _, m := range out.Matches {
		var depth int
		switch m.Kind {
		case "project":
			depth = 1
			if m.ProjectID != m.ID || m.EnvironmentID != 0 {
				return WorkspaceSearch{}, errWorkspaceResponse
			}
		case "environment":
			depth = 2
			if m.EnvironmentID != m.ID || m.ProjectID <= 0 {
				return WorkspaceSearch{}, errWorkspaceResponse
			}
		case "app", "system", "logical_database", "bucket":
			depth = 3
			if m.ProjectID <= 0 || m.EnvironmentID <= 0 {
				return WorkspaceSearch{}, errWorkspaceResponse
			}
		case "database_server":
			depth = 1
			if m.ProjectID != 0 || m.EnvironmentID != 0 {
				return WorkspaceSearch{}, errWorkspaceResponse
			}
		default:
			return WorkspaceSearch{}, errWorkspaceResponse
		}
		if m.Kind == "logical_database" || m.Kind == "bucket" {
			if m.ServerID <= 0 {
				return WorkspaceSearch{}, errWorkspaceResponse
			}
		} else if m.ServerID != 0 {
			return WorkspaceSearch{}, errWorkspaceResponse
		}
		if m.ID <= 0 || !validWorkspacePath(m.Path, m.Name, depth) || (projectID > 0 && m.ProjectID != 0 && m.ProjectID != projectID) {
			return WorkspaceSearch{}, errWorkspaceResponse
		}
	}
	return out, nil
}

func workspaceQuery(path string, projectID int64, values url.Values) string {
	if projectID != 0 {
		if values == nil {
			values = make(url.Values)
		}
		values.Set("project_id", strconv.FormatInt(projectID, 10))
	}
	if len(values) != 0 {
		path += "?" + values.Encode()
	}
	return path
}

func (c *Client) CreateWorkspaceProject(ctx context.Context, name, description string) (WorkspaceChange, error) {
	return c.changeWorkspace(ctx, "/projects", name, description, "", 0, false)
}

func (c *Client) CreateWorkspaceEnvironment(ctx context.Context, projectID int64, name, revision string) (WorkspaceChange, error) {
	return c.changeWorkspace(ctx, fmt.Sprintf("/projects/%d/environments", projectID), name, "", revision, projectID, false)
}

func (c *Client) RenameWorkspaceProject(ctx context.Context, projectID int64, name, revision string) (WorkspaceChange, error) {
	return c.changeWorkspace(ctx, fmt.Sprintf("/projects/%d/rename", projectID), name, "", revision, projectID, true)
}

func (c *Client) changeWorkspace(ctx context.Context, path, name, description, revision string, projectID int64, rename bool) (WorkspaceChange, error) {
	var out WorkspaceChange
	body, err := json.Marshal(struct {
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
		Revision    string `json:"expected_revision,omitempty"`
	}{name, description, revision})
	if err != nil {
		return out, err
	}
	if len(body) > RuntimeBodyLimit {
		return out, &UsageError{Err: errors.New("workspace request is too large")}
	}
	data, err := c.workspaceWriteReceipt(ctx, path, body)
	if err != nil {
		return out, err
	}
	depth := 1
	if !rename && projectID > 0 {
		depth = 2
	}
	wantName := name
	if rename {
		wantName = strings.TrimSpace(name)
	}
	if !decodeWorkspaceResponse(data, &out) || out.ID <= 0 || out.ProjectID <= 0 || out.Name != wantName || !workspaceSlugPattern.MatchString(out.Slug) || !validWorkspacePath(out.Path, out.Name, depth) || !ValidWorkspaceRevision(out.Revision) || (depth == 1 && out.ProjectID != out.ID) || (projectID != 0 && projectID != out.ProjectID) {
		return WorkspaceChange{}, ErrWorkspaceChangeUnknown
	}
	if rename {
		if out.Created != nil || out.Changed == nil || *out.Changed != (out.Revision != revision) {
			return WorkspaceChange{}, ErrWorkspaceChangeUnknown
		}
	} else if out.Changed != nil || out.Created == nil || out.Slug != expectedWorkspaceSlug(name) || (depth == 2 && out.Revision != revision) {
		return WorkspaceChange{}, ErrWorkspaceChangeUnknown
	}
	return out, nil
}

const workspaceReceiptLimit = 1 << 20

func (c *Client) workspaceWriteReceipt(ctx context.Context, path string, body []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.hc.Timeout)
	defer cancel()
	req, err := c.newRequest(ctx, http.MethodPost, "/api/v1"+path, bytes.NewReader(body))
	if err != nil {
		return nil, ErrWorkspaceChangeUnknown
	}
	req.Header.Set("Content-Type", "application/json")
	req.GetBody = nil
	// A single RoundTrip never interprets Location or replays a submitted body.
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return nil, ErrWorkspaceChangeUnknown
	}
	defer res.Body.Close()
	status := res.StatusCode
	if status != http.StatusOK {
		if status < 400 || status >= 500 || status == http.StatusRequestTimeout || status == 499 {
			return nil, fmt.Errorf("HTTP %d: %w", status, ErrWorkspaceChangeUnknown)
		}
		if status == http.StatusConflict {
			return nil, &APIError{HTTPStatus: status, Message: "HTTP 409: workspace conflict; read the workspace before making another change"}
		}
		return nil, workspaceHTTPError(status)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, workspaceReceiptLimit+1))
	if err != nil || len(data) > workspaceReceiptLimit {
		return nil, ErrWorkspaceChangeUnknown
	}
	return data, nil
}

var workspaceSlugPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// Verify the wire slug without linking the CLI to the server's org and database packages.
func expectedWorkspaceSlug(name string) string {
	mapped := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		case r == ' ', r == '-', r == '_', r == '.':
			return '-'
		default:
			return -1
		}
	}, strings.ToLower(strings.TrimSpace(name)))
	return strings.Join(strings.FieldsFunc(mapped, func(r rune) bool { return r == '-' }), "-")
}

func validWorkspacePath(path []string, name string, depth int) bool {
	if len(path) != depth || path[depth-1] != name {
		return false
	}
	for _, segment := range path {
		if segment == "" || strings.ContainsRune(segment, 0) {
			return false
		}
	}
	return true
}

func ValidWorkspaceRevision(revision string) bool {
	_, err := hex.DecodeString(revision)
	return len(revision) == 64 && err == nil && strings.ToLower(revision) == revision
}

func decodeWorkspaceResponse(data []byte, result any) bool {
	if !utf8.Valid(data) || !receiptObject(data, false) || !workspaceUnicodeEscapesPaired(data) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return d.Decode(result) == nil
}

// Runs after JSON syntax validation; encoding/json otherwise replaces unmatched surrogates.
func workspaceUnicodeEscapesPaired(data []byte) bool {
	for i := 0; i < len(data); i++ {
		if data[i] != '\\' {
			continue
		}
		i++
		if data[i] != 'u' {
			continue
		}
		unit, _ := strconv.ParseUint(string(data[i+1:i+5]), 16, 16)
		i += 4
		if unit < 0xd800 || unit > 0xdfff {
			continue
		}
		if unit >= 0xdc00 || i+6 >= len(data) || data[i+1] != '\\' || data[i+2] != 'u' {
			return false
		}
		low, _ := strconv.ParseUint(string(data[i+3:i+7]), 16, 16)
		if low < 0xdc00 || low > 0xdfff {
			return false
		}
		i += 6
	}
	return true
}
