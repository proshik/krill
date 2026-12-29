# Database instances, logical databases and buckets

[Matrix key and mode definitions](../agent-api-coverage.md) · [REST, MCP and CLI guide](../../guides/agent-api/data.md)

Instances belong to an organization. Logical databases and buckets belong to environments. `AppConfig` shows bindings, not credentials or an inventory of unlinked targets. Creation on an existing server is distinct from managing the server itself.

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| DB servers, status, logs, create, deploy, start, stop | `GET O/db-servers`, `GET O/db-servers/{instID}`, `GET O/db-servers/{instID}/status`, `GET O/db-servers/{instID}/logs`, `GET O/db-servers/{instID}/deploy-logs`, `POST O/db-servers`, `POST O/db-servers/{instID}/deploy`, `POST O/db-servers/{instID}/start`, `POST O/db-servers/{instID}/stop` | — | — | — | — | S | Gap [KRL-076] (db_instances): app logs do not include DB services. |
| Change DB image or external ports | `POST O/db-servers/{instID}/version`, `POST O/db-servers/{instID}/external-port` | — | — | — | — | S | Gap [KRL-077] (db_settings): may redeploy or expose data. |
| Move DB and volume | `POST O/db-servers/{instID}/node` | — | — | — | — | S | Gap [KRL-078] (db_move): no source destruction. |
| Logical databases, usage, locks and unlink | `GET E/databases`, `GET E/databases/{dbID}`, `POST A/db-links/{linkID}/delete` | — | — | — | — | S | Gap [KRL-079] (logical_db): config lists linked targets only. |
| Inspect, create, import or link buckets | `GET E/buckets/{bucketID}`, `POST E/buckets`, `POST A/bucket-links`, `POST A/bucket-links/{linkID}/delete` | — | — | — | — | S | Gap [KRL-080] (buckets): config shows linked names and fields only. |
| Rotate and revoke bucket keys | `POST E/buckets/{bucketID}/rotate`, `POST E/buckets/{bucketID}/revoke-previous` | — | — | — | — | S | Gap [KRL-081] (bucket_keys): distinct decisions; no disclosure. |
| Show credentials or drop server, DB or bucket | `GET O/db-servers/{instID}`, `GET E/databases/{dbID}`, `GET E/buckets/{bucketID}`, `POST O/db-servers/{instID}/delete`, `POST E/databases/{dbID}/delete`, `POST E/buckets/{bucketID}/delete` | — | — | — | — | S | Exception: credentials and irreversible teardown, including generated users. |

[KRL-076]: ../../../tasks/KRL-076-db-instances-api.md
[KRL-077]: ../../../tasks/KRL-077-db-instance-settings-api.md
[KRL-078]: ../../../tasks/KRL-078-db-node-move-api.md
[KRL-079]: ../../../tasks/KRL-079-logical-db-links-api.md
[KRL-080]: ../../../tasks/KRL-080-buckets-links-api.md
[KRL-081]: ../../../tasks/KRL-081-bucket-key-rotation-api.md
