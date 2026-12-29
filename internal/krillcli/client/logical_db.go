package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

type DatabaseConsumer struct {
	AppID int64  `json:"app_id"`
	App   string `json:"app"`
	Var   string `json:"var"`
}

type LogicalDatabase struct {
	ID        int64              `json:"id"`
	Name      string             `json:"name"`
	ServerID  int64              `json:"server_id"`
	Server    string             `json:"server"`
	Consumers []DatabaseConsumer `json:"consumers"`
}

type DBLink struct {
	LinkID   int64  `json:"link_id"`
	Var      string `json:"var"`
	Field    string `json:"field"`
	Scheme   string `json:"scheme"`
	Kind     string `json:"kind"`
	TargetID int64  `json:"target_id"`
	Target   string `json:"target"`
	ServerID int64  `json:"server_id"`
	Server   string `json:"server"`
}

type DatabaseStats struct {
	Max           int `json:"max_connections"`
	Total         int `json:"total_connections"`
	Database      int `json:"database_connections"`
	Role          int `json:"role_connections"`
	IdleInTx      int `json:"idle_in_transaction"`
	OldestIdleTxS int `json:"oldest_idle_seconds"`
	AdvisoryLocks int `json:"advisory_locks"`
}

type Unlinked struct {
	AppID  int64 `json:"app_id"`
	LinkID int64 `json:"link_id"`
}

func databaseReadPath(env, suffix string) (string, error) {
	project, name, ok := strings.Cut(env, "/")
	if !ok || project == "" || name == "" || strings.Contains(name, "/") || !utf8.ValidString(env) || strings.ContainsRune(env, 0) {
		return "", &UsageError{Err: errors.New("expected project/environment")}
	}
	escaped, _ := escapeAppRef(env)
	return "/api/v1/environments/" + escaped + "/" + suffix, nil
}

func (c *Client) ListDatabases(ctx context.Context, env string) ([]LogicalDatabase, error) {
	path, err := databaseReadPath(env, "databases")
	if err != nil {
		return nil, err
	}
	return databaseRequest[[]LogicalDatabase](ctx, c, path, nil)
}

func (c *Client) GetDatabase(ctx context.Context, env string, id int64) (LogicalDatabase, error) {
	path, err := databaseReadPath(env, "databases/"+strconv.FormatInt(id, 10))
	if err != nil {
		return LogicalDatabase{}, err
	}
	return databaseRequest[LogicalDatabase](ctx, c, path, nil)
}

func (c *Client) DatabaseStats(ctx context.Context, env string, id int64) (DatabaseStats, error) {
	path, err := databaseReadPath(env, "databases/"+strconv.FormatInt(id, 10)+"/stats")
	if err != nil {
		return DatabaseStats{}, err
	}
	return databaseRequest[DatabaseStats](ctx, c, path, nil)
}

func (c *Client) ListDBLinks(ctx context.Context, ref string) ([]DBLink, error) {
	path, err := c.appPath(ctx, ref, "db-links")
	if err != nil {
		return nil, err
	}
	return databaseRequest[[]DBLink](ctx, c, path, nil)
}

func (c *Client) UnlinkDatabase(ctx context.Context, ref string, raw []byte) (Unlinked, error) {
	if len(raw) > RuntimeBodyLimit || !utf8.Valid(raw) || !json.Valid(raw) {
		return Unlinked{}, &UsageError{Err: errors.New("expected unlink JSON on stdin (64 KiB maximum)")}
	}
	path, err := c.appPath(ctx, ref, "unlink-database")
	if err != nil {
		return Unlinked{}, err
	}
	out, err := databaseRequest[Unlinked](ctx, c, path, raw)
	if err != nil {
		return Unlinked{}, err
	}
	var expected Unlinked
	appID, parseErr := strconv.ParseInt(ref, 10, 64)
	if json.Unmarshal(raw, &expected) != nil || out.LinkID <= 0 || out.AppID <= 0 || out.LinkID != expected.LinkID || parseErr == nil && out.AppID != appID {
		return Unlinked{}, errUnlinkUnknown
	}
	return out, nil
}

var errUnlinkUnknown = errors.New("unlink outcome unknown; inspect db-links before taking further action")

func databaseRequest[T any](ctx context.Context, c *Client, path string, raw []byte) (T, error) {
	var zero, out T
	var body io.Reader
	method := http.MethodGet
	failure := errors.New("database response unavailable or incomplete")
	if raw != nil {
		method = http.MethodPost
		body = bytes.NewReader(raw)
		failure = errUnlinkUnknown
	}
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return zero, failure
	}
	if raw != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.hc.Do(req)
	if err != nil {
		return zero, failure
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		e := settingsError(res, "database")
		if ae, ok := errors.AsType[*APIError](e); ok {
			ae.Message = fmt.Sprintf("HTTP %d: database request refused (%s)", ae.HTTPStatus, ae.Code)
		}
		if raw != nil && (res.StatusCode < 400 || res.StatusCode >= 500) {
			return zero, fmt.Errorf("%w: %w", e, errUnlinkUnknown)
		}
		return zero, e
	}
	const limit = 4 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(data) > limit || !json.Valid(data) || bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return zero, failure
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(&out) != nil {
		return zero, failure
	}
	switch v := any(out).(type) {
	case Unlinked:
		if !receiptObject(data, false) {
			return zero, failure
		}
	case DatabaseStats:
		var keys map[string]json.RawMessage
		if !receiptObject(data, false) || json.Unmarshal(data, &keys) != nil || len(keys) != 7 || v.Max <= 0 {
			return zero, failure
		}
	}
	return out, nil
}
