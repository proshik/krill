package api

import (
	"context"

	"github.com/jackc/pgx/v5"
)

func lockScheduleSource(ctx context.Context, tx pgx.Tx, org int64, kind string, id int64) error {
	var query string
	switch kind {
	case BackupDatabase:
		query = `SELECT l.id FROM logical_databases l JOIN db_instances i ON i.id=l.instance_id AND i.engine='postgres'
		JOIN environments e ON e.id=l.environment_id JOIN projects p ON p.id=e.project_id AND p.organization_id=i.organization_id
		WHERE p.organization_id=$1 AND l.id=$2 FOR SHARE OF l,i,e,p`
	case BackupVolume:
		query = `SELECT v.id FROM app_volumes v JOIN applications a ON a.id=v.application_id
		JOIN environments e ON e.id=a.environment_id JOIN projects p ON p.id=e.project_id
		WHERE p.organization_id=$1 AND v.id=$2 FOR SHARE OF v,a,e,p`
	case BackupBucket:
		query = `SELECT b.id FROM s3_buckets b JOIN db_instances i ON i.id=b.instance_id AND i.engine='minio'
		JOIN environments e ON e.id=b.environment_id JOIN projects p ON p.id=e.project_id AND p.organization_id=i.organization_id
		WHERE p.organization_id=$1 AND b.id=$2 FOR SHARE OF b,i,e,p`
	default:
		return invalidSchedule()
	}
	var locked int64
	return tx.QueryRow(ctx, query, org, id).Scan(&locked)
}
