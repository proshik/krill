# Applications and releases

[Matrix key and mode definitions](../agent-api-coverage.md) · [REST, MCP and CLI guide](../../guides/agent-api/apps.md)

App operations use `apiVerbs` and `SplitAppRef`, not independent chi suffix mounts. A valid three-part path wins over a coincident verb. Keep fixed dispatch separate.

For the seven app writes below, send [one exact object](../agent-api.md#application-write-bodies-krl-107)
(up to 64 KiB). Only MCP includes the required string `app`. Stock Deploy accepts
`{}` or an optional string `tag`; Rebuild, Reload and Stop take `{}`. Those four
also accept an empty REST body. Fixed Deploy instead needs `{"tag":"v2"}` with a
new preloaded local tag. Apply and Rollback require integer `expected_latest_deployment_id`
(0 for empty history); Rollback also needs positive integer `source_deployment_id`.
Use exact int64 values. Single env takes `key` with string `value` (including
`""`) or `remove:true` without `value`. Nulls, extra or repeated fields and
trailing data are invalid.

[Stock lifecycle](../agent-api.md#stock-application-lifecycle-krl-110) uses cookie
admin/owner in the panel even with the API off, and a live write grant in the
app's organization over REST and MCP. The job carries an accepted image tag.
The panel queues an explicit Git or image override with the job and persists it only
on admission; stock Agent Deploy does not edit Git settings. A producer that read
coordinates before admission checks them again under the queue's admission lock.

[Source operations](../../guides/agent-api/apps.md#create-or-change-a-source)
are stock-only. Source reads use a single tenant-scoped snapshot containing the
coordinate and source revision (row version, app and org; no secret contents).
The two writes require `operator` and both live admin roles, also for previously
issued tokens. REST checks the level before reading the body, MCP uses the
carrying request's identity, and the service locks and rechecks the live grant
and expiry in the write transaction. Create uses the same exclusive primary-host
reservation as the panel, with natural-key comparison on retry. Source save
holds the gateway fence and deploy admission lock through commit, refuses a
running attempt or `via_relay`, and leaves the live spec alone. The source revision
is distinct from config revisions and deployment IDs. No automatic retry.

The six [conditional saves](../agent-api.md#conditional-application-settings-krl-108)
use one exact JSON object (64 KiB, protected stdin in the CLI). Use the config
revision for env batches, volumes, ports, healthcheck and resources; use the
separate placement revision for placement. Never auto-retry. Only placement
also reconciles node labels, after commit. None deploys.

The panel's [Advanced and Variables forms](../ui.md#conditional-application-forms-krl-109)
replace full sections with the same runtime precondition. These API saves do not
classify keys. Fixed allows the Variables form but not Advanced; return-only
has neither. Single-key API edits use the latest locked text but have no
precondition, so they cannot detect stale intent for the same key.

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| List apps | `GET E` | `GET /apps` | `krill_list_apps` | `apps` | read | SF | Covered: not a workspace catalog. |
| Inspect saved settings | `GET A/` | `GET /apps/{ref}/config` | `krill_app_config` | `config` | read | SF | Covered: redacted; pending can be unknown, revision can be absent. |
| Inspect saved source and revision | — | `GET /apps/{ref}/source` | `krill_app_source` | `source` | read | S | Exception: API-only conditional editor; only safe coordinates, revision is not a deployment ID. |
| Create a Git application | `POST E/apps` | `POST /environments/{resourceID}/git-apps` | `krill_create_git_app` | `create-git-app` | operator | S | Covered: confirmed draft, internal primary host, exact repeat returns existing. |
| Change saved source coordinates | `POST A/deploy` | `PUT /apps/{ref}/source` | `krill_set_app_source` | `set-source` | operator | S | Covered: same type, confirmed draft with expected revision; panel still combines edit and Deploy. |
| List tags; manage and bind registry or Git credentials | `GET A/tags`, `POST A/registry`, `POST A/git-credential`, `GET O/registries`, `POST O/registries`, `POST O/registries/{regID}/delete`, `GET O/git-credentials`, `POST O/git-credentials`, `POST O/git-credentials/{gcID}/delete` | — | — | — | — | S | Gap [KRL-092] (source_credentials): config shows registry name only. Never retrieve credentials. |
| Save build arguments and secrets | `POST A/build` | — | — | — | — | S | Gap [KRL-072] (build_inputs): names only in config; local build flags do not persist. |
| Read auto-deploy status | `GET A/` | `GET /apps/{ref}/autodeploy` | `krill_app_autodeploy` | `autodeploy` | read | S | Covered: live membership; kind, desired state, credential presence and revision only. |
| Enable or disable auto-deploy | `POST A/autodeploy/enable`, `POST A/autodeploy/disable` | `PUT /apps/{ref}/autodeploy` | `krill_set_app_autodeploy` | `set-autodeploy` | operator | S | Covered: both live admin roles, explicit state and revision, no credential export or replacement. Panel is org admin/owner. |
| Install or replace the hook credential | `POST A/autodeploy/regenerate` | `PUT /apps/{ref}/autodeploy-secret` | — | `set-autodeploy-secret` | operator | S | Exception: [KRL-073] also requires live org owner, HTTPS, encryption and a disabled hook. Manual write only; no MCP or credential receipt. Panel is org owner. |
| Deploy saved source or change image tag | `POST A/deploy` | `POST /apps/{ref}/deploy` | `krill_deploy` | `remote-deploy`, `deploy=up` | write | S | Covered: remote-deploy queues the saved source (cached Dockerfile or image, optional bare image tag); deploy/up is local image delivery. Admission is not convergence. |
| Fixed image Deploy | — | `POST /apps/{ref}/deploy` | — | — | write | F | Exception: REST-only selected app, preloaded native tag, running environment preserved; no general deploy or dedicated CLI flow. |
| Rebuild Dockerfile without cache | `POST A/rebuild` | `POST /apps/{ref}/rebuild` | `krill_rebuild` | `rebuild` | write | S | Exception: API refuses images. The panel hides the image button but a direct Rebuild POST re-pulls. |
| Reload | `POST A/reload` | `POST /apps/{ref}/reload` | `krill_reload` | `reload` | write | S | Covered: restart/ok without an ID or, for missing or zero desired (including global), deploy/running with the accepted deployment ID. |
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

[KRL-071]: ../../../tasks/KRL-071-app-sources-api.md
[KRL-072]: ../../../tasks/KRL-072-app-build-inputs-api.md
[KRL-073]: ../../../tasks/KRL-073-app-autodeploy-api.md
[KRL-092]: ../../../tasks/KRL-092-source-credentials-api.md
