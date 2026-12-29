-- name: CreateDBLink :one
INSERT INTO app_db_links (application_id, logical_database_id, instance_id, var_name, scheme, field)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id, application_id, logical_database_id, instance_id, var_name, scheme, field, created_at;

-- name: GetDBLink :one
SELECT id, application_id, logical_database_id, instance_id, var_name, scheme, field, created_at
FROM app_db_links WHERE id = $1;

-- name: ListDBLinksByApplication :many
SELECT id, application_id, logical_database_id, instance_id, var_name, scheme, field, created_at
FROM app_db_links WHERE application_id = $1 ORDER BY var_name;

-- name: AgentDBLinks :many
SELECT a.id AS app_id, l.id AS link_id, l.var_name, l.field, l.scheme,
       l.logical_database_id, ld.name AS database_name, di.id AS server_id, di.name AS server_name
FROM projects p
JOIN environments e ON e.project_id = p.id
JOIN applications a ON a.environment_id = e.id
LEFT JOIN app_db_links l ON l.application_id = a.id
LEFT JOIN logical_databases ld ON ld.id = l.logical_database_id AND ld.environment_id = e.id
LEFT JOIN db_instances di ON di.organization_id = p.organization_id AND
    ((di.id = ld.instance_id AND di.engine = 'postgres') OR
     (di.id = l.instance_id AND di.engine <> 'postgres'))
WHERE p.organization_id = @org_id AND
    ((@by_id::boolean AND a.id = @app_id) OR
     (NOT @by_id::boolean AND p.name = @project_name AND e.name = @env_name AND a.name = @app_name))
ORDER BY a.id, l.var_name;

-- name: LockAppDBLink :one
SELECT id, application_id, logical_database_id, instance_id, var_name, scheme, field, created_at
FROM app_db_links WHERE id = @link_id AND application_id = @app_id FOR UPDATE;

-- name: UnlinkAppDatabase :execrows
DELETE FROM app_db_links WHERE id = @link_id AND application_id = @app_id
    AND var_name = @var_name AND field = @field AND scheme = @scheme
    AND logical_database_id IS NOT DISTINCT FROM sqlc.narg('logical_database_id')::bigint
    AND instance_id IS NOT DISTINCT FROM sqlc.narg('instance_id')::bigint;

-- name: DeleteDBLink :exec
DELETE FROM app_db_links WHERE id = $1;

-- name: ListDBLinksByApplicationIDs :many
-- Batched form for the topology view (one query instead of one per app).
SELECT id, application_id, logical_database_id, instance_id, var_name, scheme, field, created_at
FROM app_db_links WHERE application_id = ANY($1::bigint[]) ORDER BY application_id, var_name;

-- name: ListDBLinkAppNamesByLogicalDatabase :many
-- The apps a logical database is linked into: it cannot be deleted while any
-- link remains (the same rule as buckets).
SELECT DISTINCT a.name
FROM app_db_links l JOIN applications a ON a.id = l.application_id
WHERE l.logical_database_id = $1 ORDER BY a.name;

-- name: ListDBLinkAppNamesByInstance :many
-- The apps linked to a database server, directly or through one of its
-- logical databases: the server cannot be deleted while any link remains.
SELECT DISTINCT a.name
FROM app_db_links l
JOIN applications a ON a.id = l.application_id
LEFT JOIN logical_databases ld ON ld.id = l.logical_database_id
WHERE l.instance_id = @instance_id OR ld.instance_id = @instance_id
ORDER BY a.name;
