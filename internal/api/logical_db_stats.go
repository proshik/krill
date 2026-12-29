package api

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/dbservice"
	"github.com/proshik/krill/internal/secret"
)

type probeTarget struct {
	serverID                                       int64
	appName, superuser, password, dbName, username string
}

// Do not hold grant locks over a remote exec: revocation must be able to
// complete while PostgreSQL is answering. Check both snapshots instead.
func (s *Service) probeTarget(ctx context.Context, id Identity, selector db.AgentLogicalDatabasesParams) (probeTarget, error) {
	var t probeTarget
	err := s.envTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := lockRuntimeGrant(ctx, tx, id); err != nil {
			return err
		}
		rows, err := databaseRows(ctx, db.New(tx), selector)
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `SELECT i.id,i.app_name,i.superuser,i.superuser_password,d.db_name,d.username
 FROM logical_databases d JOIN db_instances i ON i.id=d.instance_id
 JOIN environments e ON e.id=d.environment_id JOIN projects p ON p.id=e.project_id
 WHERE p.organization_id=$1 AND i.organization_id=$1 AND i.engine='postgres'
 AND p.name=$2 AND e.name=$3 AND d.id=$4 AND i.id=$5 FOR SHARE OF p,e,d,i NOWAIT`,
			id.OrgID, selector.ProjectName, selector.EnvName, selector.DatabaseID, rows[0].ServerID).
			Scan(&t.serverID, &t.appName, &t.superuser, &t.password, &t.dbName, &t.username)
		if err != nil {
			return err
		}
		return lockRuntimeGrant(ctx, tx, id)
	})
	if pg, ok := errors.AsType[*pgconn.PgError](err); ctx.Err() != nil || ok && pg.Code == "55P03" {
		return probeTarget{}, Unavailable("PostgreSQL connection statistics unavailable")
	}
	return t, runtimeError(err)
}

func (s *Service) DatabaseStats(ctx context.Context, id Identity, env string, databaseID int64) (dbservice.ConnStats, error) {
	var zero dbservice.ConnStats
	if err := CheckDatabaseOperator(id); err != nil {
		return zero, err
	}
	if databaseID <= 0 {
		return zero, Invalid("expected a positive database ID")
	}
	selector, err := databaseSelector(id, env, databaseID)
	if err != nil {
		return zero, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	target, err := s.probeTarget(ctx, id, selector)
	if err != nil {
		return zero, err
	}
	unavailable := Unavailable("PostgreSQL connection statistics unavailable")
	if s.connectionStats == nil {
		return zero, unavailable
	}
	pw, err := secret.Dec(target.password)
	if err != nil || pw == "" {
		return zero, unavailable
	}
	stats, probeErr := s.connectionStats(ctx,
		dbservice.Instance{AppName: target.appName, Superuser: target.superuser, SuperuserPassword: pw},
		dbservice.LogicalDB{DBName: target.dbName, Username: target.username})
	if ctx.Err() != nil {
		return zero, unavailable
	}
	current, err := s.probeTarget(ctx, id, selector)
	if err != nil {
		return zero, err
	}
	if probeErr != nil || current != target || stats.Max <= 0 {
		return zero, unavailable
	}
	return stats, nil
}
