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
	"reflect"
	"strings"
	"time"
	"unicode/utf8"
)

type CreateDatabaseInput struct {
	Name     string `json:"name"`
	Server   string `json:"server"`
	DBName   string `json:"db_name,omitempty"`
	Username string `json:"username,omitempty"`
}

type DatabaseResult struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	DBName   string `json:"db_name"`
	Username string `json:"username"`
	Server   string `json:"server"`
	Created  bool   `json:"created"`
}

type CreateAppInput struct {
	Name     string       `json:"name"`
	Image    string       `json:"image"`
	Tag      string       `json:"tag,omitempty"`
	Port     int          `json:"port"`
	Registry string       `json:"registry,omitempty"`
	Domain   *DomainInput `json:"domain,omitempty"`
}

type AppResult struct {
	ID      int64  `json:"id"`
	Path    string `json:"path"`
	Domain  string `json:"domain"`
	Created bool   `json:"created"`
}

type DomainInput struct {
	Host    string   `json:"host"`
	TLS     *bool    `json:"tls,omitempty"`
	Exposed bool     `json:"exposed,omitempty"`
	Paths   []string `json:"paths,omitempty"`
}

type DomainResult struct {
	ID      int64    `json:"id"`
	Host    string   `json:"host"`
	TLS     bool     `json:"tls"`
	Exposed bool     `json:"exposed"`
	Paths   []string `json:"paths"`
	Primary bool     `json:"primary"`
	Created bool     `json:"created"`
}

type LinkDatabaseInput struct {
	Var      string `json:"var"`
	Database string `json:"database,omitempty"`
	Server   string `json:"server,omitempty"`
	Field    string `json:"field,omitempty"`
	Scheme   string `json:"scheme,omitempty"`
}

type LinkResult struct {
	ID      int64  `json:"id"`
	Var     string `json:"var"`
	Target  string `json:"target"`
	Field   string `json:"field"`
	Created bool   `json:"created"`
}

func (c *Client) CreateDatabase(ctx context.Context, env string, in CreateDatabaseInput) (DatabaseResult, error) {
	path, err := environmentPath(env, "databases")
	if err != nil {
		return DatabaseResult{}, err
	}
	return provision[DatabaseResult](ctx, c, path, in)
}

func (c *Client) CreateApp(ctx context.Context, env string, in CreateAppInput) (AppResult, error) {
	path, err := environmentPath(env, "apps")
	if err != nil {
		return AppResult{}, err
	}
	return provision[AppResult](ctx, c, path, in)
}

func (c *Client) AddDomain(ctx context.Context, app string, in DomainInput) (DomainResult, error) {
	path, err := c.appPath(ctx, app, "domains")
	if err != nil {
		return DomainResult{}, err
	}
	return provision[DomainResult](ctx, c, path, in)
}

func (c *Client) LinkDatabase(ctx context.Context, app string, in LinkDatabaseInput) (LinkResult, error) {
	path, err := c.appPath(ctx, app, "db-links")
	if err != nil {
		return LinkResult{}, err
	}
	return provision[LinkResult](ctx, c, path, in)
}

// Unlike appPath, the environment handler uses chi parameters verbatim when
// RawPath is set. Use Go's canonical escaping and reject ambiguous dot segments.
func environmentPath(env, resource string) (string, error) {
	parts := strings.Split(env, "/")
	if len(parts) != 2 || strings.TrimSpace(env) != env || !utf8.ValidString(env) || strings.ContainsRune(env, 0) {
		return "", &UsageError{Err: errors.New("expected a project/environment path without outer whitespace")}
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", &UsageError{Err: errors.New("expected nonempty project and environment names other than . or ..")}
		}
	}
	return "/api/v1/environments/" + (&url.URL{Path: env}).EscapedPath() + "/" + resource, nil
}

var ErrProvisionUnknown = errors.New("provisioning outcome unknown; check the target before repeating the same request")

func provision[T any](ctx context.Context, c *Client, path string, in any) (T, error) {
	var zero, out T
	body, err := json.Marshal(in)
	if err != nil {
		return zero, err
	}
	// Logical database creation can run for two minutes on the server.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute+longSlack)
	defer cancel()
	req, err := c.newRequest(ctx, http.MethodPost, path, bytes.NewReader(body))
	if err != nil {
		return zero, &UsageError{Err: errors.New("invalid request URL")}
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.long.Do(req)
	if err != nil {
		return zero, ErrProvisionUnknown
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		e := lifecycleError(res)
		switch e.HTTPStatus {
		case 400:
			e.Message = "HTTP 400: check the settings and target for invalid or ambiguous names"
		case 403:
			e.Message += "; requires provision and live organization admin or owner rights"
		case 409:
			e.Message += "; inspect existing resources before retrying; do not choose a different name automatically"
		}
		if e.HTTPStatus < 400 || e.HTTPStatus >= 500 {
			return zero, fmt.Errorf("%w: %w", e, ErrProvisionUnknown)
		}
		return zero, e
	}
	const limit = 256 << 10
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(data) > limit || !receiptObject(data, false) {
		return zero, ErrProvisionUnknown
	}
	// These receipts are flat, with no optional fields. In particular, a
	// missing created, exposed or tls must never be reported as false.
	var fields map[string]json.RawMessage
	var id int64
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(&out) != nil || json.Unmarshal(data, &fields) != nil || len(fields) != reflect.TypeFor[T]().NumField() ||
		json.Unmarshal(fields["id"], &id) != nil || id <= 0 {
		return zero, ErrProvisionUnknown
	}
	return out, nil
}
