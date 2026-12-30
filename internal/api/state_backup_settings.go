package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/statebackup"
)

const StateBackupBodyLimit = 16 << 10

type StateBackupRunView struct {
	Trigger    string    `json:"trigger"`
	Status     string    `json:"status"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	SizeBytes  *int64    `json:"size_bytes,omitempty"`
	Error      string    `json:"error,omitempty"`
	Warning    string    `json:"warning,omitempty"`
}

func backupRunView(r statebackup.Run) StateBackupRunView {
	out := StateBackupRunView{Trigger: string(r.Trigger), StartedAt: r.StartedAt.UTC(), FinishedAt: r.FinishedAt.UTC()}
	switch {
	case r.Status == "ok":
		out.Status, out.SizeBytes = "stored", &r.SizeBytes
		if r.Error != "" {
			out.Warning = "retention_incomplete"
		}
	case r.OutcomeUnknown():
		out.Status, out.Error = "unknown", "backup_unverified"
	default:
		out.Status, out.Error = "failed", "backup_failed"
	}
	return out
}

func (s StateBackups) backupOverview(ctx context.Context, v statebackup.Settings) (StateBackupOverview, error) {
	out := StateBackupOverview{Ready: v.Ready(), Enabled: v.Enabled, Busy: s.Service.InFlight() != 0, Revision: s.Service.Revision(v),
		Schedule: "off", Retention: v.Retention, PreUpdateSnapshot: "skipped_unconfigured", RecentRuns: []StateBackupRunView{}}
	if v.Ready() {
		out.PreUpdateSnapshot = "skipped_paused"
	}
	if v.Configured() {
		out.PreUpdateSnapshot = "required_if_install"
	}
	if v.Schedule != "" {
		out.Schedule = "invalid"
		if next, ok := statebackup.NextRun(v.Schedule, time.Now()); ok {
			out.Schedule = v.Schedule
			if v.Configured() {
				next = next.UTC()
				out.NextRunAt = &next
			}
		}
	}
	last, ok, err := s.Service.LastSuccess(ctx)
	if err != nil {
		return StateBackupOverview{}, err
	}
	if ok {
		projected := backupRunView(last)
		out.LastSuccess = &projected
	}
	runs, err := s.Service.Runs(ctx, 10)
	if err != nil {
		return StateBackupOverview{}, err
	}
	for _, run := range runs {
		out.RecentRuns = append(out.RecentRuns, backupRunView(run))
	}
	return out, nil
}

type StateBackupSettingsInput struct {
	Kind             string              `json:"kind"`
	ExpectedRevision string              `json:"expected_revision"`
	Schedule         *string             `json:"schedule,omitempty"`
	Retention        *int                `json:"retention,omitempty"`
	Target           *statebackup.Target `json:"target,omitempty"`
}

type StateBackupEnabledInput struct {
	ExpectedRevision    string `json:"expected_revision"`
	Enabled             *bool  `json:"enabled"`
	ConfirmSkipSnapshot bool   `json:"confirm_skip_snapshot,omitempty"`
}

type StateBackupTargetInput struct {
	ExpectedRevision string             `json:"expected_revision"`
	Confirmation     string             `json:"confirmation"`
	Target           statebackup.Target `json:"target"`
	AccessKey        string             `json:"access_key"`
	SecretKey        string             `json:"secret_key"`
}

type StateBackupSettingsResult struct {
	Status  string                     `json:"status"`
	Preview *statebackup.TargetPreview `json:"preview,omitempty"`
}

func decodeBackupTarget(raw json.RawMessage, v *statebackup.Target) bool {
	if len(raw) == 0 {
		return false
	}
	fields := map[string]any{"endpoint": &v.Endpoint, "bucket": &v.Bucket, "region": &v.Region, "prefix": &v.Prefix,
		"recipient": &v.Recipient, "schedule": &v.Schedule, "retention": &v.Retention}
	return exactObject(raw, fields) && len(fields) == 0
}

func DecodeStateBackupSettings(raw []byte) (StateBackupSettingsInput, error) {
	var in StateBackupSettingsInput
	var target json.RawMessage
	fields := map[string]any{"kind": &in.Kind, "expected_revision": &in.ExpectedRevision, "target": &target, "schedule": &in.Schedule, "retention": &in.Retention}
	if len(raw) > StateBackupBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, fields) {
		return in, Invalid("invalid state backup settings request")
	}
	if len(target) != 0 {
		in.Target = new(statebackup.Target)
		if !decodeBackupTarget(target, in.Target) {
			return in, Invalid("invalid state backup target")
		}
	}
	return in, nil
}

func DecodeStateBackupEnabled(raw []byte) (StateBackupEnabledInput, error) {
	var in StateBackupEnabledInput
	if len(raw) > StateBackupBodyLimit || !exactObject(raw, map[string]any{"expected_revision": &in.ExpectedRevision, "enabled": &in.Enabled, "confirm_skip_snapshot": &in.ConfirmSkipSnapshot}) {
		return in, Invalid("invalid state backup pause request")
	}
	return in, nil
}

func DecodeStateBackupTarget(raw []byte) (StateBackupTargetInput, error) {
	var in StateBackupTargetInput
	var target json.RawMessage
	if len(raw) > StateBackupBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, map[string]any{"expected_revision": &in.ExpectedRevision,
		"confirmation": &in.Confirmation, "target": &target, "access_key": &in.AccessKey, "secret_key": &in.SecretKey}) || !decodeBackupTarget(target, &in.Target) {
		return StateBackupTargetInput{}, Invalid("invalid protected state backup request")
	}
	return in, nil
}

func (s StateBackups) AuthorizeSettings(id Identity) error { return s.authorize(id) }

func settingsActor(id Identity) string {
	return fmt.Sprintf("api:%d:%d:%d", id.TokenID, id.UserID, id.OrgID)
}

type StateBackupWrites struct {
	StateBackups
	stock *Service
}

func (s StateBackups) Writes(stock *Service) StateBackupWrites {
	return StateBackupWrites{StateBackups: s, stock: stock}
}

func (s StateBackupWrites) grant(ctx context.Context, id Identity, write func(statebackup.Store) error) error {
	check := func(tx pgx.Tx) error {
		err := lockRuntimeGrant(ctx, tx, id)
		var denied *Error
		if errors.As(err, &denied) && denied.Code == CodeForbidden {
			return Forbidden("state backup access no longer valid")
		}
		return err
	}
	err := s.stock.envTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if write != nil {
			// Wait for the settings row before taking grant locks, so a revocation can win that wait.
			if _, err := tx.Exec(ctx, `SELECT id FROM state_backup_settings WHERE id=1 FOR NO KEY UPDATE`); err != nil {
				return err
			}
		}
		if err := check(tx); err != nil || write == nil {
			return err
		}
		if err := write(statebackup.NewDBStore(s.stock.q.WithTx(tx))); err != nil {
			return err
		}
		return check(tx)
	})
	if errors.Is(err, deploy.ErrConfigTransactionsUnavailable) {
		return Unavailable("state backup settings unavailable")
	}
	return err
}

func (s StateBackupWrites) mutate(ctx context.Context, id Identity, apply func(context.Context, statebackup.SettingsWriter) error) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	release, err := s.stock.LockResourceWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	guard := func(ctx context.Context, write func(statebackup.Store) error) error { return s.grant(ctx, id, write) }
	if err := guard(ctx, nil); err != nil {
		return err
	}
	return apply(ctx, s.Service.SettingsWriter(guard))
}

func (s StateBackupWrites) Settings(ctx context.Context, id Identity, in StateBackupSettingsInput, protected bool) (StateBackupSettingsResult, error) {
	if err := s.authorize(id); err != nil {
		return StateBackupSettingsResult{}, err
	}
	var err error
	switch {
	case in.Kind == "preview" && in.Target != nil && in.Schedule == nil && in.Retention == nil:
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := s.grant(ctx, id, nil); err != nil {
			return StateBackupSettingsResult{}, err
		}
		p, err := s.Service.PreviewTarget(ctx, settingsActor(id), in.ExpectedRevision, *in.Target, protected)
		if err != nil {
			return StateBackupSettingsResult{}, backupSettingsError(err)
		}
		return StateBackupSettingsResult{Status: "preview", Preview: &p}, nil
	case in.Kind == "policy" && in.Target == nil && in.Schedule != nil && in.Retention != nil:
		err = s.mutate(ctx, id, func(ctx context.Context, w statebackup.SettingsWriter) error {
			return w.SetPolicy(ctx, in.ExpectedRevision, *in.Schedule, *in.Retention)
		})
	case in.Kind == "apply" && in.Target == nil && in.Schedule == nil && in.Retention == nil:
		err = statebackup.ErrProtectedInput
	default:
		return StateBackupSettingsResult{}, Invalid("invalid state backup settings request")
	}
	return backupWriteResult(err)
}

func (s StateBackupWrites) Enabled(ctx context.Context, id Identity, in StateBackupEnabledInput) (StateBackupSettingsResult, error) {
	if err := s.authorize(id); err != nil {
		return StateBackupSettingsResult{}, err
	}
	if in.Enabled == nil {
		return StateBackupSettingsResult{}, Invalid("desired enabled state is required")
	}
	return backupWriteResult(s.mutate(ctx, id, func(ctx context.Context, w statebackup.SettingsWriter) error {
		return w.ChangeEnabled(ctx, in.ExpectedRevision, *in.Enabled, in.ConfirmSkipSnapshot)
	}))
}

func (s StateBackupWrites) ApplyTarget(ctx context.Context, id Identity, in StateBackupTargetInput, protected bool) (StateBackupSettingsResult, error) {
	if err := s.authorize(id); err != nil {
		return StateBackupSettingsResult{}, err
	}
	if !protected || in.AccessKey == "" || in.SecretKey == "" {
		return backupWriteResult(statebackup.ErrProtectedInput)
	}
	return backupWriteResult(s.mutate(ctx, id, func(ctx context.Context, w statebackup.SettingsWriter) error {
		return w.ApplyTarget(ctx, settingsActor(id), in.ExpectedRevision, in.Confirmation, in.Target, in.AccessKey, in.SecretKey)
	}))
}

func backupWriteResult(err error) (StateBackupSettingsResult, error) {
	if err != nil {
		return StateBackupSettingsResult{}, backupSettingsError(err)
	}
	return StateBackupSettingsResult{Status: "saved"}, nil
}

func backupSettingsError(err error) error {
	var storage *statebackup.StorageError
	switch {
	case errors.Is(err, statebackup.ErrStaleRevision):
		return Conflict("stale_revision")
	case errors.Is(err, statebackup.ErrConfirmation):
		return Conflict("operator_confirmation_required")
	case errors.Is(err, statebackup.ErrProtectedInput):
		return Conflict("protected_input_required")
	case errors.Is(err, statebackup.ErrStateBackupRunning):
		return Conflict("backup_busy")
	case errors.Is(err, statebackup.ErrUpdateInProgress):
		return Conflict("update_busy")
	case errors.Is(err, statebackup.ErrNotConfigured):
		return Conflict("not_configured")
	case errors.As(err, &storage):
		return Conflict("storage_check_failed")
	case errors.Is(err, statebackup.ErrRecipientNamespace):
		return Invalid("recipient_requires_new_namespace")
	case errors.Is(err, statebackup.ErrInvalidRecipient):
		return Invalid("invalid_recipient")
	case errors.Is(err, statebackup.ErrInvalidSchedule):
		return Invalid("invalid_schedule")
	case errors.Is(err, statebackup.ErrRetention):
		return Invalid("invalid_retention")
	case errors.Is(err, statebackup.ErrInvalidTarget), errors.Is(err, statebackup.ErrBucketRequired):
		return Invalid("invalid_target")
	default:
		return err
	}
}
