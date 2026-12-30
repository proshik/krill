# Database and bucket bindings

Use `krill_app_config` and `krill_list_env` (CLI: `config APP`, `env APP`) to
identify the binding and its source without requesting credentials. Confirm
the intended environment and variable with the user. A linked variable is not
a literal: never try to disconnect it by overwriting it with an empty value.
A list of consumers does not prove that a database is healthy or backed up.
For a new connection see [provisioning](provision.md).

## Logical database procedure (stock only)

- Check `krill_whoami`, org and target. All existing and new levels with current membership
  can use `krill_list_databases` (`environment: project/environment`), `krill_get_database`
  (also numeric `database_id`) and `krill_list_db_links` (`app`: ID or exact path).
  CLI: `databases PROJECT/ENV`, `database PROJECT/ENV ID`, `db-links APP`. Include
  unlinked databases; distinguish a logical database ID from a direct server ID.
- Only a live operator (org admin/owner and instance admin) can call `krill_database_stats`
  with `environment` and `database_id` or `database-stats PROJECT/ENV ID`. Report server
  budget separately from DB and held advisory lock counts. Unavailable is unknown, not zero.
- Unlink also needs a live operator, not write or provision. Get explicit user approval
  for the exact observed binding. Pass `app` plus `link_id`, `var`, `field`, `scheme`
  (even if empty), `kind` (`database` or `server`), `target_id` and `confirm:true` to
  `krill_unlink_database`. CLI: `unlink-database APP` with the same JSON on stdin minus
  `app`. Do not send credentials, resolved values or descriptive fields. Not for buckets.
- Verify the receipt (`app_id`, `link_id`), re-list links and inspect config pending.
  No DB deletion, env text edit or deploy. Running tasks retain the previous variable
  until settings are applied. Verify after a separately authorized deploy. On 404, 409
  or lost response, inspect again and obtain fresh approval, never retry or rebind by name.
  On 403 check current privileges. On ingress refusal stop; do not bypass restrictions.

## Database instance procedure (stock only)

- Read org instances with `krill_list_db_instances` (optional `after_id`) and
  `krill_get_db_instance` (`id`); CLI `db-instances [AFTER_ID]` and `db-instance ID`.
  A consumer is a known saved relationship, not a health or connection probe. The server
  ID is distinct from a logical DB ID. Do not request credentials, SQL or raw logs.
- Exact placement, diagnostics and writes require `operator`, live org admin/owner and
  live instance admin (old and new tokens alike). `write` and `provision` do not suffice.
  Read `krill_db_instance_placement` and `krill_db_instance_diagnostics` (CLI
  `db-instance-placement ID` and `db-instance-diagnostics ID`) before acting.
- **Create separately** with `krill_create_db_instance` / `create-db-instance` (JSON stdin).
  After explicit approval send `name`, `engine`, `version`, `placement` (`manager` or
  `node` with `node_id`), `confirm:true`. Supported pairs: postgres 17, redis 7 or 7-alpine,
  valkey 8.1.4, dragonfly v1.29.0, minio RELEASE.2026-10-26T00-00-00Z (Silo). Do not
  include credentials, ports or arbitrary images. The server generates credentials;
  creating the record does not Deploy. Do not reuse a name for a different configuration.
- For Deploy, Start or Stop, explain the impact and get explicit approval for the exact
  org, instance and action. Send `confirm:true`, `expected_revision` from diagnostics,
  and a new lowercase UUID `request_id` to `krill_deploy_db_instance`,
  `krill_start_db_instance` or `krill_stop_db_instance` (also `id`). CLI:
  `deploy-db-instance ID`, `start-db-instance ID`, `stop-db-instance ID`, JSON stdin.
  Start/Stop do not rebuild or delete anything. Never bypass a refusal for custom,
  public, unverified legacy, moved or concurrently changing instances.
- `accepted` is not ready. Check `krill_db_instance_operation` (`id`, `request_id`) or
  `db-instance-operation ID REQUEST_ID`, then current diagnostics. `succeeded` is Swarm
  convergence, not an application readiness probe. On a lost or unknown result do not
  automatically retry; inspect, then ask for fresh approval before a new attempt. Stop
  on insufficient access, conflict or ingress lock; never use fixed/return-only as a bypass.

[Context, approval and secret handling](../SKILL.md#four-rules)
