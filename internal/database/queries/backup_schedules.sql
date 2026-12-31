-- name: GetBackupScheduleSource :one
SELECT * FROM backup_schedule_sources WHERE kind = $1 AND source_id = $2 AND org_id = $3 AND valid;

-- name: GetScopedBackupSchedule :one
SELECT c.*, s.org_id, s.project_id, s.env_id, s.app_id, s.project_name, s.env_name, s.source_name, s.suffix, s.owner_id, s.owner_name,
       d.bucket, d.name AS destination_name, d.xmin::text AS destination_revision
FROM backup_schedule_settings c
JOIN backup_schedule_sources s ON s.kind = c.kind AND s.source_id = c.source_id
JOIN destinations d ON d.id = c.destination_id AND d.organization_id = s.org_id
WHERE c.kind = $1 AND c.id = $2 AND s.org_id = $3 AND s.valid;

-- name: BackupScheduleScopes :many
SELECT c.kind, c.id, c.source_id, c.destination_id, c.prefix, c.requested_prefix, s.suffix, d.bucket
FROM backup_schedule_settings c
JOIN backup_schedule_sources s ON s.kind = c.kind AND s.source_id = c.source_id
JOIN destinations d ON d.id = c.destination_id;

-- name: BackupScheduleRuntime :one
SELECT c.schedule_generation, c.enabled, c.schedule, c.requested_prefix, c.prefix, d.bucket, s.suffix
FROM backup_schedule_settings c
JOIN backup_schedule_sources s ON s.kind = c.kind AND s.source_id = c.source_id
JOIN destinations d ON d.id = c.destination_id AND d.organization_id = s.org_id
WHERE c.kind = $1 AND c.id = $2 AND s.valid;

-- name: LockBackupScheduleDestination :one
SELECT id, bucket, name, xmin::text AS revision FROM destinations WHERE id = $1 AND organization_id = $2 FOR SHARE;

-- name: LockBackupSchedulePolicy :exec
SELECT pg_advisory_xact_lock(188184, 83);

-- name: SaveBackupSchedulePreview :exec
INSERT INTO backup_schedule_previews (id, org_id, actor, proof, action, kind, source_id, destination_id, prefix, plan, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11);

-- name: LockBackupSchedulePreview :one
SELECT * FROM backup_schedule_previews WHERE id = $1 AND org_id = $2 AND actor = $3 FOR UPDATE;

-- name: ReadBackupSchedulePreview :one
SELECT receipt, expires_at FROM backup_schedule_previews WHERE id = $1 AND org_id = $2 AND actor = $3;

-- name: FinishBackupSchedulePreview :exec
UPDATE backup_schedule_previews SET receipt = $2 WHERE id = $1;

-- name: ClearExpiredBackupSchedulePreviews :exec
DELETE FROM backup_schedule_previews WHERE expires_at < clock_timestamp() - interval '1 day';

-- name: InvalidateBackupSchedulePreviews :exec
DELETE FROM backup_schedule_previews WHERE org_id = $1 AND action = 'create' AND kind = $2 AND source_id = $3
 AND prefix = $4 AND receipt IS NULL;
