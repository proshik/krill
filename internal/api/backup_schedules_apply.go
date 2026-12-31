package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/proshik/krill/internal/backup"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/oplock"
)

func scheduleTable(kind string) (table, source string) {
	switch kind {
	case BackupDatabase:
		return "backups", "logical_database_id"
	case BackupVolume:
		return "volume_backups", "app_volume_id"
	case BackupBucket:
		return "bucket_backups", "bucket_id"
	}
	return "", ""
}

func putSchedule(ctx context.Context, tx pgx.Tx, action string, plan schedulePlan) (int64, bool, error) {
	v := plan.Policy
	table, source := scheduleTable(v.Kind)
	switch action {
	case "create":
		var id int64
		err := tx.QueryRow(ctx, `INSERT INTO `+table+` (`+source+`,destination_id,schedule,prefix,requested_prefix,retention,enabled,schedule_generation)
		 VALUES ($1,$2,$3,$4,$5,$6,true,1) RETURNING id`, v.SourceID, v.DestinationID, v.Schedule, plan.EffectivePrefix, v.Prefix, v.Retention).Scan(&id)
		return id, true, err
	case "enabled":
		tag, err := tx.Exec(ctx, `UPDATE `+table+` SET enabled=$2,schedule_generation=schedule_generation+1 WHERE id=$1 AND enabled<>$2`, v.ID, v.Enabled)
		return v.ID, tag.RowsAffected() == 1, err
	case "delete":
		tag, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE id=$1`, v.ID)
		if err == nil && tag.RowsAffected() != 1 {
			err = pgx.ErrNoRows
		}
		return v.ID, true, err
	}
	return 0, false, invalidSchedule()
}

func (s *BackupScheduleService) Apply(ctx context.Context, actor ScheduleActor, action string, ref BackupScheduleRef, input BackupScheduleApply, parent ScheduleParent) (BackupScheduleReceipt, error) {
	var out BackupScheduleReceipt
	if !scheduleToken.MatchString(input.OperationID) || !scheduleToken.MatchString(input.Confirmation) ||
		action == "delete" && (ref.ID < 1 || ref.ID != input.ConfirmID) ||
		action != "create" && (!ValidBackupKind(ref.Kind) || ref.ID < 1 || action != "enabled" && action != "delete") {
		return out, Conflict("backup_schedule_confirmation_required")
	}
	if err := s.Authorize(ctx, actor); err != nil {
		return out, err
	}
	if s.fence == nil || s.reserve == nil {
		return out, Unavailable("backup_schedule_unavailable")
	}
	replayOnly := false
	if ref.ID != 0 {
		if _, err := s.Inspect(ctx, actor, ref, parent); err != nil {
			public, ok := errors.AsType[*Error](err)
			if action != "delete" || !ok || public.Code != CodeNotFound {
				return out, err
			}
			replayOnly = true
		} else {
			release, ok := s.reserve(ref)
			if !ok {
				return out, Conflict("backup_schedule_busy")
			}
			defer release()
		}
	}
	release, err := s.fence(ctx)
	if err != nil {
		return out, scheduleErr(err)
	}
	defer release()
	if err := oplock.Acquire(ctx, backup.ScheduleScopeLock); err != nil {
		return out, scheduleErr(err)
	}
	var installed bool
	err = s.transaction(ctx, func(tx pgx.Tx) error {
		q := db.New(tx)
		if err := q.LockBackupSchedulePolicy(ctx); err != nil {
			return err
		}
		p, err := q.LockBackupSchedulePreview(ctx, db.LockBackupSchedulePreviewParams{ID: input.OperationID, OrgID: actor.OrgID, Actor: actor.Ref})
		if !replayOnly && err == nil && len(p.Receipt) == 0 && p.Action == action && time.Now().Before(p.ExpiresAt) && subtle.ConstantTimeCompare([]byte(p.Proof), []byte(scheduleHash(input.Confirmation))) == 1 {
			_, err = q.LockBackupScheduleDestination(ctx, db.LockBackupScheduleDestinationParams{ID: p.DestinationID, OrganizationID: actor.OrgID})
			if err == nil {
				err = lockScheduleSource(ctx, tx, actor.OrgID, p.Kind, p.SourceID)
			}
		}
		if grantErr := actor.Grant(ctx, tx); grantErr != nil {
			return grantErr
		}
		if replayOnly && (errors.Is(err, pgx.ErrNoRows) || err == nil && len(p.Receipt) == 0) {
			return pgx.ErrNoRows
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return Conflict("backup_schedule_confirmation_required")
		}
		if err != nil {
			return err
		}
		if p.Action != action || !time.Now().Before(p.ExpiresAt) || subtle.ConstantTimeCompare([]byte(p.Proof), []byte(scheduleHash(input.Confirmation))) != 1 {
			return Conflict("backup_schedule_confirmation_required")
		}
		var plan schedulePlan
		if err := json.Unmarshal(p.Plan, &plan); err != nil {
			return err
		}
		v := plan.Policy
		if v.PolicyHash() != input.PolicyHash {
			return Conflict("backup_schedule_confirmation_required")
		}
		chain := plan.Parent
		if (ref.Kind != "" && ref.Kind != v.Kind) || ref.ID != v.ID || !parent.matches(chain.ProjectID, chain.EnvID, chain.AppID, chain.SourceID) {
			return pgx.ErrNoRows
		}
		if len(p.Receipt) != 0 {
			if err := json.Unmarshal(p.Receipt, &out); err != nil {
				return err
			}
			if action != "delete" {
				current, err := q.GetScopedBackupSchedule(ctx, db.GetScopedBackupScheduleParams{Kind: out.Policy.Kind, ID: out.Policy.ID, OrgID: actor.OrgID})
				if err != nil {
					return err
				}
				if scheduleView(current).Revision != out.Policy.Revision {
					return Conflict("backup_schedule_changed")
				}
			}
			return actor.Grant(ctx, tx)
		}
		freshInput := BackupScheduleInput{Action: action, Kind: v.Kind, ID: v.ID, Enabled: &v.Enabled, ExpectedRevision: v.Revision}
		if action == "create" {
			freshInput.SourceID, freshInput.DestinationID, freshInput.Prefix, freshInput.Retention = v.SourceID, v.DestinationID, &v.Prefix, v.Retention
			freshInput.Cron = &v.Schedule
			if v.Schedule == "" {
				off := "off"
				freshInput.Preset, freshInput.Cron = &off, nil
			}
		}
		fresh, err := s.plan(ctx, q, actor, freshInput, chain, p.ID)
		if err != nil {
			return err
		}
		if fresh != plan {
			return Conflict("backup_schedule_changed")
		}
		if err := actor.Grant(ctx, tx); err != nil {
			return err
		}
		id, changed, err := putSchedule(ctx, tx, action, plan)
		if err != nil {
			return err
		}
		if action == "delete" {
			if err := q.InvalidateBackupSchedulePreviews(ctx, db.InvalidateBackupSchedulePreviewsParams{OrgID: actor.OrgID, Kind: v.Kind, SourceID: v.SourceID, Prefix: v.Prefix}); err != nil {
				return err
			}
		} else {
			r, err := q.GetScopedBackupSchedule(ctx, db.GetScopedBackupScheduleParams{Kind: v.Kind, ID: id, OrgID: actor.OrgID})
			if err != nil {
				return err
			}
			v = scheduleView(r)
		}
		state := "not_required"
		if changed && v.Schedule != "" {
			state = "pending"
			installed = true
		}
		out = BackupScheduleReceipt{p.ID, action, v, changed, state}
		blob, err := json.Marshal(out)
		if err != nil {
			return err
		}
		if err := q.FinishBackupSchedulePreview(ctx, db.FinishBackupSchedulePreviewParams{ID: p.ID, Receipt: blob}); err != nil {
			return err
		}
		if !time.Now().Before(p.ExpiresAt) {
			return Conflict("backup_schedule_confirmation_required")
		}
		return actor.Grant(ctx, tx)
	})
	if err != nil {
		oplock.Release(backup.ScheduleScopeLock)
		return BackupScheduleReceipt{}, err
	}
	defer oplock.Release(backup.ScheduleScopeLock)
	if installed && s.reload != nil {
		reloadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		reloadErr := s.reload(reloadCtx, out.Policy.Kind)
		grantCtx, cancelGrant := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancelGrant()
		if err := s.transaction(grantCtx, func(tx pgx.Tx) error {
			q := db.New(tx)
			if reloadErr == nil && action != "delete" {
				v := out.Policy
				row, err := q.GetScopedBackupSchedule(grantCtx, db.GetScopedBackupScheduleParams{Kind: v.Kind, ID: v.ID, OrgID: actor.OrgID})
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				if err == nil && scheduleView(row).Revision == v.Revision {
					out.Scheduler = "applied"
				}
			} else if reloadErr == nil {
				out.Scheduler = "applied"
			}
			if err := actor.Grant(grantCtx, tx); err != nil {
				return err
			}
			if out.Scheduler != "applied" {
				return nil
			}
			blob, err := json.Marshal(out)
			if err != nil {
				return err
			}
			return q.FinishBackupSchedulePreview(grantCtx, db.FinishBackupSchedulePreviewParams{ID: out.OperationID, Receipt: blob})
		}); err != nil {
			return BackupScheduleReceipt{}, err
		}
	}
	return out, nil
}

func (s *BackupScheduleService) ReadReceipt(ctx context.Context, actor ScheduleActor, id string) (BackupScheduleReceipt, error) {
	var out BackupScheduleReceipt
	if !scheduleToken.MatchString(id) {
		return out, invalidSchedule()
	}
	if err := s.Authorize(ctx, actor); err != nil {
		return out, err
	}
	err := s.transaction(ctx, func(tx pgx.Tx) error {
		p, err := db.New(tx).ReadBackupSchedulePreview(ctx, db.ReadBackupSchedulePreviewParams{ID: id, OrgID: actor.OrgID, Actor: actor.Ref})
		if grantErr := actor.Grant(ctx, tx); grantErr != nil {
			return grantErr
		}
		if err != nil {
			return err
		}
		if len(p.Receipt) == 0 || time.Since(p.ExpiresAt) > 24*time.Hour {
			return pgx.ErrNoRows
		}
		if err := json.Unmarshal(p.Receipt, &out); err != nil {
			return err
		}
		return actor.Grant(ctx, tx)
	})
	if err != nil {
		return BackupScheduleReceipt{}, err
	}
	return out, nil
}
