package server

import (
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/web/i18n"
	"github.com/proshik/krill/internal/web/templates"
)

func (s *Server) fillVolumeBackupBlocks(r *http.Request, c *templates.AppCtx) {
	ctx := r.Context()
	base := appURL(*c)
	c.VolumeBlocks = map[int64]templates.BackupBlock{}
	for _, v := range c.Volumes {
		b := templates.BackupBlock{
			ID: "vbk-" + strconv.FormatInt(v.ID, 10), Title: i18n.Tf(ctx, "volumes.backups_of", v.Name),
			Hint: i18n.T(ctx, "volumes.backup.hot_caveat"), Destinations: c.Destinations,
			AddURL: base + "/volumes/" + strconv.FormatInt(v.ID, 10) + "/backups", OrgID: c.Org.ID,
			ReturnURL: base + "?tab=settings#s-vol", Admin: true,
		}
		bks, berr := s.q.ListVolumeBackupsByVolume(ctx, v.ID)
		if berr != nil {
			logFrom(r).Error("appDetail: failed to list volume backups", "err", berr, "volume_id", v.ID)
		}
		for _, bk := range bks {
			id := strconv.FormatInt(bk.ID, 10)
			b.Configs = append(b.Configs, s.backupConfigPolicy(r, "volume", c.Org.ID, templates.BackupConfig{
				ID: bk.ID, Storage: destNameOf(c.Destinations, bk.DestinationID), Schedule: bk.Schedule, Retention: bk.Retention,
				Enabled: bk.Enabled, LastRun: bk.LastRunAt.Time, Ran: bk.LastRunAt.Valid, LastStatus: bk.LastStatus, LastError: bk.LastError,
				RunURL: base + "/volumes/backups/" + id + "/run", ToggleURL: base + "/volumes/backups/" + id + "/toggle",
				DeleteURL: base + "/volumes/backups/" + id + "/delete", ObjectsURL: base + "/volumes/backups/" + id + "/objects",
			}))
		}
		c.VolumeBlocks[v.ID] = b
	}
}

// loadVolumeBackupChain resolves org→proj→env→app, loads {vbID}, and verifies it
// belongs (via its app_volume) to that app. Returns the app ctx for redirects.
func (s *Server) loadVolumeBackupChain(w http.ResponseWriter, r *http.Request) (templates.AppCtx, db.VolumeBackup, bool) {
	c, ok := s.loadAppCtx(w, r)
	if !ok {
		return templates.AppCtx{}, db.VolumeBackup{}, false
	}
	id, ok := pathID(r, "vbID")
	if !ok {
		http.NotFound(w, r)
		return templates.AppCtx{}, db.VolumeBackup{}, false
	}
	vb, err := s.q.GetVolumeBackup(r.Context(), id)
	if err != nil {
		logFrom(r).Info("loadVolumeBackupChain: backup not found", "vb_id", id, "app_id", c.App.ID)
		http.NotFound(w, r)
		return templates.AppCtx{}, db.VolumeBackup{}, false
	}
	vol, err := s.q.GetVolume(r.Context(), vb.AppVolumeID)
	if err != nil || vol.ApplicationID != c.App.ID {
		logFrom(r).Info("loadVolumeBackupChain: backup not in app", "vb_id", id, "app_id", c.App.ID)
		http.NotFound(w, r)
		return templates.AppCtx{}, db.VolumeBackup{}, false
	}
	return c, vb, true
}

// addVolumeBackup creates a backup config for an app volume (admin-only).
func (s *Server) addVolumeBackup(w http.ResponseWriter, r *http.Request) {
	s.panelBackupSchedule(w, r, "volume", "create")
}

// deleteVolumeBackup removes a backup config (admin-only).
func (s *Server) deleteVolumeBackup(w http.ResponseWriter, r *http.Request) {
	s.panelBackupSchedule(w, r, "volume", "delete")
}

// toggleVolumeBackup pauses or resumes a backup config (admin-only).
func (s *Server) toggleVolumeBackup(w http.ResponseWriter, r *http.Request) {
	s.panelBackupSchedule(w, r, "volume", "enabled")
}

// runVolumeBackupNow triggers an immediate backup run (admin-only). The run is
// async on a detached context; the outcome is recorded on the row's last_status.
func (s *Server) runVolumeBackupNow(w http.ResponseWriter, r *http.Request) {
	s.panelBackupSchedule(w, r, "volume", "run")
}

// restoreVolumeBackup restores a stored object into the volume (admin-only). The
// app is quiesced (scale 0), the volume overwritten, then the app scaled back.
func (s *Server) restoreVolumeBackup(w http.ResponseWriter, r *http.Request) {
	c, vb, ok := s.loadVolumeBackupChain(w, r)
	if !ok {
		return
	}
	key := strings.TrimSpace(r.FormValue("key"))
	if key == "" {
		s.flashErrT(w, r, "flash.err.key_required")
		return
	}
	if s.volumeSvc == nil {
		s.flashErrT(w, r, "flash.err.backups_unavailable")
		return
	}
	if err := s.volumeSvc.StartRestore(vb.ID, key, 30*time.Minute); err != nil {
		logFrom(r).Info("volume backup restore refused", "err", err, "vb_id", vb.ID)
		s.flashErrT(w, r, "flash.err.backup_running")
		return
	}
	logFrom(r).Info("volume backup restore started", "vb_id", vb.ID, "key", key)
	s.flashOK(w, r, "flash.ok.restore_started")
	http.Redirect(w, r, appURL(c)+"?tab=settings#s-vol", http.StatusSeeOther)
}

// volumeBackupObjects renders the stored objects of a backup config (HTMX partial, admin-only).
func (s *Server) volumeBackupObjects(w http.ResponseWriter, r *http.Request) {
	c, vb, ok := s.loadVolumeBackupChain(w, r)
	if !ok {
		return
	}
	if s.volumeSvc == nil {
		http.Error(w, "backups unavailable", http.StatusServiceUnavailable)
		return
	}
	objs, err := s.volumeSvc.ListObjects(r.Context(), vb.ID)
	if err != nil {
		logFrom(r).Error("volumeBackupObjects: list failed", "err", err, "vb_id", vb.ID)
		http.Error(w, "failed to list backups", http.StatusInternalServerError)
		return
	}
	render(w, r, http.StatusOK, templates.VolumeBackupObjects(appURL(c), vb.ID, objs))
}

// downloadVolumeBackup streams a stored backup object to the client (admin-only).
func (s *Server) downloadVolumeBackup(w http.ResponseWriter, r *http.Request) {
	_, vb, ok := s.loadVolumeBackupChain(w, r)
	if !ok {
		return
	}
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	if key == "" {
		http.Error(w, "key is required", http.StatusBadRequest)
		return
	}
	if s.volumeSvc == nil {
		http.Error(w, "backups unavailable", http.StatusServiceUnavailable)
		return
	}
	rc, err := s.volumeSvc.OpenObject(r.Context(), vb.ID, key)
	if err != nil {
		logFrom(r).Error("downloadVolumeBackup: open failed", "err", err, "vb_id", vb.ID, "key", key)
		http.Error(w, "failed to download backup", http.StatusInternalServerError)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", "attachment; filename="+path.Base(key))
	if _, err := io.Copy(w, rc); err != nil {
		logFrom(r).Error("downloadVolumeBackup: copy failed", "err", err, "vb_id", vb.ID, "key", key)
	}
}
