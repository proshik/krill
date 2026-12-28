# Managing Krill without a browser

This is the **executable action matrix**, including the runtime, resource and placement changes
through KRL-070. It tracks the [browser-free goal](../../ROADMAP.md#browser-free-management),
not live acceptance. See [API contracts](agent-api.md) and the [operator skill](../../skills/krill-deploy/SKILL.md).

- Each remote operation gets one row per distinct contract. Read across for its panel entry point,
  REST method and path **under `/api/v1`**, MCP tool and runnable `krill-cli` command (without
  arguments, `=alias`). `—` means absent. A page or form can serve several actions. Panel paths
  use `O` = `/orgs/{orgID}`, `P` = `O/projects/{projID}`, `E` = `P/environments/{envID}`,
  `A` = `E/apps/{appID}`. REST `{ref}` and `backups?app=` require an ID or one exact
  `project/environment/app` in this org. Duplicate paths are `invalid` before effects;
  verify the installation and choose a numeric ID from `apps`. GET of a bare triple is
  status even for `logs` or `deploy`. Escape each REST segment once (`.` → `%2E`,
  `..` → `%2E%2E`, literal `%2F` → `%252F`); an encoded separator is invalid. Encode
  query values normally. Give CLI and MCP literal names. See [references](agent-api.md#application-references-krl-106).
- Modes: **S** stock, **F** installed fixed ingress, **R** return-only. These mark server mounts,
  not successful execution or client installation. With Agent API off, remove REST and MCP in
  every mode, not the panel. `local` commands are not remote operations.
- Access is the minimum bearer level, **not panel RBAC**. Read is org-scoped. Write and provision
  need live org admin/owner. Provision includes write. Operator includes both in its own org and
  designated instance actions, but only while **both** org admin/owner and instance admin.
  Losing either leaves at most org read while membership lasts, even in an open MCP session.
  Foreign targets are 404 after the gate. `can_write` does not imply provision or operator.
- **Gap** names the open task for the missing part, not for the working subset. **Exception**
  explains an intentional difference. **Covered** means matching entry points, not a successful
  rollout, complete diagnostic data or proof of safety. Do not widen permissions from this table.

## Identity and workspace

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| Identify caller and installation | — | `GET /whoami` | `krill_whoami` | `whoami` | read | SF | Exception: token identity, not a browser session. |
| Login, logout, password, language | `GET /login`, `POST /login`, `POST /logout`, `GET /account/password`, `POST /account/password`, `GET O/account/password`, `POST O/account/password`, `POST /lang` | — | — | — | — | SF | Exception: cookie session, personal credentials and browser preferences. |
| Navigate and switch orgs | `GET /`, `GET /orgs`, `GET /orgs/switcher`, `GET O/settings` | — | — | — | — | SF | Exception: browser navigation and other memberships are outside one bearer scope. |
| Create org | `POST /orgs` | — | — | — | — | S | Exception: human bootstrap of a new tenant. |
| List members, invite existing users, change roles, remove | `GET O/members`, `POST O/members`, `POST O/members/{mID}/role`, `POST O/members/{mID}/remove` | — | — | — | — | S | Gap [KRL-090] (members): org membership, not global account management. |
| Issue temporary password or transfer ownership | `POST O/members`, `POST O/members/{mID}/role` | — | — | — | — | S | Exception: human account bootstrap and privilege transfer. |
| List and revoke own tokens | `GET O/api-tokens`, `POST O/api-tokens/{tokenID}/delete` | — | — | — | — | S | Gap [KRL-091] (token_controls): removing a CLI context does not revoke. |
| Mint token | `POST O/api-tokens` | — | — | — | — | S | Exception: no bearer minting its successor. |
| Dashboard, search, project and environment catalog, counts | `GET O/`, `GET O/search`, `GET P`, `GET E`, `GET E/statuses` | — | — | — | — | SF | Gap [KRL-087] (workspace): app paths omit empty environments. |
| Project creation and rename, environment creation and settings | `POST O/projects`, `POST P/rename`, `POST P/environments`, `GET E/settings` | — | — | — | — | S | Gap [KRL-087] (workspace): workspace management. |
| Clone environment, inspect missing settings and classify env keys | `POST E/clone`, `GET E/settings`, `POST A/env` | — | — | — | — | S | Gap [KRL-088] (env_clone): literal edits do not set clone policy. |
| Delete project, environment or app | `POST P/delete`, `POST E/delete`, `POST A/delete` | — | — | — | — | S | Exception: cascading teardown can destroy services, data, keys and schedules. |
| Environment canvas, system membership, dependencies and topology | `GET E`, `GET O/topology`, `GET O/topology/data`, `POST E/systems`, `POST E/systems/{systemID}/rename`, `POST E/systems/{systemID}/delete`, `POST E/systems/{systemID}/apps`, `POST E/systems/{systemID}/apps/{appID}/remove` | — | — | — | — | S | Gap [KRL-089] (systems): config shows modeled links of one app only. |

## Applications and releases

For the seven app writes below, send [one exact object](agent-api.md#application-write-bodies-krl-107)
(up to 64 KiB). Only MCP includes the required string `app`. Stock Deploy accepts
`{}` or an optional string `tag`; Rebuild, Reload and Stop take `{}`. Those four
also accept an empty REST body. Fixed Deploy instead needs `{"tag":"v2"}` with a
new preloaded local tag. Apply and Rollback require integer `expected_latest_deployment_id`
(0 for empty history); Rollback also needs positive integer `source_deployment_id`.
Use exact int64 values. Single env takes `key` with string `value` (including
`""`) or `remove:true` without `value`. Nulls, extra or repeated fields and
trailing data are invalid.

[Stock lifecycle](agent-api.md#stock-application-lifecycle-krl-110) uses cookie
admin/owner in the panel even with the API off, and a live write grant in the
app's organization over REST and MCP. The job carries an accepted image tag.
Only the panel can save Git edits, even if admission then fails.

The six [conditional saves](agent-api.md#conditional-application-settings-krl-108)
use one exact JSON object (64 KiB, protected stdin in the CLI). Use the config
revision for env batches, volumes, ports, healthcheck and resources; use the
separate placement revision for placement. Never auto-retry. Only placement
also reconciles node labels, after commit. None deploys.

The panel's [Advanced and Variables forms](ui.md#conditional-application-forms-krl-109)
replace full sections with the same runtime precondition. Only the panel can
classify keys. Fixed allows the Variables form but not Advanced; return-only
has neither. Single-key API edits use the latest locked text but have no
precondition, so they cannot detect stale intent for the same key.

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| List apps | `GET E` | `GET /apps` | `krill_list_apps` | `apps` | read | SF | Covered: not a workspace catalog. |
| Inspect app and recent tasks | `GET A/`, `GET A/status` | `GET /apps/{ref}` | `krill_app_status` | `status` | read | SF | Covered: health and usage are best effort; unknown is not zero. |
| Inspect saved settings | `GET A/` | `GET /apps/{ref}/config` | `krill_app_config` | `config` | read | SF | Covered: redacted; pending can be unknown, revision can be absent. |
| Create image app | `POST E/apps` | `POST /environments/{project}/{env}/apps` | `krill_create_app` | — | provision | S | Gap [KRL-101] (provision): CLI missing. No deploy; initial env is a separate draft. |
| Create Git app or change source, repo, branch or Dockerfile | `POST E/apps`, `POST A/deploy` | — | — | — | — | S | Gap [KRL-071] (sources): sanitized config and changing a tag are not source editing. |
| List tags; manage and bind registry or Git credentials | `GET A/tags`, `POST A/registry`, `POST A/git-credential`, `GET O/registries`, `POST O/registries`, `POST O/registries/{regID}/delete`, `GET O/git-credentials`, `POST O/git-credentials`, `POST O/git-credentials/{gcID}/delete` | — | — | — | — | S | Gap [KRL-092] (source_credentials): config shows registry name only. Never retrieve credentials. |
| Save build arguments and secrets | `POST A/build` | — | — | — | — | S | Gap [KRL-072] (build_inputs): names only in config; local build flags do not persist. |
| Auto-deploy settings and secret regeneration | `GET A/`, `POST A/autodeploy/enable`, `POST A/autodeploy/disable`, `POST A/autodeploy/regenerate` | — | — | — | — | S | Gap [KRL-073] (autodeploy): not incoming hook delivery or secret export. |
| Deploy saved source or change image tag | `POST A/deploy` | `POST /apps/{ref}/deploy` | `krill_deploy` | `deploy=up` | write | S | Gap [KRL-103] (remote_deploy): CLI only calls this as part of local image delivery with a project and `docker` on `PATH`, even with both skip flags. Admission is not convergence. |
| Fixed image Deploy | — | `POST /apps/{ref}/deploy` | — | — | write | F | Exception: REST-only selected app, preloaded native tag, running environment preserved; no general deploy or dedicated CLI flow. |
| Rebuild Dockerfile without cache | `POST A/rebuild` | `POST /apps/{ref}/rebuild` | `krill_rebuild` | `rebuild` | write | S | Exception: API refuses images. The panel hides the image button but a direct Rebuild POST re-pulls. |
| Reload | `POST A/reload` | `POST /apps/{ref}/reload` | `krill_reload` | `reload` | write | S | Gap [KRL-103] (remote_deploy): missing or zero desired (including global) queues a deploy; CLI loses action and deployment ID. |
| Stop | `POST A/stop` | `POST /apps/{ref}/stop` | `krill_stop` | `stop` | write | S | Covered: cancels unapplied work, scales to zero or removes a global service. Failure can follow successful scale. |
| Apply saved settings | `POST A/apply-settings` | `POST /apps/{ref}/apply-settings` | `krill_apply_settings` | `apply-settings` | write | S | Covered: pinned image, expected latest deployment ID. |
| Roll back release | `POST A/deployments/{deployID}/rollback` | `POST /apps/{ref}/rollback` | `krill_rollback` | `rollback` | write | S | Covered: selected snapshot and expected latest ID; no data or route restore. |
| Read runtime logs or wait for a line | `GET A/logs` | `GET /apps/{ref}/logs` | `krill_app_logs` | `logs` | read | SF | Exception: bounded windows or new-line wait, not indefinite WebSocket follow. Output can contain secrets. |
| List deployment history | `GET A/deployments-list` | `GET /apps/{ref}/deployments` | `krill_deployments` | `deployments` | read | SF | Covered: newest attempts first. |
| Inspect deployment | `GET A/deployments/{deployID}`, `GET A/deployments/{deployID}/logs` | `GET /deployments/{deployID}` | `krill_deployment_status` | `deployment` | read | SF | Exception: wait and bounded log tail, not console export; settling is running. |
| Terminal | `GET A/terminal/ws` | — | — | — | — | S | Exception: arbitrary exec and secret access. |
| Inspect env keys and origins | `GET A/` | `GET /apps/{ref}/env` | `krill_list_env` | `env` | read | SF | Exception: never return values to agents. |
| Set or remove one literal | `POST A/env` | `POST /apps/{ref}/env` | `krill_set_env` | `env set`, `env rm` | write | SF | Covered: draft only; an explicit empty string keeps the key, removal omits the value. CLI set uses argv, not a secret channel. |
| Edit several literals atomically | `POST A/env` | `PUT /apps/{ref}/env-batch` | `krill_batch_env` | `env batch` | write | S | Covered: KRL-060, config revision and JSON stdin; no value export. |
| Attach, detach or set volume owner | `POST A/volumes`, `POST A/volumes/{volID}/delete`, `POST A/volumes/{volID}/owner` | `PUT /apps/{ref}/volumes` | `krill_set_volume` | `set-volume` | operator | S | Covered: conditional draft; owner checks Swarm membership and registered workers. Detach keeps data, refuses schedules. |
| Add or remove TCP/UDP host port | `POST A/ports`, `POST A/ports/{portID}/delete` | `PUT /apps/{ref}/ports` | `krill_set_port` | `set-port` | operator | S | Covered: KRL-060, conditional draft, not firewall configuration. |
| Change healthcheck | `POST A/advanced` | `PUT /apps/{ref}/healthcheck` | `krill_set_healthcheck` | `set-healthcheck` | operator | S | Covered: KRL-060, conditional draft; command write-only. |
| Change CPU, memory, replicas or restart policy | `POST A/advanced` | `PUT /apps/{ref}/resources` | `krill_set_resources` | `set-resources` | operator | S | Covered: KRL-069, config revision, JSON stdin. Draft only; empty limit restores inheritance. |
| Inspect placement and eligible nodes | `GET A/` | `GET /apps/{ref}/placement` | `krill_app_placement` | `placement` | operator | S | Covered: KRL-070, distinct placement revision. |
| Select any, pinned or global placement | `POST A/placement` | `PUT /apps/{ref}/placement` | `krill_set_placement` | `set-placement` | operator | S | Covered: KRL-070, JSON stdin and placement revision. Inspect label_sync; labels can move or stop tasks immediately without a deploy. |
| Change container or pre-deploy command | `POST A/advanced` | — | — | — | — | S | Exception: arbitrary code on later deployment. Never expose saved commands. |

## Routing and data

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| Inspect DNS and gateway TLS | — | `GET /apps/{ref}/domain-status` | `krill_domain_status` | `domains` | read | S | Exception: agent diagnostic, not proof of public routing or delivery. |
| Add domain with TLS, exposure and paths | `POST A/domains` | `POST /apps/{ref}/domains` | `krill_add_domain` | — | provision | S | Gap [KRL-101] (provision): no CLI. Repeat is not an edit. |
| Read host revision | `GET A/` | `GET /apps/{ref}/domain-settings` | `krill_domain_settings` | `domain-settings` | read | S | Covered: pass host query; protection kinds only. |
| Change TLS, exposure, redirect or primary | `POST A/domains/{domainID}/tls`, `POST A/domains/{domainID}/exposure`, `POST A/domains/{domainID}/redirect`, `POST A/domains/{domainID}/primary` | `PUT /apps/{ref}/domain-settings` | `krill_set_domain` | `set-domain` | write | S | Covered: host-wide TLS; check label_sync and verify route separately. |
| Replace paths or remove secondary domain | `POST A/domains/{domainID}/exposure`, `POST A/domains/{domainID}/delete` | — | — | — | — | S | Gap [KRL-074] (domain_paths): existing paths read-only to agents. |
| Basic auth and IP allowlist | `POST A/domains/{domainID}/basic-auth`, `POST A/domains/{domainID}/basic-auth/delete`, `POST A/domains/{domainID}/allowed-ips` | — | — | — | — | S | Gap [KRL-075] (domain_protection): no protection editing. |
| DB servers, status, logs, create, deploy, start, stop | `GET O/db-servers`, `GET O/db-servers/{instID}`, `GET O/db-servers/{instID}/status`, `GET O/db-servers/{instID}/logs`, `GET O/db-servers/{instID}/deploy-logs`, `POST O/db-servers`, `POST O/db-servers/{instID}/deploy`, `POST O/db-servers/{instID}/start`, `POST O/db-servers/{instID}/stop` | — | — | — | — | S | Gap [KRL-076] (db_instances): app logs do not include DB services. |
| Change DB image or external ports | `POST O/db-servers/{instID}/version`, `POST O/db-servers/{instID}/external-port` | — | — | — | — | S | Gap [KRL-077] (db_settings): may redeploy or expose data. |
| Move DB and volume | `POST O/db-servers/{instID}/node` | — | — | — | — | S | Gap [KRL-078] (db_move): no source destruction. |
| Logical databases, usage, locks and unlink | `GET E/databases`, `GET E/databases/{dbID}`, `POST A/db-links/{linkID}/delete` | — | — | — | — | S | Gap [KRL-079] (logical_db): config lists linked targets only. |
| Create logical Postgres DB on existing server | `POST E/databases` | `POST /environments/{project}/{env}/databases` | `krill_create_database` | — | provision | S | Gap [KRL-101] (provision): CLI missing; not server creation. |
| Link DB field to env | `POST A/db-links` | `POST /apps/{ref}/db-links` | `krill_link_database` | — | provision | S | Gap [KRL-101] (provision): CLI missing; same-env Postgres or org non-Postgres server, not bucket links. |
| Inspect, create, import or link buckets | `GET E/buckets/{bucketID}`, `POST E/buckets`, `POST A/bucket-links`, `POST A/bucket-links/{linkID}/delete` | — | — | — | — | S | Gap [KRL-080] (buckets): config shows linked names and fields only. |
| Rotate and revoke bucket keys | `POST E/buckets/{bucketID}/rotate`, `POST E/buckets/{bucketID}/revoke-previous` | — | — | — | — | S | Gap [KRL-081] (bucket_keys): distinct decisions; no disclosure. |
| Show credentials or drop server, DB or bucket | `GET O/db-servers/{instID}`, `GET E/databases/{dbID}`, `GET E/buckets/{bucketID}`, `POST O/db-servers/{instID}/delete`, `POST E/databases/{dbID}/delete`, `POST E/buckets/{bucketID}/delete` | — | — | — | — | S | Exception: credentials and irreversible teardown, including generated users. |
| S3 destinations | `GET O/destinations`, `POST O/destinations`, `POST O/destinations/{destID}/delete` | — | — | — | — | S | Gap [KRL-082] (destinations): backups show referenced names only. |
| List backups and results | `GET E/databases/{dbID}`, `GET A/`, `GET E/buckets/{bucketID}` | `GET /backups` | `krill_list_backups` | `backups` | read | S | Covered: database, volume and bucket schedules and last results, not objects. |
| Run configured backup | `POST E/databases/{dbID}/backups/{backupID}/run`, `POST A/volumes/backups/{vbID}/run`, `POST E/buckets/{bucketID}/backups/{bbID}/run` | `POST /backups/{kind}/{backupID}/run` | `krill_backup_now` | `backups run` | write | S | Covered: retention applies; compare started_at with final last_run_at. |
| Schedule, prefix, retention, enable and delete | `POST E/databases/{dbID}/backups`, `POST E/databases/{dbID}/backups/{backupID}/toggle`, `POST E/databases/{dbID}/backups/{backupID}/delete`, `POST A/volumes/{volID}/backups`, `POST A/volumes/backups/{vbID}/toggle`, `POST A/volumes/backups/{vbID}/delete`, `POST E/buckets/{bucketID}/backups`, `POST E/buckets/{bucketID}/backups/{bbID}/toggle`, `POST E/buckets/{bucketID}/backups/{bbID}/delete` | — | — | — | — | S | Gap [KRL-083] (backup_schedules): no schedule writes. |
| List objects and restore DB or volume | `GET E/databases/{dbID}/backups/{backupID}/objects`, `POST E/databases/{dbID}/backups/{backupID}/restore`, `GET A/volumes/backups/{vbID}/objects`, `POST A/volumes/backups/{vbID}/restore` | — | — | — | — | S | Gap [KRL-084] (recovery): safe recovery contract, no implicit in-place replacement. |
| List complete bucket snapshots and restore to empty bucket | `GET E/buckets/{bucketID}`, `POST E/buckets/{bucketID}/backups/{bbID}/restore` | — | — | — | — | S | Gap [KRL-085] (bucket_restore): no overwrite or automatic relink. |
| Download DB or volume backup | `GET E/databases/{dbID}/backups/{backupID}/download`, `GET A/volumes/backups/{vbID}/download` | — | — | — | — | S | Exception: bulk tenant data and secrets. |

## Operators and telemetry

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| Inspect Krill version and blockers | `GET O/updates`, `GET O/updates/status` | `GET /updates` | `krill_update_status` | `update status` | operator | S | Covered: cached; use blockers, not UI hints or last-job text. |
| Refresh release | `POST O/updates/check` | `POST /updates/check` | `krill_update_check` | `update check` | operator | S | Covered: once per minute; newer need not be installable. |
| Install checked latest | `POST O/updates/install` | `POST /updates/install` | `krill_update_install` | `update install` | operator | S | Covered: exact tag and UUID; no installer bypass. |
| Roll back Krill | `POST O/updates/rollback` | `POST /updates/rollback` | `krill_update_rollback` | `update rollback` | operator | S | Covered: previous tag and UUID. |
| Inspect exact update receipt | — | `GET /updates/operations/{id}` | `krill_update_operation` | `update operation` | operator | S | Exception: caller UUID, not the last UI job. Require confirmed; unknown is inconclusive. |
| Inspect state backup readiness | `GET O/krill-backups` | `GET /state-backup` | `krill_state_backup_overview` | `state-backup status` | operator | S | Covered: ready, enabled and busy. |
| Run Krill state backup | `POST O/krill-backups/run` | `POST /state-backup/runs` | `krill_state_backup_run` | `state-backup run` | operator | S | Covered: retention even when paused; retry only the same UUID. |
| Inspect exact state backup receipt | — | `GET /state-backup/runs/{id}` | `krill_state_backup_status` | `state-backup status` | operator | S | Exception: pass UUID, not UI history; stored is not a restore test. |
| Storage, recipient, schedule, pause, retention and recent runs | `GET O/krill-backups`, `POST O/krill-backups`, `POST O/krill-backups/enabled` | — | — | — | — | S | Gap [KRL-086] (state_backup): only readiness exposed. Restore stays offline. |
| Nodes, tasks, checks, MTU, labels, availability, join/remove | `GET O/nodes`, `POST O/nodes`, `POST O/nodes/{nodeID}/availability`, `POST O/nodes/{nodeID}/label`, `POST O/nodes/{nodeID}/remove` | — | — | — | — | S | Gap [KRL-093] (nodes): no arbitrary SSH, key return, forced removal or manager drain. |
| Firewall status, lockdown, confirm and reopen | `GET O/firewall`, `POST O/firewall/lockdown`, `POST O/firewall/confirm`, `POST O/firewall/open` | — | — | — | — | S | Gap [KRL-094] (firewall): retain dead-man switch and fresh connection proof. |
| Inspect panel domain | `GET O/panel-domain` | — | — | — | — | SF | Gap [KRL-095] (panel_domain): operator view. |
| Set, confirm, restrict or disable panel domain; direct port | `POST O/panel-domain`, `POST O/panel-domain/confirm`, `POST O/panel-domain/disable`, `POST O/panel-domain/allowed-ips`, `POST O/panel-domain/hsts`, `POST O/panel-domain/direct-port/close`, `POST O/panel-domain/direct-port/confirm`, `POST O/panel-domain/direct-port/open`, `POST O/panel-domain/direct-port/record` | — | — | — | — | S | Gap [KRL-095] (panel_domain): domain and direct-port proofs are distinct. |
| Cluster summary, node and service breakdown | `GET O/monitoring`, `GET O/monitoring/data` | — | — | — | — | S | Gap [KRL-096] (monitoring): app usage is not operator monitoring. |
| Node agent and collector status, targets and controls | `GET O/observability`, `POST O/observability`, `POST O/observability/check`, `POST O/observability/enable`, `POST O/observability/disable` | — | — | — | — | S | Gap [KRL-097] (observability): no credentials or arbitrary probes. |
| App metrics, endpoints and token rotation | `GET A/metrics/status`, `POST A/metrics/enable`, `POST A/metrics/disable`, `POST A/metrics/endpoints`, `POST A/metrics/endpoints/{epID}/delete`, `POST A/metrics/token-env`, `POST A/metrics/token/rotate` | — | — | — | — | S | Gap [KRL-098] (app_metrics): health and usage are not scrape status. |
| Telegram settings, events, thresholds, digest and test | `GET O/notifications`, `POST O/notifications`, `POST O/notifications/test`, `POST O/notifications/digest` | — | — | — | — | S | Gap [KRL-099] (notifications): org admin with operator-only infrastructure data and switches. |

## Link and alternate runtimes

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| Role, peers, certificates, code metadata, client, destinations, grants | `GET O/link` | `GET /link` | `krill_link_status` | — | operator | S | Gap [KRL-102] (link): no CLI; codes are not recoverable. |
| Session version, latency, uptime, service rows, effective destinations and grant candidates | `GET O/link` | — | — | — | — | S | Gap [KRL-100] (link_inventory): status and traffic are not session inventory. Private dial addresses excluded. |
| Change role and relay host | `POST O/link/role` | `PUT /link/role` | `krill_link_set_role` | — | operator | S | Gap [KRL-102] (link): CLI missing; may interrupt connections. |
| Issue pairing code | `POST O/link/codes` | `POST /link/pairing-codes` | `krill_link_pairing_code` | — | operator | S | Gap [KRL-102] (link): protected CLI transfer. Never auto-retry or send the secret through a model. |
| Pair client | `POST O/link/pair` | `POST /link/pair` | `krill_link_pair` | — | operator | S | Gap [KRL-102] (link): protected CLI transfer; API fixes link_host:443. |
| Remove peer | `POST O/link/peers/{peerID}/remove` | `POST /link/peers/{name}/remove` | `krill_link_remove_peer` | — | operator | S | Gap [KRL-102] (link): no CLI; name rather than UI peer ID. |
| Forget relay | `POST O/link/forget` | `POST /link/unpair` | `krill_link_unpair` | — | operator | S | Gap [KRL-102] (link): no CLI; client side only. |
| Replace destinations | `POST O/link/destinations`, `POST O/link/destinations/remove` | `PUT /link/destinations` | `krill_link_set_destinations` | — | operator | S | Gap [KRL-102] (link): no CLI; whole set, empty clears. |
| Replace org grants | `POST O/link/grants` | `PUT /link/org-grants` | `krill_link_set_org_grants` | — | operator | S | Gap [KRL-102] (link): no CLI; whole set, empty clears. |
| Inspect app egress | `GET A/` | `GET /apps/{ref}/link` | `krill_app_link` | — | read | S | Gap [KRL-102] (link): no CLI; granted client org only. |
| Save app egress | `POST A/link` | `PUT /apps/{ref}/egress` | `krill_app_set_egress` | — | write | S | Gap [KRL-102] (link): no CLI; granted client org, may affect traffic immediately. |
| Inspect relay traffic | `GET O/link` | `GET /link/traffic` | `krill_link_traffic` | `link traffic` | operator | S | Covered: peer required; compare same counter set, do not attribute overflow. |
| Ingress status and admission | — | `GET /link/ingress` | `krill_link_ingress_status` | `link ingress status` | operator | SF | Exception: no panel lifecycle; not a DNS, TLS or webhook probe. |
| Reserve relay host | — | `POST /link/ingress/reserve` | `krill_link_ingress_reserve` | `link ingress reserve` | operator | S | Exception: no panel lifecycle; expected peer ID required. |
| Release relay host | — | `POST /link/ingress/release` | `krill_link_ingress_release` | `link ingress release` | operator | S | Exception: no panel lifecycle; no IP filter editing. |
| Prepare client | — | `POST /link/ingress/prepare` | `krill_link_ingress_prepare` | `link ingress prepare` | operator | S | Exception: no panel lifecycle; request ID and expected head. |
| Read operation or head | — | `GET /link/ingress/operations/{id}` | `krill_link_ingress_operation` | `link ingress operation` | operator | SFR | Exception: no panel lifecycle; current is read-only. |
| Start trial | — | `POST /link/ingress/start` | `krill_link_ingress_start` | `link ingress start` | operator | SF | Exception: no panel lifecycle; replay only in fixed. |
| Confirm trial | — | `POST /link/ingress/confirm` | `krill_link_ingress_confirm` | `link ingress confirm` | operator | SF | Exception: no panel lifecycle; witness and deadline required. |
| Return | — | `POST /link/ingress/return` | `krill_link_ingress_return` | `link ingress return` | operator | SFR | Exception: no panel lifecycle; no automatic next attempt. Release does not prove readiness. |

**Fixed ingress is not stock.** The panel needs its configured host and trusted gateway. Only
listed mounts remain; seeing a page is not proof that its ordinary controls work. After bearer
authentication, unavailable writes get 423 and unavailable GET routes are hidden. MCP omits
unavailable tools and locks calls. Fixed REST Deploy needs the selected settled image service,
a different preloaded native tag, supported placement/mounts and no pre-deploy command. It does
not apply env drafts. **Return-only** exposes just operation lookup and return if reachable,
not login, status or Deploy. See the [runbook](agent-api.md#link-ingress-lifecycle-krl-057).

## Local and machine-only surfaces

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| Save token | — | — | — | `login` | — | local | Exception: stores an existing token after whoami validation, not a password exchange. |
| Manage contexts | — | — | — | `context`, `context use`, `context rm=logout` | — | local | Exception: local storage, not server revocation. |
| Initialize | — | — | — | `init` | — | local | Exception: writes a project file after app discovery, not app creation. |
| Client version | — | — | — | `version` | — | local | Exception: local binary, not the server release. |
| Static assets | `* /static/*` | — | — | — | — | SF | Exception: browser resources, not application actions. |
| External hook delivery | `POST /webhooks/github/{appID}`, `POST /webhooks/deploy/{appID}` | — | — | — | — | S | Exception: separately authenticated events, not bearer commands. |
| Gateway and egress configuration | `GET /_krill/gateway/config`, `GET /_krill/link/egress-config` | — | — | — | — | SF | Exception: private provider protocols, not read APIs. |
| Alloy configuration | `GET /_krill/alloy/apps` | — | — | — | — | S | Exception: private collector protocol. |
| Installed gateway snapshot | `GET /_krill/gateway/ingress` | — | — | — | — | F | Exception: private provider protocol. |

Cobra-generated help and completion, local build, registry push and dry-run are not remote
actions. Direct upload is refused ([KRL-025]). `krill ingress` is the host binary, not
`krill-cli`; systemd, gateway-client rotation, DNS and off-host recovery remain separate.

## Updating the contract

1. Edit the affected rows here in the same change as the action. Keep the eight columns,
   backtick each path/tool/command, separate entries with comma-space and use `—` for absence.
   Add the matching response type pair in `internal/krillcli/client/client_drift_test.go` for
   copied JSON. Link traffic and ingress pass through raw JSON; test those on the wire instead.
2. For missing coverage use `Gap [KRL-NNN] (area): reason` and a reference below to the exact
   open card. `area` names the planned CLI file family in that card's `touches` (for example,
   `link` for `internal/krillcli/cli/link*.go`, not `provision`). The check requires that scope
   and this matrix, resolves the Markdown path and task ID, requires `status: backlog` with
   outstanding Acceptance and rejects `Task:` trailers in available first-parent history
   (history can be shallow or absent in archives). Close gaps by updating the row, never
   by accepting a new count. Review `Exception:`
   rows separately with the access owner before changing a boundary, especially F and R.
   Include the effect, denial and role tests and update both guides and the operator skill.
3. Run `make test`. `TestAgentSurface` walks actual chi mounts, probes each mounted method
   for each known app suffix and reads `tools/list` at `/mcp` and a path under `/mcp/*`.
   `TestCommandCoverage` walks Cobra, including runnable parents and aliases.
   These check inventory, not every argument or effect. A new branch behind an unchanged
   wildcard outside the app verb dictionary, a new form field, query switch or flag requires
   an explicit case. No registrations or grants are generated from this document.

## Evidence and completion

Local PostgreSQL and HTTP fixtures are not a live installation. [KRL-105] owns disposable
end-to-end acceptance, [KRL-061] the two-installation round trip, [KRL-014] CI, diagnostics and
provisioning, [KRL-015] real registry delivery and [KRL-012] database migration.

[KRL-012]: ../../tasks/KRL-012-live-db-volume-move.md
[KRL-014]: ../../tasks/KRL-014-live-agent-api-ci-diagnostics.md
[KRL-015]: ../../tasks/KRL-015-live-krill-cli-local-build.md
[KRL-025]: ../../tasks/KRL-025-cli-direct-image-upload.md
[KRL-061]: ../../tasks/KRL-061-api-only-operator-acceptance.md
[KRL-071]: ../../tasks/KRL-071-app-sources-api.md
[KRL-072]: ../../tasks/KRL-072-app-build-inputs-api.md
[KRL-073]: ../../tasks/KRL-073-app-autodeploy-api.md
[KRL-074]: ../../tasks/KRL-074-app-domain-paths-api.md
[KRL-075]: ../../tasks/KRL-075-app-domain-protection-api.md
[KRL-076]: ../../tasks/KRL-076-db-instances-api.md
[KRL-077]: ../../tasks/KRL-077-db-instance-settings-api.md
[KRL-078]: ../../tasks/KRL-078-db-node-move-api.md
[KRL-079]: ../../tasks/KRL-079-logical-db-links-api.md
[KRL-080]: ../../tasks/KRL-080-buckets-links-api.md
[KRL-081]: ../../tasks/KRL-081-bucket-key-rotation-api.md
[KRL-082]: ../../tasks/KRL-082-backup-destinations-api.md
[KRL-083]: ../../tasks/KRL-083-backup-schedules-api.md
[KRL-084]: ../../tasks/KRL-084-backup-recovery-api.md
[KRL-085]: ../../tasks/KRL-085-bucket-restore-api.md
[KRL-086]: ../../tasks/KRL-086-state-backup-settings-api.md
[KRL-087]: ../../tasks/KRL-087-workspace-catalog-api.md
[KRL-088]: ../../tasks/KRL-088-environment-clone-api.md
[KRL-089]: ../../tasks/KRL-089-systems-topology-api.md
[KRL-090]: ../../tasks/KRL-090-org-members-api.md
[KRL-091]: ../../tasks/KRL-091-own-token-controls-api.md
[KRL-092]: ../../tasks/KRL-092-source-credentials-api.md
[KRL-093]: ../../tasks/KRL-093-cluster-nodes-api.md
[KRL-094]: ../../tasks/KRL-094-firewall-controls-api.md
[KRL-095]: ../../tasks/KRL-095-panel-domain-api.md
[KRL-096]: ../../tasks/KRL-096-cluster-monitoring-api.md
[KRL-097]: ../../tasks/KRL-097-observability-controls-api.md
[KRL-098]: ../../tasks/KRL-098-app-metrics-api.md
[KRL-099]: ../../tasks/KRL-099-notification-controls-api.md
[KRL-100]: ../../tasks/KRL-100-link-session-inventory-api.md
[KRL-101]: ../../tasks/KRL-101-cli-provision.md
[KRL-102]: ../../tasks/KRL-102-cli-link-controls.md
[KRL-103]: ../../tasks/KRL-103-cli-remote-deploy.md
[KRL-105]: ../../tasks/KRL-105-browser-free-acceptance.md
