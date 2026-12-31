package server

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/proshik/krill/internal/api"
)

func (s *Server) schedules() *api.BackupScheduleService {
	return api.NewBackupScheduleService(s.draftTx, s.lockStockWrite, s.reserveBackupSchedule, s.reloadBackupSchedule)
}

func (s *Server) reserveBackupSchedule(ref api.BackupScheduleRef) (func(), bool) {
	switch ref.Kind {
	case api.BackupDatabase:
		if s.backupSvc != nil {
			return s.backupSvc.ReserveSchedule(ref.ID)
		}
	case api.BackupVolume:
		if s.volumeSvc != nil {
			return s.volumeSvc.ReserveSchedule(ref.ID)
		}
	case api.BackupBucket:
		if s.bucketBackups != nil {
			return s.bucketBackups.ReserveSchedule(ref.ID)
		}
	}
	return func() {}, true
}

func (s *Server) reloadBackupSchedule(ctx context.Context, kind string) error {
	if hook := s.scheduleReload[kind]; hook != nil {
		return hook(ctx)
	}
	switch kind {
	case api.BackupDatabase:
		s.reloadBackupSchedules()
	case api.BackupVolume:
		s.reloadVolumeBackupSchedules()
	case api.BackupBucket:
		s.reloadBucketBackupSchedules()
	}
	return errors.New("backup scheduler outcome not confirmed")
}

func (s *Server) SetBackupScheduleReload(kind string, hook func(context.Context) error) {
	if s.scheduleReload == nil {
		s.scheduleReload = make(map[string]func(context.Context) error)
	}
	s.scheduleReload[kind] = hook
}

func (s *Server) apiBackupSchedule(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, ok := api.IdentityFrom(r.Context())
		if !ok {
			writeAPIError(w, r, errAPIIdentityMissing)
			return
		}
		ctx := r.Context()
		svc, actor, err := s.apiSvc.BearerBackupSchedules(id)
		if err == nil && r.Method != http.MethodGet {
			err = svc.Authorize(ctx, actor)
		}
		if err != nil {
			if r.Method != http.MethodGet && r.ProtoMajor == 1 {
				w.Header().Set("Connection", "close")
				_ = http.NewResponseController(w).SetReadDeadline(time.Now())
			}
			writeAPIError(w, r, err)
			return
		}
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			writeAPIError(w, r, api.Invalid("invalid_backup_schedule"))
			return
		}
		var ref api.BackupScheduleRef
		if text := chi.URLParam(r, "resourceID"); text != "" {
			ref.Kind = chi.URLParam(r, "kind")
			ref.ID, err = api.ParseDestinationID(text)
			if err != nil || !api.ValidBackupKind(ref.Kind) {
				writeAPIError(w, r, api.Invalid("invalid_backup_schedule"))
				return
			}
		}
		switch action {
		case "inspect":
			out, err := svc.Inspect(ctx, actor, ref, api.ScheduleParent{})
			writeLinkResponse(w, r, out, err)
			return
		case "receipt":
			out, err := svc.ReadReceipt(ctx, actor, chi.URLParam(r, "operationID"))
			writeLinkResponse(w, r, out, err)
			return
		}
		raw, ok := scheduleJSONBody(w, r)
		if !ok {
			return
		}
		defer clear(raw)
		if action == "preview" {
			in, err := api.DecodeBackupScheduleInput(raw)
			if err != nil {
				writeAPIError(w, r, err)
				return
			}
			out, err := svc.Preview(ctx, actor, in, api.ScheduleParent{})
			writeLinkResponse(w, r, out, err)
			return
		}
		in, err := api.DecodeBackupScheduleApply(raw, action == "delete", nil)
		if err != nil {
			writeAPIError(w, r, err)
			return
		}
		out, err := svc.Apply(ctx, actor, action, ref, in, api.ScheduleParent{})
		if err == nil {
			logFrom(r).Info("backup schedule policy accepted", "token_id", id.TokenID, "kind", out.Policy.Kind, "backup_id", out.Policy.ID, "action", action, "changed", out.Changed, "scheduler", out.Scheduler)
		}
		writeLinkResponse(w, r, out, err)
	}
}

func scheduleJSONBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		writeAPIError(w, r, api.Invalid("invalid_backup_schedule"))
		return nil, false
	}
	control := http.NewResponseController(w)
	if err := control.SetReadDeadline(time.Now().Add(5 * time.Second)); err == nil {
		defer control.SetReadDeadline(time.Time{})
	} else if !errors.Is(err, http.ErrNotSupported) {
		writeAPIError(w, r, api.Unavailable("backup_schedule_unavailable"))
		return nil, false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, api.BackupScheduleMaxBody))
	if err != nil {
		clear(raw)
		writeAPIError(w, r, api.Invalid("invalid_backup_schedule"))
		return nil, false
	}
	return raw, true
}
