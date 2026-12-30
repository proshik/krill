package client

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const stateBackupPath = "/api/v1/state-backup"

type StateBackupOverview struct {
	Ready             bool                 `json:"ready"`
	Enabled           bool                 `json:"enabled"`
	Busy              bool                 `json:"busy"`
	Revision          string               `json:"revision"`
	Schedule          string               `json:"schedule"`
	NextRunAt         *time.Time           `json:"next_run_at"`
	Retention         int                  `json:"retention"`
	PreUpdateSnapshot string               `json:"pre_update_snapshot"`
	LastSuccess       *StateBackupRunView  `json:"last_success"`
	RecentRuns        []StateBackupRunView `json:"recent_runs"`
}

type StateBackupResult struct {
	ID         string     `json:"id"`
	Status     string     `json:"status"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

func (c *Client) StateBackupOverview(ctx context.Context) (StateBackupOverview, error) {
	var out StateBackupOverview
	err := c.do(ctx, http.MethodGet, stateBackupPath, nil, &out)
	return out, stateBackupRequestError(err)
}

func (c *Client) RunStateBackup(ctx context.Context, id string) (StateBackupResult, error) {
	return c.stateBackupOperation(ctx, http.MethodPost, stateBackupPath+"/runs", id, map[string]string{"id": id})
}

func (c *Client) StateBackupStatus(ctx context.Context, id string) (StateBackupResult, error) {
	return c.stateBackupOperation(ctx, http.MethodGet, stateBackupPath+"/runs/"+url.PathEscape(id), id, nil)
}

func (c *Client) stateBackupOperation(ctx context.Context, method, path, id string, in any) (StateBackupResult, error) {
	var out StateBackupResult
	if err := c.do(ctx, method, path, in, &out); err != nil {
		return StateBackupResult{}, stateBackupRequestError(err)
	}
	if out.ID != strings.ToLower(id) || out.StartedAt.IsZero() {
		return StateBackupResult{}, errors.New("the server did not identify this state backup run")
	}
	switch out.Status {
	case "running", "stored", "failed", "unknown":
		return out, nil
	}
	return StateBackupResult{}, errors.New("the server returned an unrecognized state backup status")
}

func stateBackupRequestError(err error) error {
	if err == nil {
		return nil
	}
	var ae *APIError
	if errors.As(err, &ae) {
		return &APIError{
			Code: "http_" + strconv.Itoa(ae.HTTPStatus), Message: http.StatusText(ae.HTTPStatus),
			HTTPStatus: ae.HTTPStatus, RetryAfter: ae.RetryAfter,
		}
	}
	return errors.New("could not read a state backup response")
}
