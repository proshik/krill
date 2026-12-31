package server

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/backup"
	"github.com/proshik/krill/internal/bucketbackup"
	"github.com/proshik/krill/internal/volume"
	"github.com/proshik/krill/internal/web/templates"
)

func panelScheduleActor(r *http.Request, org int64) api.ScheduleActor {
	var ref string
	if cookie, err := r.Cookie(auth.CookieName); err == nil {
		ref = fmt.Sprintf("session:%x", sha256.Sum256([]byte(cookie.Value)))
	}
	return api.ScheduleActor{OrgID: org, Ref: ref, Grant: func(ctx context.Context, tx pgx.Tx) error {
		_, err := draftAccess(ctx, tx, r, org, true)
		if errors.Is(err, errDraftAccess) {
			return api.Forbidden("backup_schedule_access_denied")
		}
		return err
	}}
}

func panelScheduleForm(w http.ResponseWriter, r *http.Request) (url.Values, error) {
	invalid := api.Invalid("invalid_backup_schedule")
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/x-www-form-urlencoded" || r.URL.RawQuery != "" {
		return nil, invalid
	}
	control := http.NewResponseController(w)
	if err := control.SetReadDeadline(time.Now().Add(5 * time.Second)); err == nil {
		defer control.SetReadDeadline(time.Time{})
	} else if !errors.Is(err, http.ErrNotSupported) {
		return nil, api.Unavailable("backup_schedule_unavailable")
	}
	r.Body = http.MaxBytesReader(w, r.Body, api.BackupScheduleMaxBody)
	if err := r.ParseForm(); err != nil {
		return nil, invalid
	}
	for _, values := range r.PostForm {
		if len(values) != 1 {
			return nil, invalid
		}
	}
	return r.PostForm, nil
}

func exactScheduleForm(v url.Values, fields ...string) bool {
	if len(v) != len(fields) {
		return false
	}
	for _, key := range fields {
		if !v.Has(key) {
			return false
		}
	}
	return true
}

