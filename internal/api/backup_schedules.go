package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/proshik/krill/internal/backup"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/oplock"
)

const schedulePreviewLifetime = 5 * time.Minute

var scheduleRevision = regexp.MustCompile(`^[0-9a-f]{64}$`)

type BackupScheduleRef struct {
	Kind string `json:"kind"`
	ID   int64  `json:"id"`
}

type BackupScheduleView struct {
	BackupScheduleRef
	SourceID      int64  `json:"source_id"`
	DestinationID int64  `json:"destination_id"`
	Project       string `json:"project"`
	Environment   string `json:"environment"`
	Source        string `json:"source"`
	Owner         string `json:"owner"`
	Destination   string `json:"destination"`
	Bucket        string `json:"bucket"`
	Scope         string `json:"scope"`
	Prefix        string `json:"prefix"`
	Schedule      string `json:"schedule"`
	Retention     int32  `json:"retention"`
	Enabled       bool   `json:"enabled"`
	Legacy        bool   `json:"legacy"`
	Revision      string `json:"revision"`
}

type BackupSchedulePreview struct {
	OperationID  string             `json:"operation_id"`
	Confirmation string             `json:"confirmation"`
	ExpiresAt    string             `json:"expires_at"`
	PolicyHash   string             `json:"policy_hash"`
	Action       string             `json:"action"`
	Policy       BackupScheduleView `json:"policy"`
}

type BackupScheduleReceipt struct {
	OperationID string             `json:"operation_id"`
	Action      string             `json:"action"`
	Policy      BackupScheduleView `json:"policy"`
	Changed     bool               `json:"changed"`
	Scheduler   string             `json:"scheduler"`
}

type ScheduleActor struct {
	OrgID int64
	Ref   string
	Grant func(context.Context, pgx.Tx) error
}

type ScheduleParent struct {
	ProjectID, EnvID, AppID, SourceID int64
}

func (p ScheduleParent) matches(project, env, app, source int64) bool {
	return (p.ProjectID == 0 || p.ProjectID == project) && (p.EnvID == 0 || p.EnvID == env) &&
		(p.AppID == 0 || p.AppID == app) && (p.SourceID == 0 || p.SourceID == source)
}

type BackupScheduleService struct {
	tx      deploy.ConfigTx
	fence   func(context.Context) (func(), error)
	reserve func(BackupScheduleRef) (func(), bool)
	reload  func(context.Context, string) error
}

func NewBackupScheduleService(tx deploy.ConfigTx, fence func(context.Context) (func(), error), reserve func(BackupScheduleRef) (func(), bool), reload func(context.Context, string) error) *BackupScheduleService {
	return &BackupScheduleService{tx: tx, fence: fence, reserve: reserve, reload: reload}
}

func (s *Service) SetBackupSchedules(v *BackupScheduleService) { s.backupSchedules = v }

func BackupScheduleAccess(id Identity) error {
	if id.OrgID < 1 || !id.CanOperateLink() {
		return Forbidden("backup_schedule_access_denied")
	}
	return nil
}

func (s *Service) BearerBackupSchedules(id Identity) (*BackupScheduleService, ScheduleActor, error) {
	if err := BackupScheduleAccess(id); err != nil {
		return nil, ScheduleActor{}, err
	}
	actor := ScheduleActor{id.OrgID, "pat:" + strconv.FormatInt(id.TokenID, 10), func(ctx context.Context, tx pgx.Tx) error {
		err := lockRuntimeGrant(ctx, tx, id)
		var public *Error
		if errors.As(err, &public) && public.Code == CodeForbidden {
			return Forbidden("backup_schedule_access_denied")
		}
		return err
	}}
	return s.backupSchedules, actor, nil
}

