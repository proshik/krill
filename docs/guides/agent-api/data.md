# Databases, buckets and bindings

To inspect a consumer, compare `GET /api/v1/apps/{ref}/config` and `/env` under
that same app, `krill_app_config` and `krill_list_env`, or `krill-cli -c NAME --json
config APP` and `krill-cli -c NAME --json env APP`. Check variable names and sources,
not values. Removing a literal is not an unlink.

A logical database belongs to an environment; its server belongs to the organization.
A binding is not proof of database health, available connections or bucket access.
See [provisioning](provision.md) for creation and [backups](backups.md) for saved schedules.

## Inspect and disconnect on stock Krill

All four token levels, including previously issued tokens, can read metadata while the
holder remains a member. Statistics and unlink require **operator** with both current
organization admin/owner and instance admin rights. Neither write nor provision is enough.
These operations are absent in fixed and return-only ingress. No token reissue is needed.

| REST under `/api/v1` | MCP tool and arguments | `krill-cli` (JSON output) |
|---|---|---|
| `GET /environments/{project}/{env}/databases` | `krill_list_databases` with `environment` | `databases PROJECT/ENV` |
| `GET /environments/{project}/{env}/databases/{id}` | `krill_get_database` with `environment`, `database_id` | `database PROJECT/ENV ID` |
| `GET /apps/{ref}/db-links` | `krill_list_db_links` with `app` | `db-links APP` |
| `GET /environments/{project}/{env}/databases/{id}/stats` | `krill_database_stats` with `environment`, `database_id` | `database-stats PROJECT/ENV ID` |
| `POST /apps/{ref}/unlink-database` | `krill_unlink_database` with `app` and the fields below | `unlink-database APP` with JSON stdin |

Use the exact `project/environment` (including any spaces; escape each REST segment once)
and the **logical** database ID from the list, not its server ID.
An empty `consumers` array means no saved links, not a stopped database. `APP` is a numeric
ID or an exact `project/environment/app`. Bindings include `database` (same environment)
and `server` (non-PostgreSQL, same organization), not bucket links. Names and fields
identify a binding; no variable values, connection strings or passwords are returned.

Stats report server `max_connections` and `total_connections` (including the probe),
server-wide `role_connections` for the owner, `database_connections`, `idle_in_transaction`,
`oldest_idle_seconds` and held `advisory_locks` for this database. `503 unavailable`
means no measurement, not zero. No session termination or SQL input is supported.

1. Verify `whoami`, then inspect `db-links APP`. Confirm the specific app, variable,
   link and target with the operator. Copy exactly the six selector fields from that row,
   even `scheme` when empty. For example, **only if the observed row matches**:

   ```sh
   krill-cli unlink-database 12 <<'JSON'
   {"link_id":51,"var":"DB_URL","field":"url","scheme":"postgresql","kind":"database","target_id":7,"confirm":true}
   JSON
   ```

2. Success returns `app_id` and `link_id`. Re-read `db-links APP` and `config APP`.
   The saved binding is gone. A comparable running deployment can show `env` pending;
   unknown pending is not evidence of application. The database and literal settings stay
   intact. No deployment starts. Verify again after the next separately approved deploy.
3. Missing confirmation is `400`; inadequate privileges `403` before lookup; missing,
   replaced or foreign IDs `404`; a busy or changed binding `409`; locked writes `423`.
   On conflict or uncertain outcome inspect fresh links and seek fresh confirmation.
   Never replay a POST automatically or select a replacement by variable alone.

## Manage database instances on stock Krill

All known token levels can list and inspect org instances with live membership. Exact
placement, diagnostics and every operation require a live operator as above. The same
policy applies to old and new tokens. These calls are not mounted in fixed or return-only
mode. Use the server ID, not a logical database ID.

| REST under `/api/v1` | MCP | `krill-cli` |
|---|---|---|
| `GET /db-instances?after_id=ID` | `krill_list_db_instances` (`after_id` optional) | `db-instances [AFTER_ID]` |
| `GET /db-instances/{id}` | `krill_get_db_instance` (`id`) | `db-instance ID` |
| `GET /db-instances/{id}/placement` | `krill_db_instance_placement` (`id`) | `db-instance-placement ID` |
| `GET /db-instances/{id}/diagnostics` | `krill_db_instance_diagnostics` (`id`) | `db-instance-diagnostics ID` |
| `POST /db-instances` | `krill_create_db_instance` | `create-db-instance` with JSON stdin |
| `POST /db-instances/{id}/deploy`, `/start`, `/stop` | `krill_deploy_db_instance`, `krill_start_db_instance`, `krill_stop_db_instance` (`id` plus action body) | `deploy-db-instance ID`, `start-db-instance ID`, `stop-db-instance ID`, with JSON stdin |
| `GET /db-instances/{id}/operations/{request_id}` | `krill_db_instance_operation` (`id`, `request_id`) | `db-instance-operation ID REQUEST_ID` |

The list returns at most 100 rows; continue with the last ID. Detail includes at most
100 known saved consumers and reports truncation. No credentials, resolved variables,
SQL, node addresses, cluster list or raw logs are returned. Only operator placement
includes selected and observed node identities. Zero desired replicas is not enough to
prove Stop; Swarm task state is not database readiness. `not_deployed` is confirmed
absence; `unavailable` means the snapshot failed, not zero activity.

1. Verify `whoami`, the intended org and the operator's explicit approval. For **creation**,
   submit `name`, `engine`, `version`, `placement` (`manager` for a single ready active
   manager, or `node` with a ready active `node_id` supplied by an operator) and `confirm:true`.
   Supported engine/version pairs: `postgres` / `17`, `redis` / `7` or `7-alpine`, `valkey` / `8.1.4`,
   `dragonfly` / `v1.29.0`, and `minio` / `RELEASE.2026-10-26T00-00-00Z` (Silo).
   Do not send an image reference, external ports or credentials. Creation needs a configured
   server encryption key and only reserves a row (201); exact replay returns the existing instance (200), different settings (409).
2. For a separate **Deploy**, **Start** or **Stop**, inspect current diagnostics and placement
   and tell the operator what will restart, start or lose connectivity. Only after explicit
   approval send `confirm:true`, `expected_revision` from diagnostics and a new lowercase
   request UUID as `request_id`. The CLI reads the same body from stdin; MCP also needs `id`.
   Start and Stop scale the existing service only. Custom, external or unverified legacy
   instances are not eligible. Do not substitute one operation for another.
3. The response contains an acceptance timestamp and a state; HTTP 200 alone is not runtime
   success. `succeeded` requires Swarm observation, `noop` means already at the verified
   desired state, `failed` and `unknown` are not success. An in-flight exact replay may
   return 202 `accepted`; conflicting use of the same request ID returns 409. After a
   timeout, disconnect or restart, read the saved receipt and current diagnostics. Do not
   replay automatically or change the request ID and resubmit. A new attempt requires
   safety checks, a fresh revision and new explicit approval. A successful Stop does not
   delete the service or its data.

[Actions, access and modes](../../internals/agent-api/data.md) · [API setup](../agent-api.md) · [CLI setup](../krill-cli.md)
