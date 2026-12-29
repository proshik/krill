package api

type dataServices struct {
	prov    Provisioner // creating operations; nil answers unavailable
	backups Backups
}

// SetBackups wires the backup services ListBackups and BackupNow use.
func (s *Service) SetBackups(b Backups) { s.backups = b }
