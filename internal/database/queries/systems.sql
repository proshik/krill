-- name: CreateSystem :one
INSERT INTO systems (environment_id, name) VALUES ($1, $2) RETURNING *;

-- name: GetSystem :one
SELECT * FROM systems WHERE id = $1;

-- name: ListSystemsByEnvironment :many
SELECT * FROM systems WHERE environment_id = $1 ORDER BY lower(name), id;

-- name: RenameSystem :exec
UPDATE systems SET name = $2 WHERE id = $1;

-- name: DeleteSystem :exec
DELETE FROM systems WHERE id = $1;

-- name: ListSystemMembersByEnvironment :many
SELECT m.application_id, m.system_id
FROM system_members m JOIN systems s ON s.id = m.system_id
WHERE s.environment_id = $1;

-- name: SetAppSystem :exec
INSERT INTO system_members (application_id, system_id) VALUES ($1, $2)
ON CONFLICT (application_id) DO UPDATE SET system_id = EXCLUDED.system_id;

-- name: RemoveAppFromSystem :exec
DELETE FROM system_members WHERE application_id = $1;

-- name: CountResourcesByInstance :one
-- Everything a server hosts that Krill models: logical databases and buckets
-- (org-wide, across environments), for the "shared" badge.
SELECT (SELECT count(*) FROM logical_databases ld WHERE ld.instance_id = $1)
     + (SELECT count(*) FROM s3_buckets b WHERE b.instance_id = $1) AS total;

-- name: SearchSystemsByOrg :many
-- The command palette's system search, as SearchS3BucketsByOrg.
SELECT s.id, s.name, s.environment_id
FROM systems s
JOIN environments e ON e.id = s.environment_id
JOIN projects p ON p.id = e.project_id
WHERE p.organization_id = @organization_id
  AND s.name ILIKE @pattern
ORDER BY s.name, s.id
LIMIT @max_rows;

-- name: LockSystemProject :one
SELECT p.id FROM projects p JOIN environments e ON e.project_id = p.id
WHERE p.organization_id = @org_id AND e.id = @environment_id
FOR SHARE OF p;

-- name: LockSystemEnvironment :one
SELECT id FROM environments WHERE id = @environment_id AND project_id = @project_id FOR UPDATE;

-- name: LockSystemApplications :many
SELECT id FROM applications WHERE environment_id = $1 ORDER BY id FOR SHARE;

-- name: RemoveSystemMembership :exec
DELETE FROM system_members WHERE application_id = $1 AND system_id = $2;

-- name: AgentSystems :one
WITH scope AS (
    SELECT e.id FROM environments e JOIN projects p ON p.id = e.project_id
    WHERE e.id = @environment_id AND p.organization_id = @org_id
), apps AS (
    SELECT a.id FROM applications a JOIN scope e ON e.id = a.environment_id
), groups AS (
    SELECT s.id, s.name, coalesce(jsonb_agg(a.id ORDER BY a.id) FILTER (WHERE a.id IS NOT NULL), '[]') AS app_ids
    FROM systems s JOIN scope e ON e.id = s.environment_id
    LEFT JOIN system_members m ON m.system_id = s.id LEFT JOIN apps a ON a.id = m.application_id
    GROUP BY s.id, s.name
)
SELECT jsonb_build_object(
    'environment_id', scope.id,
    'groups', coalesce((SELECT jsonb_agg(to_jsonb(groups) ORDER BY id) FROM groups), '[]'),
    'application_ids', coalesce((SELECT jsonb_agg(id ORDER BY id) FROM apps), '[]')
)::jsonb AS snapshot FROM scope;

-- name: AgentTopology :one
WITH scope_projects AS (
    SELECT p.id, p.name FROM projects p WHERE p.organization_id = @org_id
    AND (@project_filter::bigint = 0 OR p.id = @project_filter)
), scope_envs AS (
    SELECT e.id, e.name, e.project_id FROM environments e JOIN scope_projects p ON p.id = e.project_id
    WHERE @environment_filter::bigint = 0 OR e.id = @environment_filter
), apps AS (
    SELECT a.id, a.environment_id, a.name, a.env_text, a.placement_mode, a.placement_nodes
    FROM applications a JOIN scope_envs e ON e.id = a.environment_id
), servers AS (
    SELECT d.id, d.name, d.app_name, d.engine, d.node_hostname FROM db_instances d WHERE d.organization_id = @org_id
), databases AS (
    SELECT l.id, l.name, l.db_name, l.environment_id, l.instance_id FROM logical_databases l
    JOIN scope_envs e ON e.id = l.environment_id JOIN servers s ON s.id = l.instance_id
), buckets AS (
    SELECT b.id, b.name, b.environment_id, b.instance_id FROM s3_buckets b
    JOIN scope_envs e ON e.id = b.environment_id JOIN servers s ON s.id = b.instance_id
), groups AS (
    SELECT s.id, s.name, s.environment_id,
           coalesce(jsonb_agg(a.id ORDER BY a.id) FILTER (WHERE a.id IS NOT NULL), '[]') AS app_ids
    FROM systems s JOIN scope_envs e ON e.id = s.environment_id
    LEFT JOIN system_members m ON m.system_id = s.id
    LEFT JOIN apps a ON a.id = m.application_id AND a.environment_id = s.environment_id
    GROUP BY s.id, s.name, s.environment_id
), db_links AS (
    SELECT l.application_id, l.logical_database_id, l.instance_id
    FROM app_db_links l JOIN apps a ON a.id = l.application_id
    LEFT JOIN databases d ON d.id = l.logical_database_id
    LEFT JOIN servers s ON s.id = l.instance_id
    WHERE d.id IS NOT NULL OR (l.logical_database_id IS NULL AND s.id IS NOT NULL)
), bucket_links AS (
    SELECT l.application_id, l.bucket_id FROM app_bucket_links l
    JOIN apps a ON a.id = l.application_id JOIN buckets b ON b.id = l.bucket_id
)
SELECT jsonb_build_object(
    'projects', coalesce((SELECT jsonb_agg(to_jsonb(p) ORDER BY p.id) FROM scope_projects p
                         WHERE @environment_filter = 0 OR EXISTS (SELECT 1 FROM scope_envs e WHERE e.project_id = p.id)), '[]'),
    'environments', coalesce((SELECT jsonb_agg(to_jsonb(e) ORDER BY e.id) FROM scope_envs e), '[]'),
    'applications', coalesce((SELECT jsonb_agg(to_jsonb(a) ORDER BY a.id) FROM apps a), '[]'),
    'groups', coalesce((SELECT jsonb_agg(to_jsonb(g) ORDER BY g.id) FROM groups g), '[]'),
    'servers', coalesce((SELECT jsonb_agg(to_jsonb(s) ORDER BY s.id) FROM servers s), '[]'),
    'databases', coalesce((SELECT jsonb_agg(to_jsonb(d) ORDER BY d.id) FROM databases d), '[]'),
    'buckets', coalesce((SELECT jsonb_agg(to_jsonb(b) ORDER BY b.id) FROM buckets b), '[]'),
    'db_links', coalesce((SELECT jsonb_agg(to_jsonb(l) ORDER BY l.application_id, l.logical_database_id, l.instance_id) FROM db_links l), '[]'),
    'bucket_links', coalesce((SELECT jsonb_agg(to_jsonb(l) ORDER BY l.application_id, l.bucket_id) FROM bucket_links l), '[]')
)::jsonb AS snapshot
WHERE (@project_filter = 0 OR EXISTS (SELECT 1 FROM scope_projects))
  AND (@environment_filter = 0 OR EXISTS (SELECT 1 FROM scope_envs));
