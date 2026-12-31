package server

import (
	"context"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/proshik/krill/internal/backup"
	"github.com/proshik/krill/internal/bucketbackup"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/volume"
	"github.com/proshik/krill/internal/web/templates"
)

type backupServices struct {
	scheduleReload      map[string]func(context.Context) error
	backupSvc           *backup.Service
	reloadBackups       func()
	volumeSvc           *volume.VolumeService
	reloadVolumeBackups func()
	bucketBackups       *bucketbackup.Service
	reloadBucketBackups func()
}

// SetBackups wires the backup service and a reload hook (re-reads the cron
// schedule) into the server without changing New's signature.
func (s *Server) SetBackups(svc *backup.Service, reload func()) {
	s.backupSvc = svc
	s.reloadBackups = reload
}

// SetVolumeBackups wires the volume-backup service + a scheduler reload closure.
func (s *Server) SetVolumeBackups(svc *volume.VolumeService, reload func()) {
	s.volumeSvc = svc
	s.reloadVolumeBackups = reload
}

// reloadBackupSchedules re-reads the DB-backup cron schedule. Call it after any
// delete that can cascade `backups` rows away (a logical database, its
// instance, or an environment/project above them) — the scheduler holds cron
// entries by backup ID, and a deleted row's entry keeps firing until something
// reloads it.
func (s *Server) reloadBackupSchedules() {
	if s.reloadBackups != nil {
		s.reloadBackups()
	}
}

// reloadVolumeBackupSchedules is reloadBackupSchedules for `volume_backups`,
// which cascade from app volumes (and so from applications, environments and
// projects above them).
func (s *Server) reloadVolumeBackupSchedules() {
	if s.reloadVolumeBackups != nil {
		s.reloadVolumeBackups()
	}
}

// loadBackupChain resolves the org→proj→env→logical-db chain, loads {backupID}
// and verifies it belongs to that logical database. It also returns the DB
// detail base URL used for redirects and form actions.
func (s *Server) loadBackupChain(w http.ResponseWriter, r *http.Request) (db.GetBackupRow, string, bool) {
	ld, ok := s.loadLogicalDB(w, r)
	if !ok {
		return db.GetBackupRow{}, "", false
	}
	id, ok := pathID(r, "backupID")
	if !ok {
		http.NotFound(w, r)
		return db.GetBackupRow{}, "", false
	}
	b, err := s.q.GetBackup(r.Context(), id)
	if err != nil || b.LogicalDatabaseID != ld.ID {
		logFrom(r).Info("loadBackupChain: backup not found or db mismatch", "backup_id", id, "ldb_id", ld.ID)
		http.NotFound(w, r)
		return db.GetBackupRow{}, "", false
	}
	return b, s.dbBase(r, ld.ID), true
}

// dbBase builds the logical-DB detail URL (same shape logicalDatabaseDetail
// uses for templates.LogicalDBCtx.Base) directly from the chi URL params. It is
// only called after the org→proj→env→db chain has already been validated, so
// re-running the w-taking loaders (which would need a ResponseWriter to report
// errors) is unnecessary.
func (s *Server) dbBase(r *http.Request, ldbID int64) string {
	orgID, _ := pathID(r, "orgID")
	projID, _ := pathID(r, "projID")
	envID, _ := pathID(r, "envID")
	return envURL(orgID, projID, envID) + "/databases/" + strconv.FormatInt(ldbID, 10)
}

// addBackup creates a backup config for a logical database (admin-only).
func (s *Server) addBackup(w http.ResponseWriter, r *http.Request) {
	s.panelBackupSchedule(w, r, "database", "create")
}

// deleteBackup removes a backup config (admin-only).
func (s *Server) deleteBackup(w http.ResponseWriter, r *http.Request) {
	s.panelBackupSchedule(w, r, "database", "delete")
}

// toggleBackup pauses or resumes a backup config (admin-only).
func (s *Server) toggleBackup(w http.ResponseWriter, r *http.Request) {
	s.panelBackupSchedule(w, r, "database", "enabled")
}

// runBackupNow triggers an immediate backup run (admin-only). The outcome is
// recorded on the row's last_status; the handler always redirects.
func (s *Server) runBackupNow(w http.ResponseWriter, r *http.Request) {
	s.panelBackupSchedule(w, r, "database", "run")
}

// restoreBackup restores a stored object into the DB (admin-only).
func (s *Server) restoreBackup(w http.ResponseWriter, r *http.Request) {
	b, base, ok := s.loadBackupChain(w, r)
	if !ok {
		return
	}
	key := strings.TrimSpace(r.FormValue("key"))
	if key == "" {
		s.flashErrT(w, r, "flash.err.key_required")
		return
	}
	if s.backupSvc == nil {
		s.flashErrT(w, r, "flash.err.backups_unavailable")
		return
	}
	// Runs in the background on a detached context: the S3→psql restore can
	// take minutes, so a client disconnect must not abort a half-done restore.
	if err := s.backupSvc.StartRestore(b.ID, key, 30*time.Minute); err != nil {
		logFrom(r).Info("backup restore refused", "err", err, "backup_id", b.ID)
		s.flashErrT(w, r, "flash.err.backup_running")
		return
	}
	logFrom(r).Info("backup restore started", "backup_id", b.ID, "db_id", b.LogicalDatabaseID, "key", key)
	s.flashOK(w, r, "flash.ok.restore_started")
	http.Redirect(w, r, base+"#backups", http.StatusSeeOther)
}

// backupObjects renders the stored objects of a backup config (HTMX partial, admin-only).
func (s *Server) backupObjects(w http.ResponseWriter, r *http.Request) {
	b, base, ok := s.loadBackupChain(w, r)
	if !ok {
		return
	}
	if s.backupSvc == nil {
		http.Error(w, "backups unavailable", http.StatusServiceUnavailable)
		return
	}
	objs, err := s.backupSvc.ListObjects(r.Context(), b.ID)
	if err != nil {
		logFrom(r).Error("backupObjects: list failed", "err", err, "backup_id", b.ID, "db_id", b.LogicalDatabaseID)
		http.Error(w, "failed to list backups", http.StatusInternalServerError)
		return
	}
	render(w, r, http.StatusOK, templates.BackupObjects(base, b.ID, objs))
}

// downloadBackup streams a stored backup object to the client (admin-only).
func (s *Server) downloadBackup(w http.ResponseWriter, r *http.Request) {
	b, _, ok := s.loadBackupChain(w, r)
	if !ok {
		return
	}
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	if key == "" {
		http.Error(w, "key is required", http.StatusBadRequest)
		return
	}
	if s.backupSvc == nil {
		http.Error(w, "backups unavailable", http.StatusServiceUnavailable)
		return
	}
	rc, err := s.backupSvc.OpenObject(r.Context(), b.ID, key)
	if err != nil {
		logFrom(r).Error("downloadBackup: open failed", "err", err, "backup_id", b.ID, "db_id", b.LogicalDatabaseID, "key", key)
		http.Error(w, "failed to download backup", http.StatusInternalServerError)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", "attachment; filename="+path.Base(key))
	if _, err := io.Copy(w, rc); err != nil {
		logFrom(r).Error("downloadBackup: copy failed", "err", err, "backup_id", b.ID, "db_id", b.LogicalDatabaseID, "key", key)
	}
}
