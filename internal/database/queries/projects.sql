-- name: CreateProject :one
WITH owner_org AS MATERIALIZED (
    SELECT o.id FROM organizations o WHERE o.id = sqlc.arg(organization_id) FOR NO KEY UPDATE
)
INSERT INTO projects (organization_id, name, slug, description)
SELECT id, sqlc.arg(name)::text, sqlc.arg(slug)::text, sqlc.arg(description)::text FROM owner_org RETURNING *;

-- name: GetProject :one
SELECT * FROM projects WHERE id = $1;

-- name: ListProjects :many
SELECT * FROM projects WHERE organization_id = $1 ORDER BY created_at;

-- name: ListProjectsWithCounts :many
-- One aggregate query for the org dashboard (replaces a 2N+1 per-project count
-- loop). DISTINCT on environments because the app join multiplies env rows.
SELECT p.id, p.organization_id, p.name, p.slug, p.description, p.created_at,
       count(DISTINCT e.id) AS env_count,
       count(a.id)          AS app_count
FROM projects p
LEFT JOIN environments e ON e.project_id = p.id
LEFT JOIN applications a ON a.environment_id = e.id
WHERE p.organization_id = $1
GROUP BY p.id
ORDER BY p.created_at;

-- name: DeleteProject :exec
DELETE FROM projects WHERE id = $1;

-- name: UpdateProjectName :exec
WITH owner_org AS MATERIALIZED (
    SELECT o.id FROM organizations o JOIN projects p ON p.organization_id = o.id
    WHERE p.id = $1 FOR NO KEY UPDATE OF o
)
UPDATE projects p SET name = $2 FROM owner_org o
WHERE p.id = $1 AND p.organization_id = o.id;

-- name: CountEnvironments :one
SELECT count(*) FROM environments WHERE project_id = $1;

-- name: LockWorkspaceOrganization :one
SELECT id FROM organizations WHERE id = $1 FOR NO KEY UPDATE;

-- name: LockWorkspaceProject :one
SELECT p.id, p.name, p.slug, p.xmin::text AS row_version
FROM projects p WHERE p.organization_id = @org_id AND p.id = @project_id FOR NO KEY UPDATE;

-- name: CreateWorkspaceProject :one
INSERT INTO projects (organization_id, name, slug, description)
VALUES ($1, $2, $3, $4) ON CONFLICT (organization_id, slug) DO NOTHING RETURNING id;

-- name: WorkspaceProjectBySlug :one
SELECT id, name, description FROM projects WHERE organization_id = $1 AND slug = $2;

-- name: WorkspaceProjectNameTaken :one
SELECT EXISTS (SELECT 1 FROM projects
               WHERE organization_id = @org_id AND name = @name AND id <> @except_id);

-- name: WorkspaceCatalog :one
WITH selected AS MATERIALIZED (
    SELECT p.id, p.name, p.slug, p.xmin::text AS row_version
    FROM projects p WHERE p.organization_id = @org_id
      AND (@project_id::bigint = 0 OR p.id = @project_id)
), envs AS (
    SELECT e.id, e.project_id, e.name, e.slug,
        jsonb_build_object('running', a.running, 'idle', a.idle, 'deploying', a.deploying,
                           'error', a.failed, 'unknown', a.total-a.running-a.idle-a.deploying-a.failed) AS app_statuses,
        a.total AS applications,
        (SELECT count(*) FROM systems s WHERE s.environment_id = e.id) AS systems,
        (SELECT count(*) FROM logical_databases d JOIN db_instances i ON i.id = d.instance_id
         WHERE d.environment_id = e.id AND i.organization_id = @org_id) AS databases,
        (SELECT count(*) FROM s3_buckets b JOIN db_instances i ON i.id = b.instance_id
         WHERE b.environment_id = e.id AND i.organization_id = @org_id) AS buckets
    FROM environments e JOIN selected p ON p.id = e.project_id
    CROSS JOIN LATERAL (
        SELECT count(*) AS total, count(*) FILTER (WHERE status = 'running') AS running,
               count(*) FILTER (WHERE status = 'idle') AS idle, count(*) FILTER (WHERE status = 'deploying') AS deploying,
               count(*) FILTER (WHERE status = 'error') AS failed
        FROM applications WHERE environment_id = e.id
    ) a
)
SELECT (SELECT COALESCE(jsonb_agg(to_jsonb(p) || jsonb_build_object('environments',
          (SELECT COALESCE(jsonb_agg(to_jsonb(e) ORDER BY e.id), '[]'::jsonb) FROM envs e WHERE e.project_id = p.id))
          ORDER BY p.id), '[]'::jsonb) FROM selected p)::jsonb AS catalog
