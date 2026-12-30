-- name: CreateDBInstance :one
INSERT INTO db_instances (organization_id, engine, name, app_name, image, superuser, superuser_password, external_port, node_hostname, console_external_port)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING *;

-- name: GetDBInstance :one
SELECT * FROM db_instances WHERE id = $1;

-- name: ListDBInstancesByOrg :many
SELECT * FROM db_instances WHERE organization_id = $1 ORDER BY created_at;

-- name: UpdateDBInstanceStatus :exec
UPDATE db_instances SET status = $2, updated_at = now() WHERE id = $1;

-- name: UpdateDBInstanceImage :exec
UPDATE db_instances SET image = $2, updated_at = now() WHERE id = $1;

-- name: SetDBInstanceNode :exec
UPDATE db_instances SET node_hostname = $2, updated_at = now() WHERE id = $1;

-- name: DeleteDBInstance :exec
DELETE FROM db_instances WHERE id = $1;

-- name: CountDBInstancesByExternalPort :one
-- Checks BOTH host-published columns: external_port and console_external_port
-- share the same host port namespace (both are socat-proxied on the manager),
-- so a candidate port must not collide with either.
SELECT count(*) FROM db_instances WHERE external_port = $1 OR console_external_port = $1;

-- name: CountLogicalDatabasesByInstance :one
SELECT count(*) FROM logical_databases WHERE instance_id = $1;

-- name: ListDBInstancesByNodeHostname :many
SELECT id, organization_id, name, engine, node_hostname FROM db_instances WHERE node_hostname = $1 ORDER BY name;

-- name: UpdateDBInstanceExternalPort :exec
UPDATE db_instances SET external_port = $2 WHERE id = $1;

-- name: UpdateDBInstanceConsolePort :exec
UPDATE db_instances SET console_external_port = $2 WHERE id = $1;

-- name: CountOtherDBInstancesByExternalPort :one
-- Same both-columns check as CountDBInstancesByExternalPort, excluding the
-- instance's own row (an edit must not conflict with itself).
SELECT count(*) FROM db_instances WHERE (external_port = $1 OR console_external_port = $1) AND id <> $2;

-- name: ResetMigratingInstances :exec
-- Boot sweep: a control-plane restart kills the in-process migration job,
-- leaving rows stuck at 'migrating' (the oplock is in-memory). 'error' is
-- honest: the job died mid-copy and the service was left scaled to 0.
UPDATE db_instances SET status = 'error', updated_at = now() WHERE status = 'migrating';

-- name: CountMigratingDBInstances :one
-- Database instances whose volume is being moved to another node. Restarting
-- Krill mid-move would abort it.
SELECT count(*) FROM db_instances WHERE status = 'migrating';

-- name: ListDBInstanceIDsByOrg :many
SELECT id FROM db_instances WHERE organization_id = $1 ORDER BY id;

-- name: AgentDBInstances :many
SELECT i.id, i.name, i.engine, i.image, i.app_name, i.node_hostname, i.status,
       (i.external_port IS NOT NULL OR i.console_external_port IS NOT NULL) AS published
FROM db_instances i
WHERE i.organization_id = @org_id AND i.id > @after_id
AND (sqlc.arg(instance_id)::bigint = 0 OR i.id = sqlc.arg(instance_id))
ORDER BY i.id LIMIT 101;

-- name: AgentDBInstanceConsumers :many
WITH target AS (
    SELECT i.id, i.engine, i.organization_id FROM db_instances i WHERE i.id = @instance_id AND i.organization_id = @org_id
), resources AS (
    SELECT 'database'::text AS kind, d.id, d.name, e.id AS env_id, p.id AS project_id
    FROM target t JOIN logical_databases d ON d.instance_id = t.id AND t.engine = 'postgres'
    JOIN environments e ON e.id = d.environment_id JOIN projects p ON p.id = e.project_id AND p.organization_id = t.organization_id
    UNION ALL
    SELECT 'bucket'::text AS kind, b.id, b.name, e.id AS env_id, p.id AS project_id
    FROM target t JOIN s3_buckets b ON b.instance_id = t.id AND t.engine = 'minio'
    JOIN environments e ON e.id = b.environment_id JOIN projects p ON p.id = e.project_id AND p.organization_id = t.organization_id
), linked AS (
    SELECT l.application_id, r.env_id FROM resources r
    JOIN app_db_links l ON l.logical_database_id = r.id AND r.kind = 'database'
    UNION ALL
    SELECT l.application_id, r.env_id FROM resources r
    JOIN app_bucket_links l ON l.bucket_id = r.id AND r.kind = 'bucket'
    UNION ALL
    SELECT l.application_id, 0::bigint AS env_id FROM target t
    JOIN app_db_links l ON l.instance_id = t.id AND t.engine IN ('redis','valkey','dragonfly','minio')
)
SELECT * FROM resources
UNION
SELECT 'app'::text AS kind, a.id, a.name, e.id AS env_id, p.id AS project_id FROM linked l
JOIN applications a ON a.id = l.application_id AND (l.env_id = 0 OR a.environment_id = l.env_id)
JOIN environments e ON e.id = a.environment_id JOIN projects p ON p.id = e.project_id AND p.organization_id = @org_id
ORDER BY kind, id LIMIT 101;

-- name: AgentCreateDBInstance :one
INSERT INTO db_instances (organization_id, engine, name, app_name, image, superuser, superuser_password, node_hostname)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (organization_id, name) DO NOTHING RETURNING *;

-- name: AgentFindDBInstanceByName :one
SELECT * FROM db_instances WHERE organization_id = $1 AND name = $2 FOR SHARE;

-- name: GetDBInstanceAssignment :one
SELECT * FROM db_instance_assignments WHERE instance_id = $1;

-- name: CreateDBInstanceAssignment :exec
INSERT INTO db_instance_assignments (instance_id, node_id, hostname, selection, image) VALUES ($1, $2, $3, $4, $5);

-- name: MarkDBInstanceInitialized :exec
UPDATE db_instance_assignments SET initialized = true WHERE instance_id = $1;

-- name: GetDBInstanceOperation :one
SELECT * FROM db_instance_operations WHERE instance_id = $1 AND request_id = $2;

-- name: LatestDBInstanceOperation :one
SELECT * FROM db_instance_operations WHERE instance_id = $1 ORDER BY created_at DESC, request_id DESC LIMIT 1;

-- name: InsertDBInstanceOperation :one
INSERT INTO db_instance_operations (instance_id, request_id, action, revision, state) VALUES ($1, $2, $3, $4, 'accepted') RETURNING *;

-- name: FinishDBInstanceOperation :one
UPDATE db_instance_operations SET state = $3, reason = $4 WHERE instance_id = $1 AND request_id = $2 RETURNING *;
