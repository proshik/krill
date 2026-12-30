-- name: CreateApplication :one
INSERT INTO applications (environment_id, name, image, tag, domain, port, env_text, source_type, git_url, git_branch, dockerfile_path)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) RETURNING *;

-- name: LockSourceCreationTarget :one
SELECT e.id FROM environments e JOIN projects p ON p.id = e.project_id
WHERE e.id = @env_id AND p.organization_id = @org_id
FOR SHARE OF p, e;

-- name: LockSourceCreationApp :one
SELECT * FROM applications WHERE environment_id = $1 AND name = $2 FOR UPDATE;

-- name: SourceTargets :many
SELECT a.id, a.source_type, a.image, a.tag, a.git_url, a.git_branch, a.dockerfile_path,
       json_build_array(a.id, a.xmin::text, extract(epoch from a.updated_at))::text AS version
FROM projects p JOIN environments e ON e.project_id = p.id
JOIN applications a ON a.environment_id = e.id
WHERE p.organization_id = @org_id AND
    ((@by_id::boolean AND a.id = @app_id) OR
     (NOT @by_id::boolean AND p.name = @project_name AND e.name = @env_name AND a.name = @app_name))
ORDER BY a.id LIMIT 2;

-- name: AutoDeployTargets :many
WITH grant_check AS MATERIALIZED (
    SELECT (@read_token_id::bigint = 0 OR EXISTS (
        SELECT 1 FROM api_tokens t JOIN members m ON m.user_id = t.user_id AND m.organization_id = t.org_id
        WHERE t.id = @read_token_id AND t.user_id = @read_user_id::bigint AND t.org_id = @org_id
          AND t.level = @read_level::text AND m.role IN ('member', 'admin', 'owner')
          AND (t.expires_at IS NULL OR t.expires_at > clock_timestamp())
    ))::boolean AS allowed
)
SELECT g.allowed, COALESCE(target.id, 0)::bigint AS id, COALESCE(target.source_type, '')::text AS source_type,
       COALESCE(target.auto_deploy, false)::boolean AS auto_deploy,
       COALESCE(target.credential_configured, false)::boolean AS credential_configured,
       COALESCE(target.version, '')::text AS version
FROM grant_check g
LEFT JOIN LATERAL (
    SELECT a.id, a.source_type, a.auto_deploy, (a.webhook_secret <> '') AS credential_configured,
           json_build_array(a.id, a.xmin::text, extract(epoch from a.updated_at))::text AS version
    FROM projects p JOIN environments e ON e.project_id = p.id
    JOIN applications a ON a.environment_id = e.id
    WHERE g.allowed AND p.organization_id = @org_id AND
        ((@by_id::boolean AND a.id = @app_id) OR
         (NOT @by_id::boolean AND p.name = @project_name AND e.name = @env_name AND a.name = @app_name))
    ORDER BY a.id LIMIT 2
) target ON true
ORDER BY target.id;

-- name: SourceRowVersion :one
SELECT json_build_array(id, xmin::text, extract(epoch from updated_at))::text AS version
FROM applications WHERE id = $1;

-- Credential deletion can already hold this row and be waiting to clear the locked app binding.
-- name: LockSourceGitHost :one
SELECT host FROM git_credentials WHERE id = $1 AND organization_id = $2 FOR SHARE NOWAIT;

-- name: LockSourceRegistryHost :one
SELECT registry_url FROM registries WHERE id = $1 AND organization_id = $2 FOR SHARE NOWAIT;

-- name: GetApplication :one
SELECT * FROM applications WHERE id = $1;

-- name: ListApplicationsByEnvironment :many
SELECT * FROM applications WHERE environment_id = $1 ORDER BY created_at DESC;

-- name: UpdateApplicationImage :exec
UPDATE applications SET image = $2, tag = $3, updated_at = now() WHERE id = $1;

-- name: UpdateApplicationEnv :exec
UPDATE applications SET env_text = $2, updated_at = now() WHERE id = $1;

-- name: UpdateApplicationStatus :exec
UPDATE applications SET status = $2, updated_at = now() WHERE id = $1;

