package server

import "github.com/go-chi/chi/v5"

func (s *Server) mountStockBackups(r chi.Router) {
	r.Get("/backups", s.apiListBackups)
	r.Post("/backups/{kind}/{backupID}/run", s.apiBackupNow)
}

func (s *Server) mountStockStateBackups(r chi.Router) {
	r.Get("/state-backup", linkRead(s.stateBackupAPI.Overview))
	r.Get("/state-backup/runs/{id}", s.apiStateBackupStatus)
	r.Post("/state-backup/runs", s.apiStateBackupStart)
	r.Put("/state-backup/settings", s.apiStateBackupSettings)
	r.Put("/state-backup/enabled", s.apiStateBackupEnabled)
	r.Put("/state-backup/target", s.apiStateBackupTarget)
}