WHERE @project_id::bigint = 0 OR EXISTS (SELECT 1 FROM selected);

-- name: WorkspaceSearch :one
WITH selected AS MATERIALIZED (
    SELECT p.id, p.name FROM projects p WHERE p.organization_id = @org_id
      AND (@project_id::bigint = 0 OR p.id = @project_id)
), envs AS MATERIALIZED (
    SELECT e.id, e.project_id, e.name, p.name AS project_name
    FROM environments e JOIN selected p ON p.id = e.project_id
), servers AS MATERIALIZED (
    SELECT id, name FROM db_instances WHERE organization_id = @org_id
), databases AS (
    SELECT d.id, d.name, d.instance_id, e.project_id, e.id AS environment_id,
           ARRAY[e.project_name, e.name, d.name] AS path FROM logical_databases d
    JOIN envs e ON e.id = d.environment_id JOIN servers i ON i.id = d.instance_id
), buckets AS (
    SELECT b.id, b.name, b.instance_id, e.project_id, e.id AS environment_id,
           ARRAY[e.project_name, e.name, b.name] AS path FROM s3_buckets b
    JOIN envs e ON e.id = b.environment_id JOIN servers i ON i.id = b.instance_id
), candidates (kind, id, name, project_id, environment_id, server_id, path) AS (
    SELECT 'project', id, name, id, 0::bigint, 0::bigint, ARRAY[name] FROM selected
    UNION ALL SELECT 'environment', id, name, project_id, id, 0::bigint, ARRAY[project_name, name] FROM envs
    UNION ALL SELECT 'app', a.id, a.name, e.project_id, e.id, 0::bigint, ARRAY[e.project_name, e.name, a.name]
        FROM applications a JOIN envs e ON e.id = a.environment_id
    UNION ALL SELECT 'system', s.id, s.name, e.project_id, e.id, 0::bigint, ARRAY[e.project_name, e.name, s.name]
        FROM systems s JOIN envs e ON e.id = s.environment_id
    UNION ALL SELECT 'logical_database', id, name, project_id, environment_id, instance_id, path FROM databases
    UNION ALL SELECT 'bucket', id, name, project_id, environment_id, instance_id, path FROM buckets
    UNION ALL SELECT 'database_server', i.id, i.name, 0::bigint, 0::bigint, 0::bigint, ARRAY[i.name]
        FROM servers i WHERE @project_id::bigint = 0
          OR EXISTS (SELECT 1 FROM databases d WHERE d.instance_id = i.id)
          OR EXISTS (SELECT 1 FROM buckets b WHERE b.instance_id = i.id)
), matches AS (
    SELECT c.*, row_number() OVER (PARTITION BY kind ORDER BY lower(name), id) AS rank
    FROM candidates c WHERE @pattern::text <> '' AND name ILIKE @pattern
)
SELECT (SELECT COALESCE(jsonb_agg(to_jsonb(m) - 'rank' ORDER BY m.kind, m.rank), '[]'::jsonb)
        FROM matches m WHERE m.rank <= 32)::jsonb AS matches
WHERE @project_id::bigint = 0 OR EXISTS (SELECT 1 FROM selected);
