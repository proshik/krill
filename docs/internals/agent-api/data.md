# Database instances, logical databases and buckets

[Matrix key and mode definitions](../agent-api-coverage.md) · [REST, MCP and CLI guide](../../guides/agent-api/data.md)

Instances belong to an organization. Logical databases and buckets belong to environments. `AppConfig` shows bindings, not credentials or an inventory of unlinked targets. Creation on an existing server is distinct from managing the server itself.

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| List DB instances | `GET O/db-servers` | `GET /db-instances` | `krill_list_db_instances` | `db-instances` | read | S | Covered: organization-scoped page of 100, no hostnames or credentials. |
| Inspect instance and consumers | `GET O/db-servers/{instID}` | `GET /db-instances/{resourceID}` | `krill_get_db_instance` | `db-instance` | read | S | Covered: coarse state and placement; known same-organization dependencies. |
| Inspect placement | `GET O/db-servers/{instID}` | `GET /db-instances/{resourceID}/placement` | `krill_db_instance_placement` | `db-instance-placement` | operator | S | Covered: selected and observed nodes only, no addresses or cluster inventory. |
| Inspect instance diagnostics | `GET O/db-servers/{instID}/status` | `GET /db-instances/{resourceID}/diagnostics` | `krill_db_instance_diagnostics` | `db-instance-diagnostics` | operator | S | Covered: bounded Swarm observation, revision and latest receipt; no SQL, DSN or raw output. |
| Create internal instance | `POST O/db-servers` | `POST /db-instances` | `krill_create_db_instance` | `create-db-instance` | operator | S | Covered: record only; server-generated credentials, no ports, exact replay by name. |
| Deploy DB instance | `POST O/db-servers/{instID}/deploy` | `POST /db-instances/{resourceID}/deploy` | `krill_deploy_db_instance` | `deploy-db-instance` | operator | S | Covered: confirm current revision; verified internal image, pin and volume. |
| Start DB instance | `POST O/db-servers/{instID}/start` | `POST /db-instances/{resourceID}/start` | `krill_start_db_instance` | `start-db-instance` | operator | S | Covered: scale existing verified service to one. |
| Stop DB instance | `POST O/db-servers/{instID}/stop` | `POST /db-instances/{resourceID}/stop` | `krill_stop_db_instance` | `stop-db-instance` | operator | S | Covered: scale to zero; verify actual task termination. |
| Read instance operation | — | `GET /db-instances/{resourceID}/operations/{requestID}` | `krill_db_instance_operation` | `db-instance-operation` | operator | S | Exception: API receipt has no legacy panel equivalent; never an automatic retry. |
| Stream instance logs | `GET O/db-servers/{instID}/logs`, `GET O/db-servers/{instID}/deploy-logs` | — | — | — | — | S | Exception: raw service logs and deploy output are panel-only. |
| Change DB image or external ports | `POST O/db-servers/{instID}/version`, `POST O/db-servers/{instID}/external-port` | — | — | — | — | S | Gap [KRL-077] (db_settings): may redeploy or expose data. |
| Move DB and volume | `POST O/db-servers/{instID}/node` | — | — | — | — | S | Gap [KRL-078] (db_move): no source destruction. |
| List logical databases | `GET E/databases` | `GET /environments/{project}/{env}/databases` | `krill_list_databases` | `databases` | read | S | Covered: includes unlinked databases, servers and consumers, not credentials. |
| Inspect logical database | `GET E/databases/{dbID}` | `GET /environments/{project}/{env}/databases/{resourceID}` | `krill_get_database` | `database` | read | S | Covered: one environment, no live probe. |
| Inspect app database bindings | `GET A/` | `GET /apps/{ref}/db-links` | `krill_list_db_links` | `db-links` | read | S | Covered: Variables tab; IDs and selectors, no values or bucket bindings. |
| PostgreSQL connection and lock counts | `GET E/databases/{dbID}` | `GET /environments/{project}/{env}/databases/{resourceID}/stats` | `krill_database_stats` | `database-stats` | operator | S | Covered: aggregate only; unavailable is not zero. |
| Unlink database or server | `POST A/db-links/{linkID}/delete` | `POST /apps/{ref}/unlink-database` | `krill_unlink_database` | `unlink-database` | operator | S | Covered: explicit confirmation and exact binding; draft only. |
| Inspect, create, import or link buckets | `GET E/buckets/{bucketID}`, `POST E/buckets`, `POST A/bucket-links`, `POST A/bucket-links/{linkID}/delete` | — | — | — | — | S | Gap [KRL-080] (buckets): config shows linked names and fields only. |
| Rotate and revoke bucket keys | `POST E/buckets/{bucketID}/rotate`, `POST E/buckets/{bucketID}/revoke-previous` | — | — | — | — | S | Gap [KRL-081] (bucket_keys): distinct decisions; no disclosure. |
| Show credentials or drop server, DB or bucket | `GET O/db-servers/{instID}`, `GET E/databases/{dbID}`, `GET E/buckets/{bucketID}`, `POST O/db-servers/{instID}/delete`, `POST E/databases/{dbID}/delete`, `POST E/buckets/{bucketID}/delete` | — | — | — | — | S | Exception: credentials and irreversible teardown, including generated users. |

[KRL-076]: ../../../tasks/KRL-076-db-instances-api.md
[KRL-077]: ../../../tasks/KRL-077-db-instance-settings-api.md
[KRL-078]: ../../../tasks/KRL-078-db-node-move-api.md
[KRL-080]: ../../../tasks/KRL-080-buckets-links-api.md
[KRL-081]: ../../../tasks/KRL-081-bucket-key-rotation-api.md

## Logical databases and bindings

Existing and newly issued tokens have identical access. All four levels retain the three
metadata reads while a member. Only `Identity.CanOperateLink()` admits stats and unlink:
operator level, live org admin/owner and live instance admin together. No new elevated
rights for write or provision. The stock adapters share `internal/api`; MCP uses the
carrying request, not the identity that opened the session. No change to panel RBAC or
restricted allowlists. Fixed and return-only reject these GETs with 404 and POST with
423 after authentication; fixed MCP refuses unlisted tools, return-only omits them.

`AgentLogicalDatabases` and `AgentDBLinks` resolve references and parents in one statement
per read. Keep empty collections distinct from missing parents and fail the read on a
broken chain. `DatabaseStats` checks target and grant on both sides of the bounded probe
without holding grant locks during exec. One five-second budget includes both checks;
contended target rows yield unavailable rather than delaying revocation. Environment
reads preserve exact names, unlike the legacy provisioning path. `UnlinkDatabase` uses the app dispatcher and
strict original JSON, not an extra path suffix or the provisioning decoder. See the
[locking and diagnostics contract](../databases.md#agent-diagnostics-and-unlink) and
[operator procedure](../../guides/agent-api/data.md).
