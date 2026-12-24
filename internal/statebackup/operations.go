package statebackup

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/proshik/krill/internal/database/gen"
)

const (
	operationDBTimeout = 10 * time.Second
	operationPending   = "pending"
	operationUnknown   = "unknown"
)

// StartOperation admits an API backup at most once for id, even across a restart.
func (s *Service) StartOperation(ctx context.Context, id pgtype.UUID) (db.StateBackupOperation, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, operationDBTimeout)
	defer cancel()
	// A concurrent retry must see the reservation, not race with the first
	// caller between claiming the slot and committing the operation.
	s.opStartMu.Lock()
	defer s.opStartMu.Unlock()
	op, err := s.Operation(ctx, id)
	if !errors.Is(err, pgx.ErrNoRows) {
		return op, false, err
	}
	release, err := s.claimRun()
	if err != nil {
		return db.StateBackupOperation{}, false, err
	}
	releaseOnReturn := true
	defer func() {
		if releaseOnReturn {
			release()
		}
	}()
	ready, err := s.configured(ctx, TriggerManual)
	if err != nil {
		return db.StateBackupOperation{}, false, err
	}
	if !ready {
		return db.StateBackupOperation{}, false, ErrNotConfigured
	}
	s.mu.Lock()
	s.activeOperation = id
	s.mu.Unlock()
	op, err = s.store.ReserveStateBackupOperation(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		// Another process committed this ID between the lookup and insert.
		// This service did not start it and must not report it as active here.
		release()
		releaseOnReturn = false
		op, err = s.Operation(ctx, id)
		return op, false, err
	}
	if err != nil {
		return db.StateBackupOperation{}, false, err
	}
	releaseOnReturn = false
	go func() {
		defer release()
		runCtx, cancel := context.WithTimeout(context.Background(), RunTimeout)
		defer cancel()
		status := "stored"
		if err := s.run(runCtx, TriggerManual, "", ""); err != nil {
			status = "failed"
			if errors.Is(err, errUnverified) {
				status = operationUnknown
			}
		}
		resultCtx, done := context.WithTimeout(context.Background(), operationDBTimeout)
		defer done()
		if err := s.store.FinishStateBackupOperation(resultCtx, db.FinishStateBackupOperationParams{ID: id, Status: status}); err != nil {
			slog.Error("state backup: could not record the operation outcome", "id", id.String())
		}
	}()
	op.Status = "running"
	return op, true, nil
}

func (s *Service) Operation(ctx context.Context, id pgtype.UUID) (db.StateBackupOperation, error) {
	ctx, cancel := context.WithTimeout(ctx, operationDBTimeout)
	defer cancel()
	op, err := s.store.GetStateBackupOperation(ctx, id)
	if err != nil || op.Status != operationPending {
		return op, err
	}
	s.mu.Lock()
	active := s.activeOperation == id
	s.mu.Unlock()
	if active {
		op.Status = "running"
		return op, nil
	}
	// Finishing writes the outcome before releasing the slot. Re-read so a
	// completion between the first read and the slot check isn't lost.
	op, err = s.store.GetStateBackupOperation(ctx, id)
	if err == nil && op.Status == operationPending {
		op.Status = operationUnknown
	}
	return op, err
}
