ALTER TABLE backups ADD COLUMN schedule_generation bigint NOT NULL DEFAULT 0, ADD COLUMN requested_prefix text;
ALTER TABLE volume_backups ADD COLUMN schedule_generation bigint NOT NULL DEFAULT 0, ADD COLUMN requested_prefix text;
ALTER TABLE bucket_backups ADD COLUMN schedule_generation bigint NOT NULL DEFAULT 0, ADD COLUMN requested_prefix text;

CREATE TABLE backup_schedule_previews (
    id text PRIMARY KEY,
    org_id bigint NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    actor text NOT NULL,
    proof text NOT NULL,
    action text NOT NULL,
    kind text NOT NULL,
    source_id bigint NOT NULL,
    destination_id bigint NOT NULL,
    prefix text NOT NULL,
    plan jsonb NOT NULL,
    receipt jsonb,
    expires_at timestamptz NOT NULL
);
CREATE INDEX backup_schedule_previews_expiry ON backup_schedule_previews(expires_at);

CREATE VIEW backup_schedule_sources AS
SELECT 'database'::text AS kind, l.id AS source_id, p.organization_id AS org_id, p.id AS project_id,
       e.id AS env_id, 0::bigint AS app_id, p.name AS project_name, e.name AS env_name,
       l.name AS source_name, (i.app_name || '/' || l.db_name)::text AS suffix, i.id AS owner_id, i.name AS owner_name,
       (p.organization_id = i.organization_id AND i.engine = 'postgres')::boolean AS valid
FROM logical_databases l JOIN db_instances i ON i.id = l.instance_id
JOIN environments e ON e.id = l.environment_id JOIN projects p ON p.id = e.project_id
UNION ALL
SELECT 'volume', v.id, p.organization_id, p.id, e.id, a.id, p.name, e.name,
       v.name, (a.id::text || '-' || v.name)::text, a.id, a.name, true
FROM app_volumes v JOIN applications a ON a.id = v.application_id
JOIN environments e ON e.id = a.environment_id JOIN projects p ON p.id = e.project_id
UNION ALL
SELECT 'bucket', b.id, p.organization_id, p.id, e.id, 0::bigint, p.name, e.name,
       b.name, (i.app_name || '/' || b.name)::text, i.id, i.name,
       (p.organization_id = i.organization_id AND i.engine = 'minio')::boolean
FROM s3_buckets b JOIN db_instances i ON i.id = b.instance_id
JOIN environments e ON e.id = b.environment_id JOIN projects p ON p.id = e.project_id;

CREATE VIEW backup_schedule_settings AS
SELECT 'database'::text AS kind, id, logical_database_id AS source_id, destination_id, schedule, prefix, requested_prefix, retention, enabled, schedule_generation FROM backups
UNION ALL
SELECT 'volume', id, app_volume_id, destination_id, schedule, prefix, requested_prefix, retention, enabled, schedule_generation FROM volume_backups
UNION ALL
SELECT 'bucket', id, bucket_id, destination_id, schedule, prefix, requested_prefix, retention, enabled, schedule_generation FROM bucket_backups;