func (s *Server) panelBackupSchedule(w http.ResponseWriter, r *http.Request, kind, action string) {
	w.Header().Set("Cache-Control", "no-store")
	org, project, env := schedulePathID(r, "orgID"), schedulePathID(r, "projID"), schedulePathID(r, "envID")
	if org == 0 || project == 0 || env == 0 {
		http.NotFound(w, r)
		return
	}
	actor := panelScheduleActor(r, org)
	svc := s.schedules()
	if err := svc.Authorize(r.Context(), actor); err != nil {
		s.panelScheduleError(w, r, err, "")
		return
	}
	parent := api.ScheduleParent{ProjectID: project, EnvID: env}
	ref := api.BackupScheduleRef{Kind: kind}
	base := fmt.Sprintf("/orgs/%d/projects/%d/environments/%d", org, project, env)
	var post, back string
	switch kind {
	case api.BackupDatabase:
		parent.SourceID = schedulePathID(r, "dbID")
		ref.ID = schedulePathID(r, "backupID")
		base += fmt.Sprintf("/databases/%d", parent.SourceID)
		post, back = base+"/backups", base+"#backups"
	case api.BackupVolume:
		parent.AppID = schedulePathID(r, "appID")
		parent.SourceID = schedulePathID(r, "volID")
		ref.ID = schedulePathID(r, "vbID")
		base += fmt.Sprintf("/apps/%d", parent.AppID)
		post, back = base+fmt.Sprintf("/volumes/%d/backups", parent.SourceID), base+"?tab=settings#s-vol"
	case api.BackupBucket:
		parent.SourceID = schedulePathID(r, "bucketID")
		ref.ID = schedulePathID(r, "bbID")
		base += fmt.Sprintf("/buckets/%d", parent.SourceID)
		post, back = base+"/backups", base+"#backups"
	}
	if action == "create" && parent.SourceID == 0 || action != "create" && ref.ID == 0 || kind == api.BackupVolume && parent.AppID == 0 || kind != api.BackupVolume && parent.SourceID == 0 {
		http.NotFound(w, r)
		return
	}
	missing := false
	if action != "create" {
		if _, err := svc.Inspect(r.Context(), actor, ref, parent); err != nil {
			public, ok := errors.AsType[*api.Error](err)
			if action != "delete" || !ok || public.Code != api.CodeNotFound {
				s.panelScheduleError(w, r, err, back)
				return
			}
			missing = true
		}
		if kind == api.BackupVolume {
			post = base + "/volumes/backups"
		}
		suffix := action
		if action == "enabled" {
			suffix = "toggle"
		}
		post += fmt.Sprintf("/%d/%s", ref.ID, suffix)
	}
	form, err := panelScheduleForm(w, r)
	if missing && (err != nil || form.Get("stage") != "apply") {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.panelScheduleError(w, r, err, back)
		return
	}
	if action == "run" {
		if !exactScheduleForm(form, "expected_revision") || form.Get("expected_revision") == "" {
			s.panelScheduleError(w, r, api.Conflict("backup_schedule_changed"), back)
			return
		}
		err := s.panelRunBackup(r, actor, ref, parent, form.Get("expected_revision"))
		if err != nil {
			s.panelScheduleError(w, r, err, back)
			return
		}
		logFrom(r).Info("backup run started", "kind", kind, "backup_id", ref.ID)
		s.flashOK(w, r, "flash.ok.backup_started")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	if form.Get("stage") == "preview" {
		input, err := panelScheduleInput(form, ref, action, parent.SourceID)
		if err != nil {
			s.panelScheduleError(w, r, err, back)
			return
		}
		p, err := svc.Preview(r.Context(), actor, input, parent)
		if err != nil {
			s.panelScheduleError(w, r, err, back)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := templates.BackupScheduleReview(templates.BackupReview{
			ID: p.Policy.ID, Action: p.Action, Source: p.Policy.Project + " / " + p.Policy.Environment + " / " + p.Policy.Owner + " / " + p.Policy.Source, Destination: p.Policy.Destination,
			Bucket: p.Policy.Bucket, Scope: p.Policy.Scope, Schedule: p.Policy.Schedule, Retention: p.Policy.Retention,
			Enabled: p.Policy.Enabled, Legacy: p.Policy.Legacy, OperationID: p.OperationID, Confirmation: p.Confirmation,
			PolicyHash: p.PolicyHash, ExpiresAt: p.ExpiresAt, Post: post, Back: back,
		}).Render(r.Context(), w); err != nil {
			logFrom(r).Error("backup preview render failed")
		}
		return
	}
	fields := []string{"stage", "operation_id", "confirmation", "policy_hash"}
	var confirm int64
	if action == "delete" {
		fields = append(fields, "confirm_id")
		confirm, _ = api.ParseDestinationID(form.Get("confirm_id"))
	}
	if missing && (confirm != ref.ID || !exactScheduleForm(form, fields...)) {
		http.NotFound(w, r)
		return
	}
	if form.Get("stage") != "apply" || !exactScheduleForm(form, fields...) {
		s.panelScheduleError(w, r, api.Invalid("invalid_backup_schedule"), back)
		return
	}
	out, err := svc.Apply(r.Context(), actor, action, ref, api.BackupScheduleApply{OperationID: form.Get("operation_id"), Confirmation: form.Get("confirmation"), PolicyHash: form.Get("policy_hash"), ConfirmID: confirm}, parent)
	if err != nil {
		s.panelScheduleError(w, r, err, back)
		return
	}
	logFrom(r).Info("backup schedule policy accepted", "action", action, "kind", kind, "backup_id", out.Policy.ID, "scheduler", out.Scheduler)
	if out.Scheduler == "pending" {
		s.flashErrT(w, r, "flash.err.schedule_pending")
	} else {
		s.flashOK(w, r, map[string]string{"create": "flash.ok.backup_created", "enabled": "flash.ok.backup_updated", "delete": "flash.ok.backup_deleted"}[action])
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

func (s *Server) panelRunBackup(r *http.Request, actor api.ScheduleActor, ref api.BackupScheduleRef, parent api.ScheduleParent, revision string) error {
	ctx := r.Context()
	check := func(ctx context.Context) error {
		v, err := s.schedules().Inspect(ctx, actor, ref, parent)
		if err != nil {
			return err
		}
		if v.Revision != revision {
			return api.Conflict("backup_schedule_changed")
		}
		return nil
	}
	if err := check(ctx); err != nil {
		return err
	}
	release, err := s.lockStockWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	err = api.Unavailable("backup_schedule_unavailable")
	now := time.Now()
	switch ref.Kind {
	case api.BackupDatabase:
		if s.backupSvc != nil {
			err = s.backupSvc.StartBackupChecked(ctx, ref.ID, now, uiBackupTimeout, check)
		}
	case api.BackupVolume:
		if s.volumeSvc != nil {
			err = s.volumeSvc.StartVolumeBackupChecked(ctx, ref.ID, now, uiBackupTimeout, check)
		}
	case api.BackupBucket:
		if s.bucketBackups != nil {
			err = s.bucketBackups.StartBackupChecked(ctx, ref.ID, now, bucketBackupTimeout, check)
		}
	}
	switch {
	case errors.Is(err, backup.ErrBackupRunning), errors.Is(err, volume.ErrVolumeBackupRunning), errors.Is(err, bucketbackup.ErrRunning):
		return api.Conflict("backup_schedule_busy")
	case errors.Is(err, backup.ErrUnsafeSchedule):
		return api.Conflict("backup_schedule_overlap")
	}
	return err
}

func (s *Server) backupConfigPolicy(r *http.Request, kind string, org int64, c templates.BackupConfig) templates.BackupConfig {
	v, err := s.schedules().Inspect(r.Context(), panelScheduleActor(r, org), api.BackupScheduleRef{Kind: kind, ID: c.ID}, api.ScheduleParent{})
	if err != nil {
		logFrom(r).Error("backup configuration policy unavailable", "kind", kind, "backup_id", c.ID)
		return c
	}
	c.Scope, c.Revision, c.Legacy = v.Bucket+"/"+v.Scope, v.Revision, v.Legacy
	return c
}

func schedulePathID(r *http.Request, key string) int64 {
	id, _ := api.ParseDestinationID(chi.URLParam(r, key))
	return id
}

func panelScheduleInput(v url.Values, ref api.BackupScheduleRef, action string, sourceID int64) (api.BackupScheduleInput, error) {
	in := api.BackupScheduleInput{Action: action, Kind: ref.Kind, ID: ref.ID}
	invalid := api.Invalid("invalid_backup_schedule")
	switch action {
	case "create":
		if !exactScheduleForm(v, "stage", "prefix", "destination_id", "retention", "schedule_preset", "schedule_custom") {
			return in, invalid
		}
		in.SourceID = sourceID
		var err error
		in.DestinationID, err = api.ParseDestinationID(v.Get("destination_id"))
		if err != nil {
			return in, invalid
		}
		count, err := strconv.ParseInt(v.Get("retention"), 10, 32)
		if err != nil || strconv.FormatInt(count, 10) != v.Get("retention") {
			return in, invalid
		}
		in.Retention = int32(count)
		prefix, preset, cron := v.Get("prefix"), v.Get("schedule_preset"), v.Get("schedule_custom")
		in.Prefix = &prefix
		if preset == "custom" {
			in.Cron = &cron
		} else if cron == "" {
			in.Preset = &preset
		} else {
			return in, invalid
		}
	case "delete":
		if !exactScheduleForm(v, "stage", "expected_revision") {
			return in, invalid
		}
		in.ExpectedRevision = v.Get("expected_revision")
	case "enabled":
		if !exactScheduleForm(v, "stage", "expected_revision", "enabled") || v.Get("enabled") != "1" && v.Get("enabled") != "0" {
			return in, invalid
		}
		enabled := v.Get("enabled") == "1"
		in.Enabled, in.ExpectedRevision = &enabled, v.Get("expected_revision")
	}
	return in, nil
}

func (s *Server) panelScheduleError(w http.ResponseWriter, r *http.Request, err error, back string) {
	var public *api.Error
	if !errors.As(err, &public) {
		logFrom(r).Error("backup schedule operation failed")
		s.flashErrT(w, r, "flash.err.schedule_unknown")
		if back != "" {
			http.Redirect(w, r, back, http.StatusSeeOther)
		} else {
			w.WriteHeader(http.StatusInternalServerError)
		}
		return
	}
	if public.Code == api.CodeNotFound {
		http.NotFound(w, r)
		return
	}
	if public.Code == api.CodeForbidden {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if public.Code == api.CodeIngressLocked {
		w.WriteHeader(http.StatusLocked)
		return
	}
	key := map[string]string{
		"backup_schedule_changed": "flash.err.schedule_stale", "backup_schedule_overlap": "flash.err.schedule_overlap",
		"backup_schedule_self_copy": "flash.err.schedule_self_copy", "backup_schedule_busy": "flash.err.backup_running",
		"backup_schedule_confirmation_required": "flash.err.schedule_stale", "backup_schedule_unavailable": "flash.err.backups_unavailable",
	}[public.Message]
	if key == "" {
		key = "flash.err.schedule_invalid"
	}
	s.flashErrT(w, r, key)
	if back != "" {
		http.Redirect(w, r, back, http.StatusSeeOther)
	} else {
		w.WriteHeader(http.StatusConflict)
	}
}
