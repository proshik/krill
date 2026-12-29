-- name: CreateLogicalDatabase :one
INSERT INTO logical_databases (instance_id, environment_id, name, db_name, username, password)
VALUES ($1, $2, $3, $4, $5, $6) RETURNING *;

-- name: GetLogicalDatabase :one
SELECT * FROM logical_databases WHERE id = $1;

-- name: ListLogicalDatabasesByEnvironment :many
SELECT ld.*, di.name AS instance_name, di.app_name AS instance_app_name,
       di.status AS instance_status, di.image AS instance_image,
       di.node_hostname AS instance_node, di.external_port AS instance_external_port
FROM logical_databases ld
JOIN db_instances di ON di.id = ld.instance_id
WHERE ld.environment_id = $1 ORDER BY ld.created_at;

-- name: SearchLogicalDatabasesByOrg :many
-- The command palette's database search: an organization's logical
-- databases whose name or database name contains the pattern (an ILIKE
-- pattern, % and _ escaped by the caller with a backslash).
SELECT ld.id, ld.name, ld.environment_id
FROM logical_databases ld
JOIN environments e ON e.id = ld.environment_id
JOIN projects p ON p.id = e.project_id
WHERE p.organization_id = @organization_id
  AND (ld.name ILIKE @pattern OR ld.db_name ILIKE @pattern)
ORDER BY ld.name, ld.id
LIMIT @max_rows;

-- name: ListLogicalDatabasesByInstance :many
SELECT ld.*, e.name AS env_name, p.name AS project_name, p.id AS project_id
FROM logical_databases ld
JOIN environments e ON e.id = ld.environment_id
JOIN projects p     ON p.id = e.project_id
WHERE ld.instance_id = $1 ORDER BY ld.created_at;

-- name: AgentLogicalDatabases :many
-- Keep empty environments and unlinked databases. A missing joined parent
-- must be distinguishable from a database with no consumers.
SELECT e.id AS env_id, ld.id AS database_id, ld.name AS database_name,
       di.id AS server_id, di.name AS server_name,
       l.var_name, a.id AS app_id, a.name AS app_name
FROM projects p
JOIN environments e ON e.project_id = p.id
LEFT JOIN logical_databases ld ON ld.environment_id = e.id
    AND (@database_id::bigint = 0 OR ld.id = @database_id)
LEFT JOIN db_instances di ON di.id = ld.instance_id
    AND di.organization_id = p.organization_id AND di.engine = 'postgres'
LEFT JOIN app_db_links l ON l.logical_database_id = ld.id
LEFT JOIN applications a ON a.id = l.application_id AND a.environment_id = e.id
WHERE p.organization_id = @org_id AND p.name = @project_name AND e.name = @env_name
ORDER BY e.id, ld.id, a.id, l.var_name;

-- name: DeleteLogicalDatabase :exec
DELETE FROM logical_databases WHERE id = $1;
