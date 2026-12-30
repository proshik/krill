package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/notify"
)

const NotificationBodyLimit = 4096

type NotificationActor struct {
	orgID, userID int64
	token         Identity
	session       string
	operator      bool
}

func NotificationPAT(id Identity) NotificationActor {
	return NotificationActor{orgID: id.OrgID, userID: id.UserID, token: id, operator: id.CanOperateLink()}
}

func NotificationSession(orgID, userID int64, session string, operator bool) NotificationActor {
	return NotificationActor{orgID: orgID, userID: userID, session: session, operator: operator}
}

func (a NotificationActor) Authorize(write, infra bool) error {
	if a.session != "" && a.userID > 0 && a.orgID > 0 && (!infra || a.operator) {
		return nil
	}
	if a.token.TokenID > 0 && a.token.Level.Valid() && a.token.orgAdmin() && (!(write || infra) || a.operator) {
		return nil
	}
	return Forbidden("notification access denied")
}

func (a NotificationActor) binding() string {
	if a.session != "" {
		return fmt.Sprintf("web:%d:%x", a.userID, sha256.Sum256([]byte(a.session)))
	}
	return fmt.Sprintf("pat:%d:%d", a.userID, a.token.TokenID)
}

func (a NotificationActor) live(ctx context.Context, tx pgx.Tx, privileged bool) error {
	var allowed bool
	var err error
	requireOperator := privileged && (a.session == "" || a.operator)
	if a.session == "" {
		err = tx.QueryRow(ctx, `WITH grants AS MATERIALIZED (
 SELECT t.expires_at FROM api_tokens t JOIN users u ON u.id=t.user_id
 JOIN members m ON m.user_id=t.user_id AND m.organization_id=t.org_id
 WHERE t.id=$1 AND t.user_id=$2 AND t.org_id=$3 AND t.level=$4
 AND (NOT $5::boolean OR u.is_admin) AND m.role IN ('owner','admin') FOR SHARE OF t,u,m
 ) SELECT EXISTS (SELECT 1 FROM grants WHERE expires_at IS NULL OR expires_at>clock_timestamp())`, a.token.TokenID, a.userID, a.orgID, string(a.token.Level), requireOperator).Scan(&allowed)
	} else {
		err = tx.QueryRow(ctx, `WITH grants AS MATERIALIZED (
 SELECT s.expires_at FROM sessions s JOIN users u ON u.id=s.user_id
 JOIN members m ON m.user_id=s.user_id AND m.organization_id=$3
 WHERE s.token=$1 AND s.user_id=$2 AND NOT u.must_change_password
 AND (NOT $4::boolean OR u.is_admin) AND m.role IN ('owner','admin') FOR SHARE OF s,u,m
 ) SELECT EXISTS (SELECT 1 FROM grants WHERE expires_at>clock_timestamp())`, a.session, a.userID, a.orgID, requireOperator).Scan(&allowed)
	}
	if err != nil {
		return err
	}
	if !allowed {
		return Forbidden("notification access denied")
	}
	return nil
}

type NotificationPolicy struct {
	Enabled             bool   `json:"enabled"`
	NotifyDeploy        bool   `json:"notify_deploy"`
	NotifyDeploySuccess bool   `json:"notify_deploy_success"`
	NotifyBackup        bool   `json:"notify_backup"`
	NotifyHealth        bool   `json:"notify_health"`
	Lang                string `json:"lang"`
	DigestEnabled       bool   `json:"digest_enabled"`
	DigestTime          string `json:"digest_time"`
	DigestTZ            string `json:"digest_tz"`
}

type NotificationSettings struct {
	Revision   int64 `json:"revision"`
	Configured bool  `json:"configured"`
	NotificationPolicy
}

type NotificationPreview struct {
	Ready         bool   `json:"ready"`
	DigestEnabled bool   `json:"digest_enabled"`
	DigestTime    string `json:"digest_time"`
	DigestTZ      string `json:"digest_tz"`
}

type NotificationSave struct {
	Revision int64 `json:"revision"`
	NotificationPolicy
}

type NotificationInfrastructure struct {
	Revision        int64 `json:"revision"`
	Enabled         bool  `json:"enabled"`
	DiskThreshold   int16 `json:"disk_threshold"`
	MemoryThreshold int16 `json:"memory_threshold"`
}

