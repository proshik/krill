-- name: CreateDestination :one
INSERT INTO destinations (organization_id, name, endpoint, bucket, region, access_key, secret_key)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING id, organization_id, name, endpoint, bucket, region, access_key, secret_key, created_at;

-- name: GetDestination :one
SELECT id, organization_id, name, endpoint, bucket, region, access_key, secret_key, created_at
FROM destinations WHERE id = $1;

-- name: ListDestinationsByOrg :many
SELECT id, organization_id, name, endpoint, bucket, region, access_key, secret_key, created_at
FROM destinations WHERE organization_id = $1 ORDER BY name;

-- name: DeleteDestination :exec
DELETE FROM destinations WHERE id = $1;

-- name: CountDestinationsByName :one
SELECT count(*) FROM destinations WHERE organization_id = $1 AND name = $2;

-- name: CountBackupsByDestination :one
-- Every kind of backup that keeps a storage from being deleted (all three
-- reference it ON DELETE RESTRICT).
SELECT (SELECT count(*) FROM backups b WHERE b.destination_id = $1)
     + (SELECT count(*) FROM volume_backups vb WHERE vb.destination_id = $1)
     + (SELECT count(*) FROM bucket_backups bb WHERE bb.destination_id = $1) AS total;

-- name: LockOrgDestination :one
SELECT * FROM destinations WHERE organization_id = $1 AND id = $2 FOR UPDATE;

-- name: DeleteOrgDestination :one
DELETE FROM destinations WHERE organization_id = $1 AND id = $2 RETURNING id;

-- name: DestinationCatalog :many
SELECT sqlc.embed(destinations),
    (SELECT count(*) FROM backups b WHERE b.destination_id = destinations.id) AS databases,
    (SELECT count(*) FROM volume_backups b WHERE b.destination_id = destinations.id) AS volumes,
    (SELECT count(*) FROM bucket_backups b WHERE b.destination_id = destinations.id) AS buckets,
    (EXISTS (SELECT 1 FROM backups b JOIN logical_databases l ON l.id = b.logical_database_id
             JOIN db_instances i ON i.id = l.instance_id JOIN environments e ON e.id = l.environment_id
             JOIN projects p ON p.id = e.project_id WHERE b.destination_id = destinations.id
             AND (p.organization_id <> destinations.organization_id OR i.organization_id <> destinations.organization_id))
    OR EXISTS (SELECT 1 FROM volume_backups b JOIN app_volumes v ON v.id = b.app_volume_id
               JOIN applications a ON a.id = v.application_id JOIN environments e ON e.id = a.environment_id
               JOIN projects p ON p.id = e.project_id WHERE b.destination_id = destinations.id
               AND p.organization_id <> destinations.organization_id)
    OR EXISTS (SELECT 1 FROM bucket_backups b JOIN s3_buckets k ON k.id = b.bucket_id
               JOIN db_instances i ON i.id = k.instance_id JOIN environments e ON e.id = k.environment_id
               JOIN projects p ON p.id = e.project_id WHERE b.destination_id = destinations.id
               AND (p.organization_id <> destinations.organization_id OR i.organization_id <> destinations.organization_id)))::boolean AS foreign_reference
FROM destinations
WHERE destinations.organization_id = sqlc.arg(org_id)
    AND (sqlc.arg(resource_id)::bigint = 0 OR destinations.id = sqlc.arg(resource_id)::bigint)
    AND (sqlc.arg(destination_name)::text = '' OR destinations.name = sqlc.arg(destination_name)::text)
ORDER BY destinations.name;

-- name: DestinationReadGrantLive :one
WITH grant_rows AS MATERIALIZED (
    SELECT t.expires_at
    FROM api_tokens t
    JOIN members m ON m.user_id = t.user_id AND m.organization_id = t.org_id
    WHERE t.id = sqlc.arg(token_id) AND t.user_id = sqlc.arg(user_id)
        AND t.org_id = sqlc.arg(org_id) AND t.level = sqlc.arg(token_level)
        AND m.role IN ('owner', 'admin', 'member')
    FOR SHARE OF t, m
)
SELECT EXISTS (SELECT 1 FROM grant_rows WHERE expires_at IS NULL OR expires_at > clock_timestamp());