-- name: UpdateApplicationSource :exec
UPDATE applications SET git_url = $2, git_branch = $3, dockerfile_path = $4, updated_at = now() WHERE id = $1;

-- name: ListApplicationsByEnvironmentIDs :many
SELECT * FROM applications WHERE environment_id = ANY($1::bigint[]) ORDER BY created_at DESC;

-- name: ListAppIndexByEnvironmentIDs :many
-- What the organization-wide index (palette, used-by lists, nodes,
-- monitoring links) needs of each app; never its env or build values.
SELECT id, name, environment_id, status, registry_id, git_credential_id
FROM applications WHERE environment_id = ANY($1::bigint[]) ORDER BY created_at DESC;

-- name: GetApplicationChain :one
SELECT a.id AS app_id, e.id AS env_id, p.id AS project_id, o.id AS org_id
FROM applications a
JOIN environments e ON e.id = a.environment_id
JOIN projects p ON p.id = e.project_id
JOIN organizations o ON o.id = p.organization_id
WHERE a.id = $1;

-- name: ApplicationsByExactPath :many
-- Resolve the whole path in one snapshot, even during concurrent project renames.
SELECT a.* FROM projects p
JOIN environments e ON e.project_id = p.id
JOIN applications a ON a.environment_id = e.id
WHERE p.organization_id = @org_id AND p.name = @project_name
    AND e.name = @env_name AND a.name = @app_name
LIMIT 2;

-- name: LockResourceTargets :many
-- Display names need not be unique. Resolve and lock up to two matches in one snapshot.
SELECT a.id FROM projects p
JOIN environments e ON e.project_id = p.id
JOIN applications a ON a.environment_id = e.id
WHERE p.organization_id = @org_id AND
    ((@by_id::boolean AND a.id = @app_id) OR
     (NOT @by_id::boolean AND p.name = @project_name AND e.name = @env_name AND a.name = @app_name))
ORDER BY a.id LIMIT 2
FOR SHARE OF p, e FOR UPDATE OF a;

-- name: DeleteApplication :exec
DELETE FROM applications WHERE id = $1;

-- name: SetApplicationRegistry :exec
UPDATE applications SET registry_id = $2, updated_at = now() WHERE id = $1;

-- name: SetApplicationGitCredential :exec
UPDATE applications SET git_credential_id = $2, updated_at = now() WHERE id = $1;

-- name: UpdateApplicationBuild :exec
UPDATE applications SET build_args = $2, build_secrets = $3, updated_at = now() WHERE id = $1;

-- name: ListPlacementRunningIDs :many
SELECT id FROM deployments WHERE application_id = $1 AND status = 'running';

-- name: SetApplicationPlacement :exec
UPDATE applications SET placement_mode = $2, placement_nodes = $3, updated_at = now() WHERE id = $1;

-- name: UpdateApplicationAdvanced :exec
UPDATE applications SET
    command = $2,
    memory_limit = $3,
    cpu_limit = $4,
    replicas = $5,
    restart_condition = $6,
    restart_max_attempts = $7,
    healthcheck_cmd = $8,
    healthcheck_interval = $9,
    healthcheck_timeout = $10,
    healthcheck_retries = $11,
    healthcheck_start_period = $12,
    predeploy_command = $13,
    updated_at = now()
WHERE id = $1;

-- name: CountApplicationsByProject :one
SELECT count(*) FROM applications a
JOIN environments e ON e.id = a.environment_id
WHERE e.project_id = $1;

-- name: SetApplicationAutoDeploy :exec
UPDATE applications SET auto_deploy = $2, updated_at = now() WHERE id = $1;

-- name: SetApplicationWebhookSecret :exec
UPDATE applications SET webhook_secret = $2, updated_at = now() WHERE id = $1;

-- name: ListPinnedApplications :many
SELECT id, name, placement_mode, placement_nodes FROM applications
WHERE placement_mode IN ('pin','global') AND placement_nodes <> '';

-- name: ListApplicationIDsByOrg :many
SELECT a.id
FROM applications a
JOIN environments e ON e.id = a.environment_id
JOIN projects p ON p.id = e.project_id
WHERE p.organization_id = $1
ORDER BY a.id;