func DecodeNotificationSave(raw []byte) (NotificationSave, error) {
	var in NotificationSave
	fields := map[string]any{"revision": &in.Revision, "enabled": &in.Enabled, "notify_deploy": &in.NotifyDeploy,
		"notify_deploy_success": &in.NotifyDeploySuccess, "notify_backup": &in.NotifyBackup, "notify_health": &in.NotifyHealth,
		"lang": &in.Lang, "digest_enabled": &in.DigestEnabled, "digest_time": &in.DigestTime, "digest_tz": &in.DigestTZ}
	if !notificationObject(raw, fields) {
		return in, Invalid("invalid_notification_request")
	}
	return in, nil
}

func DecodeNotificationInfrastructure(raw []byte) (NotificationInfrastructure, error) {
	var in NotificationInfrastructure
	if !notificationObject(raw, map[string]any{"revision": &in.Revision, "enabled": &in.Enabled, "disk_threshold": &in.DiskThreshold, "memory_threshold": &in.MemoryThreshold}) {
		return in, Invalid("invalid_notification_request")
	}
	return in, nil
}

func notificationObject(raw []byte, fields map[string]any) bool {
	return len(raw) <= NotificationBodyLimit && validRuntimeUnicode(raw) && exactObject(raw, fields) && len(fields) == 0
}

func notificationSettings(row db.NotificationChannel) NotificationSettings {
	if row.Revision == 0 {
		return NotificationSettings{NotificationPolicy: NotificationPolicy{NotifyDeploy: true, NotifyBackup: true, NotifyHealth: true, Lang: "en", DigestTime: "11:00", DigestTZ: notify.DefaultDigestTZ}}
	}
	return NotificationSettings{Revision: row.Revision, Configured: row.BotToken != "" && row.ChatID != "", NotificationPolicy: NotificationPolicy{
		Enabled: row.Enabled, NotifyDeploy: row.NotifyDeploy, NotifyDeploySuccess: row.NotifyDeploySuccess, NotifyBackup: row.NotifyBackup, NotifyHealth: row.NotifyHealth,
		Lang: row.Lang, DigestEnabled: row.DigestEnabled, DigestTime: fmt.Sprintf("%02d:%02d", row.DigestMinute/60, row.DigestMinute%60), DigestTZ: row.DigestTz}}
}

func notificationInfra(row db.NotificationChannel) NotificationInfrastructure {
	if row.Revision == 0 {
		return NotificationInfrastructure{DiskThreshold: 85, MemoryThreshold: 100}
	}
	return NotificationInfrastructure{Revision: row.Revision, Enabled: row.NotifyInfra, DiskThreshold: row.DiskThresholdPct, MemoryThreshold: row.MemThresholdPct}
}

func notificationRow(row db.NotificationChannel, err error) (db.NotificationChannel, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return db.NotificationChannel{}, nil
	}
	return row, err
}

func notificationError(err error) error {
	if err == nil {
		return nil
	}
	var public *Error
	if errors.As(err, &public) {
		return public
	}
	return Unavailable("notifications_unavailable")
}

func (s *Notifications) inspect(ctx context.Context, a NotificationActor, privileged bool, f func(context.Context, *db.Queries) error) error {
	if s == nil || s.tx == nil {
		return Unavailable("notifications_unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return notificationError(s.tx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := a.live(ctx, tx, privileged); err != nil {
			return err
		}
		return f(ctx, db.New(tx))
	}))
}

func (s *Notifications) settings(ctx context.Context, a NotificationActor, infra bool) (db.NotificationChannel, error) {
	if err := a.Authorize(false, infra); err != nil {
		return db.NotificationChannel{}, err
	}
	var row db.NotificationChannel
	err := s.inspect(ctx, a, infra, func(ctx context.Context, q *db.Queries) error {
		var err error
		row, err = notificationRow(q.GetNotificationChannel(ctx, db.GetNotificationChannelParams{OrgID: a.orgID, Type: "telegram"}))
		return err
	})
	return row, err
}

func (s *Notifications) Settings(ctx context.Context, a NotificationActor) (NotificationSettings, error) {
	row, err := s.settings(ctx, a, false)
	return notificationSettings(row), err
}

func (s *Notifications) Preview(ctx context.Context, a NotificationActor) (NotificationPreview, error) {
	v, err := s.Settings(ctx, a)
	return NotificationPreview{v.Configured && v.Enabled, v.DigestEnabled, v.DigestTime, v.DigestTZ}, err
}

