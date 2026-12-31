package api

import (
	"context"

	"github.com/proshik/krill/internal/dbservice"
)

type connectionStats func(context.Context, dbservice.Instance, dbservice.LogicalDB) (dbservice.ConnStats, error)

func (s *Service) SetConnectionStats(read connectionStats) { s.connectionStats = read }

type dataServices struct {
	connectionStats connectionStats
	prov            Provisioner // creating operations; nil answers unavailable
	backups         Backups
	dbInstances     *dbservice.Service
	destinations    *DestinationService
	backupSchedules *BackupScheduleService
}

// SetBackups wires the backup services ListBackups and BackupNow use.
func (s *Service) SetBackups(b Backups) { s.backups = b }

func (s *Service) SetDBInstanceService(svc *dbservice.Service) { s.dbInstances = svc }