func scheduleErr(err error) error {
	if err == nil {
		return nil
	}
	var public *Error
	var dbErr *pgconn.PgError
	switch {
	case errors.As(err, &public):
		return public
	case errors.Is(err, pgx.ErrNoRows):
		return NotFound("backup_schedule_not_found")
	case errors.As(err, &dbErr) && (dbErr.Code == "23503" || dbErr.Code == "23505" || dbErr.Code == "40001"):
		return Conflict("backup_schedule_changed")
	case errors.Is(err, deploy.ErrConfigTransactionsUnavailable):
		return Unavailable("backup_schedule_unavailable")
	default:
		return errors.New("backup schedule transaction failed")
	}
}

func (s *BackupScheduleService) transaction(ctx context.Context, f func(pgx.Tx) error) error {
	if s == nil || s.tx == nil {
		return Unavailable("backup_schedule_unavailable")
	}
	return scheduleErr(s.tx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, f))
}

func (s *BackupScheduleService) Authorize(ctx context.Context, actor ScheduleActor) error {
	return s.transaction(ctx, func(tx pgx.Tx) error { return actor.Grant(ctx, tx) })
}

func scheduleHash(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func (v BackupScheduleView) PolicyHash() string {
	return scheduleHash(v)
}

func newScheduleToken() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func scheduleDir(kind, prefix string, suffix any) string {
	return backup.ScheduleDirectory(kind, prefix, fmt.Sprint(suffix))
}

func scheduleView(row db.GetScopedBackupScheduleRow) BackupScheduleView {
	v := BackupScheduleView{
		BackupScheduleRef: BackupScheduleRef{row.Kind, row.ID}, SourceID: row.SourceID, DestinationID: row.DestinationID,
		Project: row.ProjectName, Environment: row.EnvName, Source: row.SourceName, Owner: row.OwnerName, Destination: row.DestinationName,
		Bucket: row.Bucket, Scope: scheduleDir(row.Kind, row.Prefix, row.Suffix), Prefix: row.Prefix,
		Schedule: row.Schedule, Retention: row.Retention, Enabled: row.Enabled, Legacy: row.RequestedPrefix == nil,
	}
	if row.RequestedPrefix != nil {
		v.Prefix = *row.RequestedPrefix
	}
	v.Revision = scheduleHash(struct {
		V                                       BackupScheduleView
		Generation, Project, Environment, Owner int64
		DestinationRevision                     string
	}{v, row.ScheduleGeneration, row.ProjectID, row.EnvID, row.OwnerID, row.DestinationRevision})
	return v
}

func (s *BackupScheduleService) Inspect(ctx context.Context, actor ScheduleActor, ref BackupScheduleRef, parent ScheduleParent) (BackupScheduleView, error) {
	var out BackupScheduleView
	if !ValidBackupKind(ref.Kind) || ref.ID < 1 {
		return out, invalidSchedule()
	}
	if err := s.Authorize(ctx, actor); err != nil {
		return out, err
	}
	err := s.transaction(ctx, func(tx pgx.Tx) error {
		q := db.New(tx)
		row, err := q.GetScopedBackupSchedule(ctx, db.GetScopedBackupScheduleParams{Kind: ref.Kind, ID: ref.ID, OrgID: actor.OrgID})
		if grantErr := actor.Grant(ctx, tx); grantErr != nil {
			return grantErr
		}
		if err != nil {
			return err
		}
		if !parent.matches(row.ProjectID, row.EnvID, row.AppID, row.SourceID) {
			return pgx.ErrNoRows
		}
		out = scheduleView(row)
		return nil
	})
	if err != nil {
		return BackupScheduleView{}, err
	}
	return out, nil
}

type schedulePlan struct {
	Policy          BackupScheduleView
	EffectivePrefix string
	Parent          ScheduleParent
	StorageRevision string
	OwnerID         int64
}

func checkScheduleOverlap(ctx context.Context, q *db.Queries, v BackupScheduleView, replaced BackupScheduleRef) error {
	rows, err := q.BackupScheduleScopes(ctx)
	if err != nil {
		return err
	}
	want := backup.Scope{Bucket: v.Bucket, Dir: v.Scope}
	if backup.HasActiveScheduleOverlap(want) {
		return Conflict("backup_schedule_overlap")
	}
	for _, row := range rows {
		if row.Kind == replaced.Kind && row.ID == replaced.ID {
			continue
		}
		other := backup.Scope{Bucket: row.Bucket, Dir: scheduleDir(row.Kind, row.Prefix, row.Suffix)}
		sameLogicalScope := v.ID == 0 && row.Kind == v.Kind && row.SourceID == v.SourceID && strings.EqualFold(row.Bucket, v.Bucket) &&
			(row.RequestedPrefix != nil && *row.RequestedPrefix == v.Prefix || row.RequestedPrefix == nil && strings.Trim(row.Prefix, "/") == v.Prefix)
		if want.Overlaps(other) || sameLogicalScope {
			return Conflict("backup_schedule_overlap")
		}
	}
	return nil
}

func (s *BackupScheduleService) plan(ctx context.Context, q *db.Queries, actor ScheduleActor, in BackupScheduleInput, parent ScheduleParent, operation string) (schedulePlan, error) {
	var plan schedulePlan
	if in.Action != "create" {
		if in.ID < 1 || !scheduleRevision.MatchString(in.ExpectedRevision) || in.Action == "enabled" && in.Enabled == nil {
			return plan, invalidSchedule()
		}
		r, err := q.GetScopedBackupSchedule(ctx, db.GetScopedBackupScheduleParams{Kind: in.Kind, ID: in.ID, OrgID: actor.OrgID})
		if err != nil {
			return plan, err
		}
		if !parent.matches(r.ProjectID, r.EnvID, r.AppID, r.SourceID) {
			return plan, pgx.ErrNoRows
		}
		v := scheduleView(r)
		if v.Revision != in.ExpectedRevision {
			return plan, Conflict("backup_schedule_changed")
		}
		if in.Action == "enabled" {
			v.Enabled = *in.Enabled
			if v.Enabled {
				if v.Schedule != "" {
					if _, err := backup.CronForPreset("custom", v.Schedule); err != nil {
						return plan, invalidSchedule()
					}
				}
				if v.Kind == BackupBucket && strings.EqualFold(v.Source, v.Bucket) {
					return plan, Conflict("backup_schedule_self_copy")
				}
				if err := checkScheduleOverlap(ctx, q, v, v.BackupScheduleRef); err != nil {
					return plan, err
				}
			}
		}
		return schedulePlan{v, r.Prefix, ScheduleParent{r.ProjectID, r.EnvID, r.AppID, r.SourceID}, r.DestinationRevision, r.OwnerID}, nil
	}
	cron, err := in.schedule()
	if err != nil {
		return plan, err
	}
	dest, err := q.LockBackupScheduleDestination(ctx, db.LockBackupScheduleDestinationParams{ID: in.DestinationID, OrganizationID: actor.OrgID})
	if err != nil {
		return plan, err
	}
	src, err := q.GetBackupScheduleSource(ctx, db.GetBackupScheduleSourceParams{Kind: in.Kind, SourceID: in.SourceID, OrgID: actor.OrgID})
	if err != nil {
		return plan, err
	}
	if !parent.matches(src.ProjectID, src.EnvID, src.AppID, src.SourceID) {
		return plan, pgx.ErrNoRows
	}
	if in.Kind == BackupBucket && strings.EqualFold(src.SourceName, dest.Bucket) {
		return plan, Conflict("backup_schedule_self_copy")
	}
	prefix := ".krill-" + operation
	if *in.Prefix != "" {
		prefix = *in.Prefix + "/" + prefix
	}
	v := BackupScheduleView{
		BackupScheduleRef: BackupScheduleRef{Kind: in.Kind}, SourceID: src.SourceID, DestinationID: dest.ID,
		Project: src.ProjectName, Environment: src.EnvName, Source: src.SourceName, Owner: src.OwnerName, Destination: dest.Name,
		Bucket: dest.Bucket, Scope: scheduleDir(in.Kind, prefix, src.Suffix), Prefix: *in.Prefix,
		Schedule: cron, Retention: in.Retention, Enabled: true,
	}
	if len(v.Scope) > 940 {
		return plan, invalidSchedule()
	}
	if err := checkScheduleOverlap(ctx, q, v, BackupScheduleRef{}); err != nil {
		return plan, err
	}
	plan = schedulePlan{v, prefix, ScheduleParent{src.ProjectID, src.EnvID, src.AppID, src.SourceID}, dest.Revision, src.OwnerID}
	plan.Policy.Revision = scheduleHash(plan)
	return plan, nil
}

func (s *BackupScheduleService) Preview(ctx context.Context, actor ScheduleActor, in BackupScheduleInput, parent ScheduleParent) (BackupSchedulePreview, error) {
	var out BackupSchedulePreview
	if !ValidBackupKind(in.Kind) || in.Action != "create" && in.Action != "enabled" && in.Action != "delete" {
		return out, invalidSchedule()
	}
	if err := s.Authorize(ctx, actor); err != nil {
		return out, err
	}
	if s.fence == nil {
		return out, Unavailable("backup_schedule_unavailable")
	}
	release, err := s.fence(ctx)
	if err != nil {
		return out, scheduleErr(err)
	}
	defer release()
	if err := oplock.Acquire(ctx, backup.ScheduleScopeLock); err != nil {
		return out, scheduleErr(err)
	}
	defer oplock.Release(backup.ScheduleScopeLock)
	op, proof := newScheduleToken(), newScheduleToken()
	var expires time.Time
	err = s.transaction(ctx, func(tx pgx.Tx) error {
		q := db.New(tx)
		if err := q.LockBackupSchedulePolicy(ctx); err != nil {
			return err
		}
		source, destination := in.SourceID, in.DestinationID
		var targetErr error
		if in.Action != "create" {
			row, err := q.GetScopedBackupSchedule(ctx, db.GetScopedBackupScheduleParams{Kind: in.Kind, ID: in.ID, OrgID: actor.OrgID})
			source, destination, targetErr = row.SourceID, row.DestinationID, err
		}
		if targetErr == nil && destination > 0 {
			_, targetErr = q.LockBackupScheduleDestination(ctx, db.LockBackupScheduleDestinationParams{ID: destination, OrganizationID: actor.OrgID})
		}
		if targetErr == nil && source > 0 {
			targetErr = lockScheduleSource(ctx, tx, actor.OrgID, in.Kind, source)
		}
		if err := actor.Grant(ctx, tx); err != nil {
			return err
		}
		if targetErr != nil {
			return targetErr
		}
		plan, err := s.plan(ctx, q, actor, in, parent, op)
		if err != nil {
			return err
		}
		expires = time.Now().UTC().Add(schedulePreviewLifetime)
		blob, err := json.Marshal(plan)
		if err != nil {
			return err
		}
		if err := q.ClearExpiredBackupSchedulePreviews(ctx); err != nil {
			return err
		}
		if err := q.SaveBackupSchedulePreview(ctx, db.SaveBackupSchedulePreviewParams{ID: op, OrgID: actor.OrgID, Actor: actor.Ref, Proof: scheduleHash(proof), Action: in.Action, Kind: in.Kind, SourceID: plan.Policy.SourceID, DestinationID: plan.Policy.DestinationID, Prefix: plan.Policy.Prefix, Plan: blob, ExpiresAt: expires}); err != nil {
			return err
		}
		out = BackupSchedulePreview{op, proof, expires.Format(time.RFC3339Nano), plan.Policy.PolicyHash(), in.Action, plan.Policy}
		return actor.Grant(ctx, tx)
	})
	if err != nil {
		return BackupSchedulePreview{}, err
	}
	return out, nil
}