func (s *Notifications) Infrastructure(ctx context.Context, a NotificationActor) (NotificationInfrastructure, error) {
	row, err := s.settings(ctx, a, true)
	return notificationInfra(row), err
}

func (s *Notifications) lock(ctx context.Context) (func(), error) {
	if s == nil || s.tx == nil {
		return nil, Unavailable("notifications_unavailable")
	}
	return s.fence(ctx)
}

func (s *Notifications) write(ctx context.Context, a NotificationActor, privileged bool, f func(*db.Queries) error) error {
	return notificationError(s.tx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('notifications:' || $1::text, 0))`, strconv.FormatInt(a.orgID, 10)); err != nil {
			return err
		}
		if err := a.live(ctx, tx, privileged); err != nil {
			return err
		}
		if err := f(db.New(tx)); err != nil {
			return err
		}
		return a.live(ctx, tx, privileged)
	}))
}

func (s *Notifications) Save(ctx context.Context, a NotificationActor, in NotificationSave) (NotificationSettings, error) {
	var out NotificationSettings
	if err := a.Authorize(true, false); err != nil {
		return out, err
	}
	t, err := time.Parse("15:04", in.DigestTime)
	if err != nil || t.Format("15:04") != in.DigestTime || (in.Lang != "en" && in.Lang != "ru") || len(in.DigestTZ) > 128 || !notify.ValidTZ(in.DigestTZ) || in.Revision < 0 {
		return out, Invalid("invalid_notification_policy")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	release, err := s.lock(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	err = s.write(ctx, a, a.session == "", func(q *db.Queries) error {
		row, err := notificationRow(q.LockNotificationChannel(ctx, a.orgID))
		if err != nil {
			return err
		}
		if row.Revision != in.Revision {
			return Conflict("stale_revision")
		}
		row, err = q.SaveNotificationPolicy(ctx, db.SaveNotificationPolicyParams{OrgID: a.orgID, Enabled: in.Enabled,
			NotifyDeploy: in.NotifyDeploy, NotifyDeploySuccess: in.NotifyDeploySuccess, NotifyBackup: in.NotifyBackup, NotifyHealth: in.NotifyHealth,
			DigestEnabled: in.DigestEnabled, DigestMinute: int16(t.Hour()*60 + t.Minute()), DigestTz: in.DigestTZ, Lang: in.Lang})
		out = notificationSettings(row)
		return err
	})
	return out, err
}

func (s *Notifications) SaveInfrastructure(ctx context.Context, a NotificationActor, in NotificationInfrastructure) (NotificationInfrastructure, error) {
	var out NotificationInfrastructure
	if err := a.Authorize(true, true); err != nil {
		return out, err
	}
	if in.Revision < 0 || in.DiskThreshold < 50 || in.DiskThreshold > 99 || in.MemoryThreshold < 50 || in.MemoryThreshold > 200 {
		return out, Invalid("invalid_notification_threshold")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	release, err := s.lock(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	err = s.write(ctx, a, true, func(q *db.Queries) error {
		row, err := notificationRow(q.LockNotificationChannel(ctx, a.orgID))
		if err != nil {
			return err
		}
		if row.Revision != in.Revision {
			return Conflict("stale_revision")
		}
		if row.Revision == 0 {
			return Conflict("channel_not_ready")
		}
		if in.Enabled && !row.NotifyInfra {
			return Conflict("confirmation_required")
		}
		if err = q.SaveNotificationInfrastructure(ctx, db.SaveNotificationInfrastructureParams{OrgID: a.orgID, NotifyInfra: in.Enabled, DiskThresholdPct: in.DiskThreshold, MemThresholdPct: in.MemoryThreshold}); err != nil {
			return err
		}
		in.Revision++
		out = in
		return nil
	})
	return out, err
}

type Notifications struct {
	tx       deploy.ConfigTx
	fence    func(context.Context) (func(), error)
	stopping context.Context
	send     func(context.Context, string, string, string) notify.ManualOutcome
	digest   func(context.Context, notify.Channel, time.Time) ([]string, error)
	plans    notificationPlans
}

func NewNotifications(tx deploy.ConfigTx, fence func(context.Context) (func(), error), stopping context.Context,
	send func(context.Context, string, string, string) notify.ManualOutcome, digest func(context.Context, notify.Channel, time.Time) ([]string, error)) *Notifications {
	return &Notifications{tx: tx, fence: fence, stopping: stopping, send: send, digest: digest}
}