-- name: GetApplicationIdentity :one
-- The names and ids an app's containers are labelled with for log collection.
SELECT o.id AS org_id, o.name AS org_name, p.name AS project_name, e.name AS env_name
FROM applications a
JOIN environments e ON e.id = a.environment_id
JOIN projects p ON p.id = e.project_id
JOIN organizations o ON o.id = p.organization_id
WHERE a.id = $1;

-- name: UpdateApplicationEnvClassified :exec
UPDATE applications SET env_text = $2, env_public_keys = $3, updated_at = now() WHERE id = $1;

-- name: GetApplicationPlacement :one
SELECT placement_mode, placement_nodes FROM applications WHERE id = $1;

-- name: SetApplicationDomain :exec
UPDATE applications SET domain = $2, updated_at = now() WHERE id = $1;

-- name: LockApplicationRow :one
-- Taken before any domains row: deleting an application locks it first and
-- then its domains (ON DELETE CASCADE), so the opposite order could deadlock.
SELECT id FROM applications WHERE id = $1 FOR UPDATE;

-- name: ListStuckDeployingApplications :many
-- Apps whose stored status says a deploy is under way while no deployment of
-- theirs is: a deploy interrupted by a shutdown or a crash leaves the status
-- behind, and nothing else ever rewrites it. last_finished is when the app's
-- latest deployment ended, or its row last changed when it has none;
-- last_status/last_error are that deployment's ('' when none); updated_at lets the
-- write tell whether anything touched the row since.
SELECT a.id, a.updated_at,
       COALESCE((SELECT max(d.finished_at) FROM deployments d WHERE d.application_id = a.id), a.updated_at)::timestamptz AS last_finished,
       COALESCE((SELECT d.status FROM deployments d WHERE d.application_id = a.id ORDER BY d.id DESC LIMIT 1), '')::text AS last_status,
       COALESCE((SELECT d.error_message FROM deployments d WHERE d.application_id = a.id ORDER BY d.id DESC LIMIT 1), '')::text AS last_error
FROM applications a
WHERE a.status = 'deploying'
  AND NOT EXISTS (SELECT 1 FROM deployments d WHERE d.application_id = a.id AND d.status = 'running');

-- name: HealApplicationStatus :execrows
-- Rewrites a stuck 'deploying' status, but only while the row is exactly as
-- listed: every status write sets updated_at, so a deploy that started (or
-- started and ended) since the listing keeps what it wrote — including one the
-- statement's snapshot of deployments cannot see yet.
UPDATE applications a SET status = @status, updated_at = now()
WHERE a.id = @id AND a.status = 'deploying' AND a.updated_at = @seen
  AND NOT EXISTS (SELECT 1 FROM deployments d WHERE d.application_id = a.id AND d.status = 'running');

-- name: ListStaleStoppedCandidateApplications :many
-- Apps whose stored status says they run (or that their last deploy failed)
-- while no deployment of theirs is running. The heal checks each against its
-- service: a Stop through the agent API before v0.13.2 scaled the service to
-- zero without writing the status, so such a row read "running" for good.
-- last_finished is when the app's latest deployment ended (its row's last
-- change when it has none): a stop older than that is not what the status
-- describes.
SELECT a.id, a.status, a.updated_at,
       COALESCE((SELECT max(d.finished_at) FROM deployments d WHERE d.application_id = a.id), a.updated_at)::timestamptz AS last_finished
FROM applications a
WHERE a.status IN ('running', 'error')
  AND NOT EXISTS (SELECT 1 FROM deployments d WHERE d.application_id = a.id AND d.status = 'running');

-- name: HealStoppedApplicationStatus :execrows
-- Sets a stopped app idle, as Stop does, but only while the row is exactly as
-- listed (status and updated_at) and no deployment of it is running.
UPDATE applications a SET status = 'idle', updated_at = now()
WHERE a.id = @id AND a.status = @from_status::text AND a.updated_at = @seen
  AND NOT EXISTS (SELECT 1 FROM deployments d WHERE d.application_id = a.id AND d.status = 'running');
