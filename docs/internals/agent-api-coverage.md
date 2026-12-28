# Managing Krill without a browser

**Baseline: v0.22.0 (`78e56cb`), 2026-12-28. Source inventory, not a live test.**
The [roadmap](../../ROADMAP.md#browser-free-management) sets the goal. This is the gap register:
update the affected rows with each change, not just the tool count. The [API notes](agent-api.md)
explain the contracts; the [operator skill](../../skills/krill-deploy/SKILL.md) describes how to use them.

- **Available**: a named entry exists for that action in stock Krill. **Partial**: a subset, read instead of write, or a missing client. **UI only**: no agent operation. `—` means no equivalent on that surface.
- **Local**: work done by the client or host, not another server operation. **Excluded**: deliberate boundary of the goal, with the reason given. **Unverified**: no runtime inference from registration, a saved setting or an accepted job. All rows here are live-unverified by this inventory, including ones with separate historical evidence.
- REST paths are relative to `/api/v1`. `{ref}` is an app ID or `project/environment/app`; `{project}` and `{env}` are names. CLI omits `krill-cli` and optional flags. Rows describe effects, not HTML fragments, polling intervals or presentation. A task in the last column owns the indicated **gap**, not the already working part.
- Both remote transports need the agent API enabled and a bearer token. Read is org-scoped. Write requires live org admin/owner and `write` or `provision`; provision requires `provision` and that role. A valid **operator** can do both in its org and designated instance operations only with **both** live org admin/owner and instance admin. Losing either leaves at most org read while still a member. Check on each request, including an open MCP session. A foreign object is 404 after the access gate. `can_write` alone does not prove provision or operator access.

## Identity and workspace

| UI action | REST | MCP | CLI | Coverage and boundary |
|---|---|---|---|---|
| Identify current organization, role, installation | `GET /whoami` | `krill_whoami` | `whoami` | Available; token identity, not browser identity. |
| Home, list/switch organizations, create organization | — | — | `context use NAME` (local only) | Excluded: an org bearer cannot enumerate other memberships, cross tenants or create a new scope. Bootstrap separately; KRL-031 concerns creation limits. |
| Sign in/out; change own or forced password (both page variants); change language | — | — | — | Excluded: cookie session, personal credentials and browser preference. CLI login is not a password exchange. |
| Settings overview, page shortcuts, jump to results | — | — | — | Excluded: navigation only. Resource search and individual settings are below. |
| List members; add an existing user; change role; remove membership | — | — | — | UI only · [KRL-090]. No implicit owner grant or global user management. |
| Create a new account with a temporary password; hand over ownership | — | — | — | Excluded: human bootstrap and privilege transfer, not delegated token powers. |
| List and revoke own org tokens | — | — | — | UI only · [KRL-091]. Local context removal does not revoke. |
| Mint a token and see it once | — | — | — | Excluded: no bearer minting its successor or escalating its scope. |
| Dashboard, search resources, list/open projects and environments, settings, counts, status refresh (including empty environments) | `GET /apps`, `GET /apps/{ref}` | `krill_list_apps`, `krill_app_status` | `apps`, `status` | Partial: app paths are not a catalog · [KRL-087]. Cluster strip belongs to monitoring. |
| Create/rename project; create environment | — | — | — | UI only · [KRL-087]. |
| Clone environment, review clone and missing settings | — | — | — | UI only · [KRL-088]. No copied production data or implicit deploy. |
| Delete project/environment/app, optionally destroy app data | — | — | — | Excluded: cascading services, volumes, logical databases, keys or schedules; retain human teardown. |
| Environment canvas, system membership and dependencies; admin topology and project filter | `GET /apps/{ref}/config` | `krill_app_config` | `config` | Partial: modeled links for one app only · [KRL-089]. KRL-006 is the separate Link visualization. |
| Create/rename/delete system, add/remove app | — | — | — | UI only · [KRL-089]. Removing a grouping must never remove an app. |

## Applications and releases

| UI action | REST | MCP | CLI | Coverage and boundary |
|---|---|---|---|---|
| List apps; inspect app, domains, replicas, tasks, health, usage | `GET /apps`, `GET /apps/{ref}` | `krill_list_apps`, `krill_app_status` | `apps`, `status [APP]` | Available; recent tasks and probes are best effort, unknown is not zero. |
| Read saved source, limits, placement, checks, mounts and owners, ports, runtime revision, links, domains and pending sections | `GET /apps/{ref}/config` | `krill_app_config` | `config [APP]` | Available, redacted. Pending can be unknown. Write gaps below. |
| Create image app | `POST /environments/{project}/{env}/apps` | `krill_create_app` | — | Partial · [KRL-101] CLI. Provision; optional registry and primary domain, no deploy. Initial env is a separate draft (`env-batch` for several keys). |
| Create Git/Dockerfile app; change repo, branch, Dockerfile path or image repository on deploy | `GET /apps/{ref}/config`, `POST /apps/{ref}/deploy` | `krill_app_config`, `krill_deploy` | `config`, `deploy` (image flow) | Partial: sanitized read, deploy saved source or change tag only · [KRL-071]. |
| List registry tags; select/clear registry or Git credential on an existing app | `GET /apps/{ref}/config` | `krill_app_config` | `config` | Partial: registry name, not tag discovery or binding · [KRL-092]. |
| List/create/delete registries and Git credentials | — | — | — | UI only · [KRL-092]. Never retrieve credentials. |
| Save build arguments and BuildKit secrets | `GET /apps/{ref}/config` | `krill_app_config` | `config` | Partial: names only · [KRL-072]. Local `deploy --build-arg` does not save server settings. |
| Inspect, enable/disable auto-deploy, regenerate webhook secret | — | — | — | UI only · [KRL-073]. Secret display/export excluded; external hook delivery is not a settings API. |
| Deploy saved source (cached build or pull), optionally set image tag | `POST /apps/{ref}/deploy` | `krill_deploy` | `deploy` / `up` | Partial · [KRL-103]. CLI requires project and Docker, image flow even with `--skip-build --skip-push`; no plain remote deploy. Queue admission is not convergence. |
| Rebuild Dockerfile without cache | `POST /apps/{ref}/rebuild` | `krill_rebuild` | `rebuild [APP]` | Available. Image rebuild is refused by this API; use Deploy to pull an image. UI image Rebuild re-pulls as a normal image deploy (`internal/deploy/deployer.go:401–403`). |
| Reload; stop | `POST /apps/{ref}/reload`, `POST /apps/{ref}/stop` | `krill_reload`, `krill_stop` | `reload`, `stop` | Partial · [KRL-103]. Reload of a stopped app deploys; CLI discards the returned action and deployment ID. Stop cancels unapplied work. |
| Apply saved settings; roll back selected release | `POST /apps/{ref}/apply-settings`, `POST /apps/{ref}/rollback` | `krill_apply_settings`, `krill_rollback` | `apply-settings APP`, `rollback APP DEPLOYMENT_ID` | Available (KRL-058). Both require `--expected-latest-deployment-id`; keep the precondition on retry. Apply uses the pinned image; rollback restores historical runtime/env, not data or routes. |
| Runtime logs, filter, wait for a line | `GET /apps/{ref}/logs` | `krill_app_logs` | `logs [APP]` | Partial by design: bounded windows, `contains` or new-line `wait_for`, not indefinite WebSocket follow. Raw application output may itself contain secrets. |
| List deployments, open attempt, follow status and build logs | `GET /apps/{ref}/deployments`, `GET /deployments/{deployID}` | `krill_deployments`, `krill_deployment_status` | `deployments`, `deployment ID --watch` | Partial by design: status wait and bounded log tail, not full live console export; `settling` is still running. [KRL-014] covers CI and diagnostics. |
| Open interactive terminal | — | — | — | Excluded: arbitrary exec and secret access. |
| List env keys and origins; set/remove one literal | `GET /apps/{ref}/env`, `POST /apps/{ref}/env` | `krill_list_env`, `krill_set_env` | `env`, `env set`, `env rm` | Available, draft only. Never return values; existing CLI set uses argv, not a secret channel. |
| Save several env edits atomically | `PUT /apps/{ref}/env-batch` | `krill_batch_env` | `env batch APP` | Available ([KRL-060]). Write, `expected_revision` from config, JSON stdin. Literal edits only; no value export. |
| Review/change public vs secret classification for cloning | — | — | — | UI only · [KRL-088]. Single-key API edits preserve classification and default new keys to secret. |
| Attach/detach named volume, change owner | `PUT /apps/{ref}/volumes` | `krill_set_volume` | `set-volume APP` | Available ([KRL-060]). Operator, config revision and JSON stdin. Owner in config; detach keeps data, refuses schedules. |
| Publish/remove TCP/UDP host port | `PUT /apps/{ref}/ports` | `krill_set_port` | `set-port APP` | Available ([KRL-060]). Operator, config revision and JSON stdin. No firewall change. |
| Change healthcheck | `PUT /apps/{ref}/healthcheck` | `krill_set_healthcheck` | `set-healthcheck APP` | Available ([KRL-060]). Operator, config revision and JSON stdin. Timings readable; command write-only. |
| Set CPU, memory, replicas, restart condition/attempts | `PUT /apps/{ref}/resources` | `krill_set_resources` | `set-resources APP` | Available ([KRL-069]). Operator in this org, config revision, JSON stdin. Draft only; empty limit restores inheritance. Read effective values and sources via config, not live usage. |
| Select any/pinned/global placement and reconcile node labels | `GET`, `PUT /apps/{ref}/placement` | `krill_app_placement`, `krill_set_placement` | `placement APP`, `set-placement APP` | Available ([KRL-070]). Both operator in this org. Use the placement revision and full eligible IDs, JSON stdin. Check `label_sync.status`: labels can move or stop tasks immediately; no deploy. |
| Override container command or pre-deploy command | — | — | — | Excluded: arbitrary code on a later deploy, not ordinary resource fields. Never expose stored commands. |

## Routing and data

| UI action | REST | MCP | CLI | Coverage and boundary |
|---|---|---|---|---|
| Inspect DNS and gateway TLS | `GET /apps/{ref}/domain-status` | `krill_domain_status` | `domains [APP]` | Available; not proof of external routing or delivery. |
| Add domain with TLS, exposure and paths | `POST /apps/{ref}/domains` | `krill_add_domain` | — | Partial · [KRL-101] CLI. Provision; repeat is not an edit. |
| Read host revision; set TLS, exposure, redirect, primary | `GET /apps/{ref}/domain-settings?host=HOST`, `PUT /apps/{ref}/domain-settings` | `krill_domain_settings`, `krill_set_domain` | `domain-settings APP HOST`, `set-domain APP HOST SETTING BOOL --expected-revision REV` | Available (KRL-059). TLS is host-wide, exposure keeps paths, primary only `true`. Check `label_sync`; route remains unverified. |
| Replace paths on existing domain; remove secondary domain | `GET /apps/{ref}/domain-settings?host=HOST` | `krill_domain_settings` | `domain-settings` | Partial: read only for paths; no removal · [KRL-074]. |
| Add/remove basic-auth user; set/clear IP allowlist | `GET /apps/{ref}/domain-settings?host=HOST` | `krill_domain_settings` | `domain-settings` | Partial: protection kinds only · [KRL-075]. |
| List/inspect DB servers, status, runtime and deploy logs; create, deploy, start, stop | — | — | — | UI only · [KRL-076]. App logs do not cover DB services. |
| Change DB image/version or publish/clear data and console ports | — | — | — | UI only · [KRL-077]. Changes can redeploy and expose data. |
| Move DB instance and volume | — | — | — | UI only · [KRL-078]. Source destruction excluded; [KRL-012] tests migration itself. |
| List/open logical DBs, usage, connection budget and advisory locks | `GET /apps/{ref}/config` | `krill_app_config` | `config` | Partial: linked targets only · [KRL-079]. |
| Create logical Postgres DB on existing server | `POST /environments/{project}/{env}/databases` | `krill_create_database` | — | Partial · [KRL-101] CLI. Provision, not server creation. |
| Add DB link to env variable | `POST /apps/{ref}/db-links` | `krill_link_database` | — | Partial · [KRL-101] CLI. Provision: same-env Postgres or org non-Postgres server fields, not bucket links. |
| Inspect/remove DB links | `GET /apps/{ref}/config` | `krill_app_config` | `config` | Partial: named links, no unlink · [KRL-079]. |
| List/open buckets, consumers, create or import; add/remove bucket links | `GET /apps/{ref}/config` | `krill_app_config` | `config` | Partial: linked names/fields only · [KRL-080]. |
| Rotate bucket key; revoke previous key | — | — | — | UI only · [KRL-081]. Distinct decisions, no key disclosure. |
| Reveal connection strings, root or bucket keys; drop DB, server or bucket including cascade/data options | — | — | — | Excluded: direct credential access or irreversible teardown, including removal of generated users. |
| List/create/delete org S3 destinations | `GET /backups` | `krill_list_backups` | `backups` | Partial: referenced destination names only · [KRL-082]. |
| List database, volume and bucket backup configurations and results | `GET /backups` | `krill_list_backups` | `backups` with `--app` or `--env` | Available; schedule, retention, enabled, running and last results, not an object catalog. |
| Run configured backup | `POST /backups/{kind}/{backupID}/run` | `krill_backup_now` | `backups run KIND ID --wait` | Available. Retention applies; compare `started_at` with final `last_run_at`, not just last success. |
| Add, enable/disable, remove schedules; choose prefix and retention for all three kinds | `GET /backups` | `krill_list_backups` | `backups` | Partial: no configuration writes · [KRL-083]. |
| List DB/volume objects; restore selected DB/volume copy | — | — | — | UI only · [KRL-084] for catalog and safe recovery contract. In-place replacement is not delegated by default. |
| List complete bucket snapshots; restore into a new empty bucket | — | — | — | UI only · [KRL-085]. No overwrite or automatic relink. |
| Download DB/volume backup | — | — | — | Excluded: bulk tenant data and secrets, not diagnostics. |

## Operators and telemetry

Updates and Krill state backups require a live operator, not just a provision token. The same
instance boundary applies to nodes, firewall, panel domain, monitoring and observability.

| UI action | REST | MCP | CLI | Coverage and boundary |
|---|---|---|---|---|
| Check Krill version, blockers and update status; refresh | `GET /updates`, `POST /updates/check` | `krill_update_status`, `krill_update_check` | `update status`, `update check` | Available (KRL-053). Cached vs manual (once/min); newer need not be installable. UI-only check timestamps, installer hints and last-result text are excluded: use blocker codes and the exact operation receipt, not an unrelated last job. |
| Install checked latest; roll back Krill to previous; inspect operation | `POST /updates/install`, `POST /updates/rollback`, `GET /updates/operations/{id}` | `krill_update_install`, `krill_update_rollback`, `krill_update_operation` | `update install TAG UUID`, `update rollback TAG UUID`, `update operation UUID` | Available on eligible installations. Exact expected tag, same UUID on retry; 202 or CLI exit 0 can still mean running. Reconnect and require `confirmed`; `unknown` is inconclusive. No installer boundary bypass, arbitrary version or backup override. |
| Inspect readiness, run Krill state backup, check run | `GET /state-backup`, `POST /state-backup/runs`, `GET /state-backup/runs/{id}` | `krill_state_backup_overview`, `krill_state_backup_run`, `krill_state_backup_status` | `state-backup status`, `state-backup run UUID --wait`, `state-backup status UUID` | Available (KRL-054). Only ready/enabled/busy and exact UUID results. Manual runs apply retention even when paused. `stored` is not a restore test. Retry only the same UUID; `unknown` is not a snapshot. |
| Configure state storage, age recipient, schedule and retention; pause/resume; inspect recent runs and next run | `GET /state-backup` | `krill_state_backup_overview` | `state-backup status` | Partial: flags only · [KRL-086]. State restore stays offline: replacing the running authority is not an API action. |
| List nodes, tasks, checks and MTU; set display label, drain/activate, join/remove worker | — | — | — | UI only · [KRL-093]. No arbitrary SSH, key return, forced removal or manager drain. |
| Firewall status/drift, lockdown, confirm control plane, reopen cluster | — | — | — | UI only · [KRL-094]. Preserve dead-man switch and fresh connection proof. |
| Panel domain status, set/confirm/disable, IP restrictions, HSTS; close/confirm/open direct port or record manual opening | — | — | — | UI only · [KRL-095]. Domain proof and direct-port confirmation are not interchangeable. |
| Cluster summary, monitoring series, node and service breakdown | `GET /apps/{ref}` | `krill_app_status` | `status` | Partial: app usage, not operator monitoring · [KRL-096]. |
| Node agent and collector status/coverage; save metrics/log targets, check, enable/disable | — | — | — | UI only · [KRL-097]. No secrets or arbitrary probes. |
| App metrics status, enable/disable, add/delete endpoints, choose token env, rotate token | — | — | — | UI only · [KRL-098]. App health/usage is not scrape status. |
| Telegram settings, event choices, thresholds, language, digest schedule/preview, test and send digest now | — | — | — | UI only · [KRL-099]. Org admin; infrastructure data and switches require operator. |

## Link and alternate runtimes

All instance Link and ingress operations require a live operator. App egress is the org-scoped exception.

| UI action | REST | MCP | CLI | Coverage and boundary |
|---|---|---|---|---|
| Role, peers, open-code metadata, certificates, client status, destinations and grants | `GET /link` | `krill_link_status` | — | Partial · [KRL-102] CLI. Operator; no recoverable code. |
| Inspect session version, latency, uptime, service rows, effective destinations and grant candidates | `GET /link`, `GET /link/traffic?peer=PEER` | `krill_link_status`, `krill_link_traffic` | `link traffic PEER` | Partial: not the panel's session/service inventory · [KRL-100]. Raw listener/dial addresses excluded as private infrastructure. |
| Change role and relay hostname | `PUT /link/role` | `krill_link_set_role` | — | Partial · [KRL-102] CLI. Can interrupt connections. |
| Issue pairing code; pair client | `POST /link/pairing-codes`, `POST /link/pair` | `krill_link_pairing_code`, `krill_link_pair` | — | Partial · [KRL-102] protected CLI transfer. Existing issuance returns a one-time secret, never auto-retry or route through model context. UI dial-address override excluded: API fixes `link_host:443`. |
| Remove peer; forget relay locally | `POST /link/peers/{name}/remove`, `POST /link/unpair` | `krill_link_remove_peer`, `krill_link_unpair` | — | Partial · [KRL-102] CLI. Separate sides; remove by name, not UI peer ID. |
| Add/remove relay destination; grant/revoke organization | `PUT /link/destinations`, `PUT /link/org-grants` | `krill_link_set_destinations`, `krill_link_set_org_grants` | — | Partial · [KRL-102] CLI. Whole sets, not deltas; `[]` clears. |
| Inspect app egress; save selection | `GET /apps/{ref}/link`, `PUT /apps/{ref}/egress` | `krill_app_link`, `krill_app_set_egress` | — | Partial · [KRL-102] CLI. Granted client org, read/write respectively. May affect traffic immediately; pending is not reachability. |
| Inspect relay traffic by peer, service and destination | `GET /link/traffic?peer=PEER` | `krill_link_traffic` | `link traffic PEER` | Available (KRL-055). Compare same peer and counter set; overflow is not attributable. |
| Ingress status/admission (operator API, no equivalent panel workflow) | `GET /link/ingress` | `krill_link_ingress_status` | `link ingress status` | Available (KRL-056). Not a public DNS, TLS or webhook probe. |
| Reserve/release relay host | `POST /link/ingress/reserve`, `POST /link/ingress/release` | `krill_link_ingress_reserve`, `krill_link_ingress_release` | `link ingress reserve`, `link ingress release` | Available (KRL-057); expected peer ID required, no IP filter editing. |
| Prepare client; read operation/head | `POST /link/ingress/prepare`, `GET /link/ingress/operations/{id}` | `krill_link_ingress_prepare`, `krill_link_ingress_operation` | `link ingress prepare`, `link ingress operation ID` | Available. Request ID and expected head; `current` for reads, exact operation ID for writes. |
| Start trial; confirm; return | `POST /link/ingress/start`, `POST /link/ingress/confirm`, `POST /link/ingress/return` | `krill_link_ingress_start`, `krill_link_ingress_confirm`, `krill_link_ingress_return` | `link ingress start ID`, `link ingress confirm ID`, `link ingress return ID --attempt N` | Available. Admission may disconnect; witness and deadline required, no automatic next attempt. Release does not prove stock readiness. |

**Installed fixed ingress is not stock** (KRL-052). The reduced panel retains login/account,
navigation, project/app views, logs, history, panel-domain read and draft env save. With the API enabled,
REST and MCP allow only identity, app list/status/logs/config/env keys/history, deployment status,
single env draft writes, ingress status, operation, start **replay**, confirm and return. Other agent
requests are locked (REST hides GET with 404 and rejects writes with 423 after auth; omitted MCP tools, locked calls). In particular there are
no update, state backup, ordinary release, provision or domain writes. Do not widen this allowlist.

One deliberate **REST-only** exception is `POST /apps/{ref}/deploy` for the selected image app: a different,
preloaded native tag, settled canonical service, supported placement/mounts, no pre-deploy command;
it preserves the running environment, not draft edits. No `krill_deploy` here or dedicated CLI flow.
In **return-only** recovery even status and login disappear: just operation lookup and return on the
existing management listener if reachable. Host recovery may be necessary. See the [runbook](agent-api.md#link-ingress-lifecycle-krl-057).

## Local and machine-only surfaces

| UI action | REST | MCP | CLI | Coverage and boundary |
|---|---|---|---|---|
| — | `GET /whoami` (validation) | — | `login` | Local storage of an existing token from stdin, not token issuance. |
| — | — | — | `context`, `context use`, `context rm` (alias `context logout`) | Local list, switch and removal, not token revocation. |
| — | `GET /apps` (discovery) | — | `init` | Local project file, not app creation. |
| — | — | — | `version` | Local client version, not the server release. |
| — | `POST /apps/{ref}/deploy` (last step) | — | `deploy` / `up`, `--dry-run`, local build and registry push | Local delivery; [KRL-015] tests this. `--upload` is refused, not a working endpoint · [KRL-025]. |
| External GitHub push / CI deploy hook | `POST /webhooks/github/{appID}`, `POST /webhooks/deploy/{appID}` (outside v1) | — | — | Excluded: independently authenticated incoming events, not bearer commands. |
| Gateway, Link sidecar and Alloy configuration feeds | `GET /_krill/gateway/config`, `GET /_krill/gateway/ingress` (fixed), `GET /_krill/link/egress-config`, `GET /_krill/alloy/apps` (outside v1) | — | — | Excluded: private provider protocols, not read APIs. |
| — | — | — | `krill ingress` (host binary, **not** `krill-cli`) | Local reserve/start/status/confirm/return and gateway-client rotation; recovery, systemd, external DNS and off-host storage are not agent endpoints. |

## Evidence and completion

At `78e56cb` follow `internal/server/server.go:364–457,461–683` through `api_handlers.go:197–261`,
`api_ingress.go:21–80` and `client_ingress_provider.go:78–155` in that directory. Check
`cmd/krill/ingress_handoff.go:380–450` for special Deploy. Compare `internal/api/identity.go:55–66`,
`provision.go:38–112`, `actions.go:38–117` and `config.go:23–119` in that package with
`internal/mcpsrv/server.go:56–85`, `tools.go:149–215`, `ingress.go:13–41`, `update.go:12–29` and
`statebackup.go:14–41`. Include generated names, not just literal tool strings. Check
`internal/krillcli/cli/root.go:159–184`, command children including `link.go:45–86`, `update.go:11–34`
and `internal/krillcli/deployflow/up.go:139–185` before claiming a command works for a case.

[KRL-104] owns drift detection. [KRL-105] owns the new end-to-end evidence on a disposable installation.
[KRL-061] separately owns the two-installation update/rollback and polling/webhook round trip;
[KRL-014] and [KRL-015] retain their CI, diagnostics, provisioning and real-registry checks.
An unresolved owner decision, a missing client or an unverified required scenario is not parity.

[KRL-012]: ../../tasks/KRL-012-live-db-volume-move.md
[KRL-014]: ../../tasks/KRL-014-live-agent-api-ci-diagnostics.md
[KRL-015]: ../../tasks/KRL-015-live-krill-cli-local-build.md
[KRL-025]: ../../tasks/KRL-025-cli-direct-image-upload.md
[KRL-060]: ../../tasks/KRL-060-app-runtime-settings-api.md
[KRL-061]: ../../tasks/KRL-061-api-only-operator-acceptance.md
[KRL-069]: ../../tasks/KRL-069-app-resources-api.md
[KRL-070]: ../../tasks/KRL-070-app-placement-api.md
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
[KRL-104]: ../../tasks/KRL-104-agent-surface-drift.md
[KRL-105]: ../../tasks/KRL-105-browser-free-acceptance.md
