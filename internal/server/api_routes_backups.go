package server

import "github.com/go-chi/chi/v5"

func (s *Server) mountStockBackups(r chi.Router) {
	r.Get("/backups", s.apiListBackups)
	r.Post("/backups/{kind}/{backupID}/run", s.apiBackupNow)
	r.Get("/backups/schedules/{kind}/{resourceID}", s.apiBackupSchedule("inspect"))
	r.Post("/backups/schedules/preview", s.apiBackupSchedule("preview"))
	r.Post("/backups/schedules", s.apiBackupSchedule("create"))
	r.Put("/backups/schedules/{kind}/{resourceID}/enabled", s.apiBackupSchedule("enabled"))
	r.Post("/backups/schedules/{kind}/{resourceID}/delete", s.apiBackupSchedule("delete"))
	r.Get("/backups/schedules/operations/{operationID}", s.apiBackupSchedule("receipt"))
	r.Get("/backup-destinations", s.apiDestinationViews)
	r.Get("/backup-destinations/{resourceID}", s.apiDestinationViews)
	r.Post("/backup-destinations/preview", s.apiPreviewDestination)
	r.Post("/backup-destinations", s.apiApplyDestination)
	r.Post("/backup-destinations/{resourceID}/delete", s.apiDeleteDestination)
}

func (s *Server) mountStockStateBackups(r chi.Router) {
	r.Get("/state-backup", linkRead(s.stateBackupAPI.Overview))
	r.Get("/state-backup/runs/{id}", s.apiStateBackupStatus)
	r.Post("/state-backup/runs", s.apiStateBackupStart)
	r.Put("/state-backup/settings", s.apiStateBackupSettings)
	r.Put("/state-backup/enabled", s.apiStateBackupEnabled)
	r.Put("/state-backup/target", s.apiStateBackupTarget)
}
