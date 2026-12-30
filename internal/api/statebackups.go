package api

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/statebackup"
)

// StateBackups is instance-wide and deliberately separate from resource backups.
type StateBackups struct {
	Service *statebackup.Service
}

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

type StateBackupInput struct {
	ID string `json:"id" jsonschema:"Caller-generated UUID; reuse the same ID to retry or check this run"`
}

type StateBackupResult struct {
	ID         string     `json:"id"`
	Status     string     `json:"status"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

func (s StateBackups) authorize(id Identity) error {
	if !id.CanOperateLink() {
		return Forbidden("state backups require an operator token and live instance and organization admin rights")
	}
	if s.Service == nil {
		return NotFound("state backups are unavailable on this instance")
	}
	return nil
}

func (s StateBackups) Overview(ctx context.Context, id Identity) (StateBackupOverview, error) {
	if err := s.authorize(id); err != nil {
		return StateBackupOverview{}, err
	}
	view, err := s.Service.View(ctx)
	if err != nil {
		return StateBackupOverview{}, err
	}
	return s.backupOverview(ctx, view)
}

func (s StateBackups) Status(ctx context.Context, id Identity, in StateBackupInput) (StateBackupResult, error) {
	if err := s.authorize(id); err != nil {
		return StateBackupResult{}, err
	}
	uuid, err := stateBackupUUID(in.ID)
	if err != nil {
		return StateBackupResult{}, err
	}
	op, err := s.Service.Operation(ctx, uuid)
	if errors.Is(err, pgx.ErrNoRows) {
		return StateBackupResult{}, NotFound("no state backup operation with that ID")
	}
	if err != nil {
		return StateBackupResult{}, err
	}
	return stateBackupResult(op), nil
}

func (s StateBackups) Start(ctx context.Context, id Identity, in StateBackupInput) (StateBackupResult, bool, error) {
	if err := s.authorize(id); err != nil {
		return StateBackupResult{}, false, err
	}
	uuid, err := stateBackupUUID(in.ID)
	if err != nil {
		return StateBackupResult{}, false, err
	}
	op, accepted, err := s.Service.StartOperation(ctx, uuid)
	switch {
	case err == nil:
		return stateBackupResult(op), accepted, nil
	case errors.Is(err, statebackup.ErrStateBackupRunning):
		err = Conflict("a state backup already holds the run slot")
	case errors.Is(err, statebackup.ErrUpdateInProgress):
		err = Conflict("a Krill update is in progress")
	case errors.Is(err, statebackup.ErrNotConfigured):
		err = Conflict("state backup storage and recipient must first be configured")
	}
	return StateBackupResult{}, false, err
}

func stateBackupUUID(raw string) (pgtype.UUID, error) {
	var id pgtype.UUID
	if len(raw) != 36 || id.Scan(raw) != nil || id.Bytes == [16]byte{} || id.String() != strings.ToLower(raw) {
		return pgtype.UUID{}, Invalid("id must be a nonzero UUID in hyphenated form")
	}
	return id, nil
}

func stateBackupResult(op db.StateBackupOperation) StateBackupResult {
	out := StateBackupResult{ID: op.ID.String(), Status: op.Status, StartedAt: op.StartedAt.UTC()}
	if op.FinishedAt.Valid {
		finished := op.FinishedAt.Time.UTC()
		out.FinishedAt = &finished
	}
	return out
}
