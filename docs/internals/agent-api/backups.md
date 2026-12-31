# Tenant backups and instance state

[Matrix key and mode definitions](../agent-api-coverage.md) · [REST, MCP and CLI guide](../../guides/agent-api/backups.md)

`api.Backups` lists and starts tenant backups. [KRL-083] adds a separate policy workflow with exact review and confirmation. `api.StateBackups` has a separate operator gate and request IDs. Do not infer restore privileges from either read or a successful run.

The destination catalog omits rows referenced through a schedule that breaks the organization chain. Looking up such a row by ID or name returns not found, including preview and apply with a confirmation issued before the broken reference appeared. The cookie panel and bearer API share pending confirmations: deleting a destination invalidates every pending confirmation for that name in the organization, even one created when the name was free. Safe legacy origins compare canonically on exact repeats; control characters in old display names are escaped without changing stored names.

Bearer reads recheck the exact PAT and current organization membership after loading the catalog and before returning a result. The cookie panel keeps its separate membership check.

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| List S3 destinations | `GET O/destinations` | `GET /backup-destinations` | `krill_list_backup_destinations` | `backups destinations list` | read | S | Covered: safe metadata, readiness and counts by schedule kind. |
| Inspect S3 destination | `GET O/destinations` | `GET /backup-destinations/{resourceID}` | `krill_get_backup_destination` | `backups destinations show` | read | S | Covered: exact organization-scoped ID and removal revision. |
| Preview S3 destination | — | `POST /backup-destinations/preview` | `krill_preview_backup_destination` | `backups destinations create` | operator | S | Exception: the CLI previews before prompting; the panel submits directly. No credentials, S3 traffic or destination write in preview. |
| Create S3 destination | `POST O/destinations` | `POST /backup-destinations` | — | `backups destinations create` | operator | S | Exception: protected REST input by a live organization owner; panel keeps admin/owner session access. `HeadBucket` only. |
| Delete unused S3 destination | `POST O/destinations/{destID}/delete` | `POST /backup-destinations/{resourceID}/delete` | `krill_delete_backup_destination` | `backups destinations delete` | operator | S | Covered: confirm ID and revision; all three schedule types block delete, no object removal. |
| List backups and results | `GET E/databases/{dbID}`, `GET A/`, `GET E/buckets/{bucketID}` | `GET /backups` | `krill_list_backups` | `backups` | read | S | Covered: database, volume and bucket schedules and last results, not objects. |
| Run configured backup | `POST E/databases/{dbID}/backups/{backupID}/run`, `POST A/volumes/backups/{vbID}/run`, `POST E/buckets/{bucketID}/backups/{bbID}/run` | `POST /backups/{kind}/{backupID}/run` | `krill_backup_now` | `backups run` | write | S | Covered: retention applies to owned copies even when paused or manual-only; compare started_at with final last_run_at. |
| Inspect tenant configuration | — | `GET /backups/schedules/{kind}/{resourceID}` | `krill_get_backup_schedule` | `backups schedules show` | operator | S | Exception: exact schedule ID, effective scope, retention and revision; panel reads in the resource view. |
| Preview tenant policy | — | `POST /backups/schedules/preview` | `krill_preview_backup_schedule` | `backups schedules preview` | operator | S | Exception: no S3 or schedule mutation; panel previews through the existing form paths. |
| Create tenant schedule | `POST E/databases/{dbID}/backups`, `POST A/volumes/{volID}/backups`, `POST E/buckets/{bucketID}/backups` | `POST /backups/schedules` | `krill_create_backup_schedule` | `backups schedules create` | operator | S | Covered: short-lived exact policy confirmation; does not start a backup. |
| Set tenant schedule enabled | `POST E/databases/{dbID}/backups/{backupID}/toggle`, `POST A/volumes/backups/{vbID}/toggle`, `POST E/buckets/{bucketID}/backups/{bbID}/toggle` | `PUT /backups/schedules/{kind}/{resourceID}/enabled` | `krill_set_backup_schedule_enabled` | `backups schedules pause`, `backups schedules resume` | operator | S | Covered: confirmed desired state, not a toggle; off remains manual-only. |
| Remove tenant schedule | `POST E/databases/{dbID}/backups/{backupID}/delete`, `POST A/volumes/backups/{vbID}/delete`, `POST E/buckets/{bucketID}/backups/{bbID}/delete` | `POST /backups/schedules/{kind}/{resourceID}/delete` | `krill_delete_backup_schedule` | `backups schedules delete` | operator | S | Covered: confirm exact ID and policy revision; no S3 calls or object removal. |
| Read tenant schedule receipt | — | `GET /backups/schedules/operations/{operationID}` | `krill_backup_schedule_operation` | `backups schedules operation` | operator | S | Exception: actor-bound receipt read, never repeats a mutation; no standalone panel receipt route. |
| List objects and restore DB or volume | `GET E/databases/{dbID}/backups/{backupID}/objects`, `POST E/databases/{dbID}/backups/{backupID}/restore`, `GET A/volumes/backups/{vbID}/objects`, `POST A/volumes/backups/{vbID}/restore` | — | — | — | — | S | Gap [KRL-084] (recovery): safe recovery contract, no implicit in-place replacement. |
| List complete bucket snapshots and restore to empty bucket | `GET E/buckets/{bucketID}`, `POST E/buckets/{bucketID}/backups/{bbID}/restore` | — | — | — | — | S | Gap [KRL-085] (bucket_restore): no overwrite or automatic relink. |
| Download DB or volume backup | `GET E/databases/{dbID}/backups/{backupID}/download`, `GET A/volumes/backups/{vbID}/download` | — | — | — | — | S | Exception: bulk tenant data and secrets. |
| Inspect state backup readiness, schedule and history | `GET O/krill-backups` | `GET /state-backup` | `krill_state_backup_overview` | `state-backup status` | operator | S | Covered: opaque revision, next scheduled run, last success and ten redacted results. |
| Run Krill state backup | `POST O/krill-backups/run` | `POST /state-backup/runs` | `krill_state_backup_run` | `state-backup run` | operator | S | Covered: retention even when paused; retry only the same UUID. |
| Inspect exact state backup receipt | — | `GET /state-backup/runs/{id}` | `krill_state_backup_status` | `state-backup status` | operator | S | Exception: pass UUID, not UI history; stored is not a restore test. |
| Save state backup policy or preview a target | `POST O/krill-backups` | `PUT /state-backup/settings` | `krill_state_backup_set_settings` | `state-backup settings` | operator | S | Covered: policy and preview require the current revision. No credentials. |
| Pause or resume state backup | `POST O/krill-backups/enabled` | `PUT /state-backup/enabled` | `krill_state_backup_set_enabled` | `state-backup pause`, `state-backup resume` | operator | S | Covered: explicit desired state and revision; pause acknowledges skipping the pre-update snapshot, but manual UUID runs remain available. |
| Confirm state backup target and replace keys | `POST O/krill-backups` | `PUT /state-backup/target` | — | `state-backup target` | operator | S | Exception: protected operator input only; no credentials in MCP. No restore or download. |

[KRL-083]: ../../../tasks/KRL-083-backup-schedules-api.md
[KRL-084]: ../../../tasks/KRL-084-backup-recovery-api.md
[KRL-085]: ../../../tasks/KRL-085-bucket-restore-api.md
