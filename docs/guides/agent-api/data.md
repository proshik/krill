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

[Actions, access and modes](../../internals/agent-api/data.md) · [API setup](../agent-api.md) · [CLI setup](../krill-cli.md)
