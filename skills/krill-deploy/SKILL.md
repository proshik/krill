---
name: krill-deploy
description: Use when updating or rolling back the Krill instance itself, shipping an application to Krill or working out why one there is broken — deploy a change and verify the rollout, restart or stop a service, check what is running, or diagnose a failed deploy or a service that is down. Applies whenever the app in question is hosted on a Krill instance, reached through the krill MCP server or through the krill-cli command line (no MCP connected, several Krill installations, or one particular installation).
---

# Deploying and diagnosing apps on Krill

For apps and databases, the operational tools **read and operate what already exists**; four more, for a token issued at **provision** level, **create** a logical database, an image app, a domain or a database link. There is no resource deletion or shell into a container. Krill Link also has a separate [runbook](#manage-krill-link). If a tool is missing on the connected instance, use the UI with the user rather than looking for a workaround.

| Tool | Level | What it does |
|---|---|---|
| `krill_whoami` | read | Who the token acts as, which org, whether it may write, and which installation answered (`instance.url`, `instance.version`) |
| `krill_list_apps` | read | Every app in the org: path, id, status, source type, image repository + tag, domains |
| `krill_app_status` | read | One app: status, `running/desired` replicas, node, domains, last deployment; `image` is the repository, `tag` the configured tag. Also, when Swarm answers: recent `tasks` (node, state, error, exit code), `failed_since_deploy`, container `health`, `usage` (memory, CPU when attributable) |
| `krill_app_logs` | read | Runtime log, parsed, most recent lines across all tasks; `tail` (default 200, max 1000), a minimum `level` (lines with no detected level always pass), a window `since`/`until` (RFC3339 or `10m`), `contains` (ignores case). With `wait_for` (+ `timeout`, max 120 s) it waits for a **new** line instead — written after the call (`following_since`); it does not search earlier lines and takes no `since` |
| `krill_deployments` | read | Deployment history, newest first |
| `krill_deployment_status` | read | One deployment: status plus the tail of its build log; `wait` (max 120 s) answers when it ends; `settling: true` = applied, Swarm still converging |
| `krill_list_env` | read | Environment variable **names** and their source — never values |
| `krill_app_config` | read | Saved settings without secrets: source, resources, healthcheck timing, ports, volumes, domains, links, and `pending` sections saved but not applied yet |
| `krill_list_backups` | read | Configured backups (database, volume, bucket): schedule, `running`, last run and its status/error, last success; filter by `app` or `environment` |
| `krill_domain_status` | read | Per domain: DNS answer, whether it points at the gateway, and the certificate the gateway serves (`trusted`, `default_cert`, `days_left`) |
| `krill_domain_settings` | read | One existing app host: saved settings, current primary, number of apps sharing the host and revision |
| `krill_set_domain` | write | [Change one domain setting](#change-an-existing-app-domain) with an explicit boolean and expected revision |
| `krill_deploy` | write | Queue the saved source or pass a bare `tag` for an `image` app. The job carries it; refusal leaves the tag unchanged. |
| `krill_rebuild` | write | `--no-cache` build, `dockerfile` apps only |
| `krill_apply_settings` | write | Apply saved settings on the running pinned image, without building or pulling a tag |
| `krill_rollback` | write | Roll out one confirmed deployment by `source_deployment_id`, restoring its runtime and env, not data |
| `krill_reload` | write | Request a restart of the current spec or queue a full deploy. Check `action` before reporting the outcome. |
| `krill_stop` | write | Cancel unapplied work and scale to zero (remove a global service). An accepted tag stays saved. On error inspect status and history: either change may already have happened. |
| `krill_set_env` | write | Set, add or remove one variable, leaving the rest of the file untouched |
| `krill_batch_env` | write | [Save multiple literal edits atomically](#save-runtime-drafts) |
| `krill_app_placement`, `krill_set_placement` | operator | [Inspect choices or change placement](#change-application-placement) and check node label results |
| `krill_set_volume`, `krill_set_port`, `krill_set_healthcheck`, `krill_set_resources` | operator | [Save one runtime change](#save-runtime-drafts) in this organization only |
| `krill_backup_now` | write | Start a configured backup now (`kind` + `id` from `krill_list_backups`); asynchronous, answers `started_at` |
| `krill_create_database` | provision | Create a logical Postgres database in `environment` (`project/env`) on an existing `server` |
| `krill_create_app` | provision | Create an image app in `environment` — not deployed; primary `domain` optional (default internal, no HTTPS) |
| `krill_add_domain` | provision | Add a domain to an app: `exposed`, `tls`, `paths` |
| `krill_link_database` | provision | Inject a database's connection value into one variable (`database` in the app's environment, or a non-Postgres `server`) |

Use an exact `project/environment/app` or numeric ID from `krill_list_apps`. A duplicate path is `invalid`, not an older server. Older versions may select the first match. If more than one app plausibly matches, ask which; never try the first one. For duplicate paths, names containing `/` or a proxy that normalizes paths, verify the installation, organization and intended app before using its numeric ID.

Give MCP and CLI literal names. In REST escape each segment once (`.` → `%2E`, `..` → `%2E%2E`, literal `%2F` → `%252F`), never the separating slashes. Encode the `backups?app=` query value once, including `+` as `%2B`. `GET /api/v1/apps/demo/prod/deploy` reads status; deploying that app requires a separate POST ending in `/deploy/deploy`.

**Several Krill installations.** App ids repeat across installations, so an id that is right on one is a different app on another. When more than one Krill is reachable (several MCP servers, or MCP plus REST), check `krill_whoami`'s `instance.url` against the installation the user means **before every write**, and prefer a unique path. If an ID is necessary, verify it on this installation, never copy it from another. The URL identifies an installation only when it is its own public address: if two report the same one (an unconfigured `http://localhost`, say), you cannot tell them apart this way — ask the user which one before writing.

## Choose the operation and client

Check the [action matrix](../../docs/internals/agent-api-coverage.md) and the installation's
actual tools. For example, changing replicas on the app's Advanced form corresponds to
`PUT /api/v1/apps/{ref}/resources`, `krill_set_resources` or `krill-cli -c CONTEXT --json set-resources APP`
with JSON stdin. The panel needs org admin/owner; all agent paths require a live operator
and the config revision. Follow [Save runtime drafts](#save-runtime-drafts); do not deploy implicitly.

- Provisioning, Link status, pairing, role, peer, grant, destination and app egress controls
  have no CLI command. Link traffic and ingress do. For instance backup readiness use
  `GET /api/v1/state-backup`, `krill_state_backup_overview` or `krill-cli -c CONTEXT --json state-backup status`;
  add the UUID to check one run. Org backups are different.
- In fixed ingress, single env edits remain drafts. Only the special **REST-only** Deploy
  can change the selected image tag; it preserves the running environment. Do not substitute
  `krill_deploy`, `remote-deploy` or local delivery. Reload, Rebuild and Stop are locked there.
  In return-only recovery, even whoami and login are absent:
  only operation lookup and return remain. Follow the [ingress procedure](#manage-installed-link-ingress)
  with an independently verified installation. With the API off, neither transport works.

## Deploy and verify

For these app writes, send one flat object (64 KiB maximum). MCP requires a
string `app`; REST puts it in the path instead. Rebuild, Reload and Stop take
nothing else. Stock Deploy accepts only an optional string `tag`. These four
accept `{}` or no body over REST. For Apply and Rollback send the exact integer
IDs [below](#apply-saved-settings-or-roll-back), never rounded or quoted.
Do not send nulls, extra fields, duplicates or trailing data. On `invalid`,
check the [write format](../../docs/guides/agent-api.md#application-write-bodies)
without printing the request or retrying with guessed values.

1. `krill_list_apps` — find the app, note its `source_type` and current `status`.
2. If it is a production environment, **ask before deploying** (rule 4).
3. Pick the operation that matches the change:
   - **`krill_deploy`** for a normal deploy. An `image` app takes `tag` to move to a new tag; a `dockerfile` app is cloned and built with layer cache.
   - **`krill_rebuild`** when the build must not reuse cached layers (`dockerfile` apps only).
   - **`krill_reload`** requests `restart` (`status: "ok"`) on the current spec only when the service exists and wants tasks. Missing or zero desired, even a global app with no eligible nodes, means a full deploy. Confirm that outcome is authorized before calling. On `action: "deploy"` follow the returned ID as in step 4. A failed read does neither; do not substitute Deploy.
4. `krill_deploy` and `krill_rebuild` are asynchronous: they return a `deployment_id` right away and the build runs on the server. Wait with `krill_deployment_status` and `wait: 120` (rule 1); repeat while it still says `running`. `settling: true` means the spec is applied and Swarm is still rolling it out — not done yet.
5. On `done`, verify with `krill_app_status` that replicas read `n/n` and the status is `running`, and that `failed_since_deploy` is 0 and `health` (if any) is `healthy`. A green deployment with `0/1` replicas or failed tasks means the container started and died — go to the diagnose branch. To see the app's ready line (for example `listening`), look in three steps, so the gaps between calls are covered:
   1. `krill_app_logs` with `contains: "listening"` and `since` = the deployment's `started_at`. Found — go on.
   2. Otherwise `krill_app_logs` with `wait_for: "listening"` and a `timeout` (up to 120). It only watches lines written after it started (`following_since`), and possibly not the first moments after that.
   3. If the wait ends without a match — `timeout`, `ended` or `error` — step 1 once more: it covers the moments between steps 1 and 2.
   Still nothing is inconclusive, not a failure, when the last read ended with a "log read incomplete" line or the wait said `incomplete`: say so and fall back on the status. A generic line can also come from the **previous** release's task during a rollout (`started_at` is when the deploy was queued): treat it as supporting evidence, and prove the new release with a line only it prints (its version) or with the status — replicas `n/n`, `failed_since_deploy` 0, `health` healthy.
6. On `error`, read the `log_tail` the same call returned, name the cause, and stop (rule 2).

`krill_set_env` saves a draft. Send `app`, `key` and an explicit single-line
string `value`. `"value":""` **keeps an empty variable**. To remove it, send
`remove:true` instead of `value`, never both. A missing value or `remove:false`
alone is not an edit. Use protected REST or, in stock, CLI batch stdin for
secrets, not model arguments or argv. Saving does **not** restart anything. To apply a draft
on the current image, use Apply settings when eligible and separately approved.

Single edits use the latest locked text but have **no revision check**, even in
fixed ingress. A later edit of the same key wins. In stock, prefer a conditional
batch even for one key. Never use a single edit to bypass a conflict. Only the
panel can classify keys; new agent keys are secret. Advanced and Variables saves
invalidate prior config revisions, and agent saves invalidate open forms. Ask
the editor to reload the page and review before reapplying changes.

### Fixed single key

In **fixed ingress**, there is no conditional batch. For one requested key,
coordinate with the panel editor and use Variables. If an unconditional change
is explicitly approved and the Agent API is enabled, use protected HTTPS
`POST /api/v1/apps/{id}/env` with the JSON body on protected stdin (no secrets
in argv or logs). If the agent must check a revision, stop. Do not retry a
lost response or deploy the draft.

## Save runtime drafts

For these writes and `set-placement`, pass one JSON object (64 KiB maximum) on protected CLI stdin, without `app`. Check the receipt ID. A malformed receipt or interruption leaves the outcome unconfirmed. Keep only the CLI's safe status, code, request ID and `Retry-After` for diagnostics. Never automatically resend, even on 429 or 503.

Before setting a volume owner with `any`, do not infer a single-node cluster from one eligible node. Even unregistered or drained Swarm members and registered workers count. Multi-node requires separately approved explicit placement. If discovery fails, stop; `owner:""` remains available only when clearing was requested.

1. Verify installation, org, app and explicit production approval. Read `krill_app_config` and keep `revision`. Missing revision or installed ingress: stop. Send `app` and `expected_revision` with every call below. `can_write` alone does not prove operator access.
2. Only change requested fields. For a literal batch, check names and origins via `krill_list_env`. Pass `edits` such as `[{"key":"MODE","value":"worker"},{"key":"OLD_MODE","remove":true}]` to `krill_batch_env`. Do not invent values, change classifications, unlink, or split a failed batch. Use protected REST or CLI stdin for secrets, **not** tool arguments or argv.
3. With a live operator in this org: `krill_set_volume` takes `name`, `action` (`add` with `mount_path` and optional `owner`, `owner` with `uid:gid` or `""`, or `detach`). Check placement before chown and `krill_list_backups` before detach; keep schedules and data. `krill_set_port` takes `action` (`add` or `remove`), `host_port`, `protocol` (`tcp` or `udp`), plus `container_port` only on add. Confirm exposure outside Traefik. `krill_set_healthcheck` patches `command`, `interval`, `timeout`, `start_period`, `retries`. Preserve a hidden command by omission; `command:""` alone removes the override. Never embed secrets or use a check as a shell.
4. `krill_set_resources` requires an operator token for this org with **both** live org admin/owner and instance admin. Send only requested fields: `cpu_limit:"0.5"` (minimum 0.01), `memory_limit:"256m"` (minimum 6 MiB), `replicas` (1–20), `restart_condition` (`any`, `on-failure`, `none`), `restart_max_attempts` (0–2147483647, 0 unlimited). To reset just CPU, send `cpu_limit:""` with `app` and `expected_revision`. Never copy an inherited value back as an override. Check `resources.cpu_limit_source` and `memory_limit_source` (`explicit`, `default`, `none`) on re-read. These are next-deploy settings; global services ignore replicas.
5. A receipt `{id,revision}` is **saved only**. Re-read config, check `pending` (`known:false` is inconclusive). After a conflict or lost reply, compare state and stop if intent is unclear. Never automatically refresh the revision, overwrite a hidden value to probe it or deploy as part of saving. Apply separately with approval.

## Change application placement

1. Confirm the instance, org and app. `krill_app_config` stays an org read. For **both** placement calls use an `operator` for this org with live org admin/owner **and** instance admin, including previously issued tokens. Stop on ingress lock. `can_write` is not sufficient.
2. Read `krill_app_placement` with `app`. Compare saved `mode` and `node_ids` to `eligible_node_ids`. Use full IDs, never names from config. Confirm the complete selection and impact before saving: **labels may move or stop tasks immediately**. Check local images, mount data and ownership. There is no data move or chown here.
3. Call `krill_set_placement` with `app`, `expected_revision` from **placement**, `mode` and the entire `node_ids` array. `pin` spreads replicas and `global` runs once per selected node, ignoring replicas. Use distinct eligible IDs; never drop unavailable nodes automatically. Only an explicit `any` takes `[]`; it can leave the current constrained service without tasks, and conflicts with owned volumes on a cluster.
4. Report saved selection separately from `label_sync.status`. On `partial`, inspect `failed` and `skipped`; a failed refresh may have no detail. On failure, lost contact or conflict, read placement again. Only repeat the same approved choice with the current revision after verifying intent and eligibility. `complete` confirms label operations, not a rollout. Check `krill_app_status` and `krill_app_config.pending`. Apply or deploy separately with approval. If clearing labels for `any` left no running tasks, Apply cannot start the service. Request approval for Deploy instead; do not retry Apply or change the selection on your own.

## Apply saved settings or roll back

1. Verify the installation and `can_write` first. Get explicit confirmation in production (rule 4). Both operations are unavailable while installed Link ingress owns the gateway; do not try another route or return ingress just to make them work.
2. Read `krill_deployments` for the app. Pass the first entry's `id` as `expected_latest_deployment_id`, including if that attempt failed (`0` for empty history). This is **not** the target of a rollback.
3. For **Apply settings**, check `krill_app_config` for pending changes, then call `krill_apply_settings` with `app` and the expected ID. It needs a running app with a settled, pinned image and unchanged source/build settings. A configured predeploy command still runs; Swarm may download the same digest on a node that lacks it. Report `nothing_to_apply`, `app_stopped`, `apply_target_moved` or `apply_needs_deploy` as returned; do not switch to `deploy` or start the app on your own.
4. For **Rollback**, call `krill_rollback` with `app`, the expected ID and the exact `source_deployment_id` from that app's history, looking for `rollback_eligible: true`. It needs a confirmed snapshot for a pinned image; the server still checks that the snapshot and runtime are usable. A successful rollout restores the historical runtime and env (without showing values) and skips predeploy; routes, infrastructure, volume contents and database data/schema are not restored. Check compatibility before asking to roll back an app whose data or schema has changed.
5. Wait on the returned **new** `deployment_id` as above. If the submission response is lost, inspect history; any resubmission of that same request must keep the same expected ID. `deployment_head_changed` means inspect the newer attempt, not update the ID and submit again. A different expected ID is a new write decision.

## Change an existing app domain

1. Check `krill_whoami` and the intended app. Read `krill_domain_settings` with `app` and the exact `host` from `krill_app_config`. Check `saved`, `primary_host` and `host_apps`. If the host is absent, stop: `krill_add_domain` creates a resource, it is not an edit.
2. Confirm the change and its impact in production. `host_tls` affects **every app on this host**. `exposed` preserves paths and protection. `redirect_to_primary` redirects every path even if exposure is off. `setting: "primary"` with `value: true` moves the destination of all redirects; choose a non-redirecting, unshared host. Neither a shared host nor the primary can be made a redirect.
3. Call `krill_set_domain` with the same `app`, `host`, one `setting`, boolean `value` and `expected_revision` copied from `revision`. Example: `{"app":"demo/stage/web","host":"old.example.test","setting":"redirect_to_primary","value":true,"expected_revision":"<revision>"}`. If the response is lost or a conflict occurs, reread and compare. Never automatically replace the revision, toggle a setting, change DNS or switch Link to get around a refusal.
4. Report saved state separately from traffic. `changed` refers only to the database. Even `label_sync: requested` and CLI exit 0 leave `route: unverified`. Verify the actual host, path, query and redirect Location, and DNS/TLS via `krill_domain_status` when applicable. For `host_tls`, test each app's paths on the shared host.
5. On `label_sync: failed`, warn immediately: the old route may still be public, or only some apps may have switched TLS. Read the same app and exact host again (preserve case). If the saved value still matches the approved intent and the scope is unchanged, repeat that same setting and value with the current revision. This reconciles labels for the app (all host owners for `host_tls`) without rewriting the setting. Check `label_sync` and traffic again. If the state or scope has changed, stop for a new decision.
6. If recovery fails, give the operator the host and request ID when available. Find affected app IDs in `syncAppLabels` error logs. On each affected app's **Domains** tab, save the existing exposure and paths of a non-redirecting domain, or save the existing redirect state of a redirecting one. Do not flip HTTPS or redeploy; a domain-only difference does not enable Apply settings. Verify every affected route again.

## Set up a new app

With a provision-level token: `krill_create_database` (if it needs one) → `krill_create_app` → `krill_link_database` for the connection variable → a [conditional batch](#save-runtime-drafts) for the literals the user supplied → `krill_add_domain` (or the app's own `domain`) → `krill_deploy`. Every create is idempotent: repeating one that already worked returns `created: false`, so a retry after a timeout is safe. A `conflict` means something with that name already exists **with other settings** — report it, do not pick another name on your own. Exposing a domain to the internet and turning on HTTPS are production changes: ask first (rule 4).

## When the image has to be built locally

`krill_deploy` moves an `image` app to a tag that **already exists in a registry**. It cannot build one: the image bytes live on the user's machine, and no MCP tool can carry them.

So when the user's change is source code that has not been built and pushed yet, the deploy tool is not the answer — `krill-cli` is. If it is installed and you are working in the application's own repository:

1. Check there is a `krill.yaml` (`krill-cli` needs one; `krill-cli init` writes it).
2. Run `krill-cli deploy` through the shell. It builds locally, pushes, deploys and waits, and it verifies the token, the app and the image repository *before* the build.
3. Read its exit code rather than its prose: `0` ok · `1` the deployment failed · `2` configuration, arguments or a missing app · `3` another deploy was in flight (only with `--no-wait-for-lock`; by default it waits) · `4` timed out watching, **or the outcome could not be read** · `5` deployed but not running · `6` authentication. Codes `4` and `5` both mean "do not assume this worked" — check with `krill_app_status` before reporting anything.
4. Verify with `krill_app_status` as usual.

Two things this branch does not change. **Rule 4 still applies** — building and shipping arbitrary local code to production is a bigger action than moving a tag, not a smaller one, so ask first. And if `krill-cli` is not installed, or the shell is not in the application's repository, say so and stop; do not hand-roll `docker build` and `docker push` to work around it.

## Through krill-cli instead of MCP

Use the `krill-cli` command line when the krill MCP server is not connected, when more than one Krill installation is in play, or when the user names a particular one. `krill-cli` keeps one stored login (context) per installation, so it reaches any of them from the shell; `krill-cli context` lists them. On this path:

- **Always pass `-c CONTEXT` and `--json`**, on every call: without `-c` the CLI acts on the stored current context (or the one `krill.yaml` pins), which may be another installation, and the human output is not a contract. With `--json` the read commands, `deployment --watch`, `remote-deploy`, `reload`, `rebuild`, `apply-settings`, `rollback`, `set-domain` and `backups run` print only JSON on stdout; `deploy`, `stop` and `env set|rm` print a progress or confirmation line instead — rely on their exit code.
- **Leave `KRILL_TOKEN` and `KRILL_SERVER` out of the environment** (`env -u KRILL_TOKEN -u KRILL_SERVER krill-cli …` when they are set): `KRILL_SERVER` overrides the server of the context `-c` names — the stored token would go there — and `KRILL_TOKEN` replaces its credential, possibly with another organization's.
- **Before every write, run `krill-cli -c CONTEXT --json whoami`** and check `instance.url`, the organization (`org_name`, `org_id`) and `can_write` against what the user means — the same check as with several MCP servers above. Use a unique path or a numeric ID verified in this context, and name the app in every write (`--app` for `deploy`) rather than relying on `krill.yaml`. A missing `instance` means a Krill older than these commands: `config`, `domains`, `backups` and the log window and wait options exit `2` there.
- **Never put a token on the command line** — not as an argument, not in a `KRILL_TOKEN=…` prefix you type. If a context is missing or its token is rejected (exit `6`), ask the user to run `krill-cli login --server URL --name NAME` themselves; it reads the token from stdin.

| MCP tool | krill-cli (`-c CONTEXT --json` …) |
|---|---|
| `krill_whoami` | `whoami` |
| `krill_list_apps` | `apps` |
| `krill_app_status` | `status APP` |
| `krill_app_logs` | `logs APP [--tail N] [--level L] [--since 10m] [--until 5m] [--contains TEXT]`; waiting: `logs APP --wait-for TEXT --timeout 90s` |
| `krill_deployments` | `deployments APP [--limit N]` |
| `krill_deployment_status` | `deployment ID`; with `wait`: `deployment ID --watch [--timeout 10m]` — it waits on the server and repeats by itself up to `--timeout`, then prints the last deployment it received (none if it received none; on exit `4` it may still read `running`) |
| `krill_list_env` | `env APP` |
| `krill_app_config` | `config APP` |
| `krill_list_backups` | `backups [--app APP \| --env PROJECT/ENV]` |
| `krill_domain_status` | `domains APP` |
| `krill_domain_settings` | `domain-settings APP HOST` |
| `krill_set_domain` | `set-domain APP HOST SETTING true\|false --expected-revision REV` — check `label_sync` even on exit 0 |
| `krill_deploy` | `remote-deploy APP [--tag TAG]` queues the saved image or a cached Dockerfile build. Pass a bare tag only for an image app. No project, local Git, Docker or push. For local changes use `deploy --app APP` (alias `up`) in the app's repository instead. |
| `krill_rebuild` | `rebuild APP [--watch]` — the **no-cache** build, `dockerfile` apps only |
| `krill_apply_settings` | `apply-settings APP --expected-latest-deployment-id ID` |
| `krill_rollback` | `rollback APP DEPLOYMENT_ID --expected-latest-deployment-id ID` — `DEPLOYMENT_ID` is the historical target; follow the new ID with `deployment ID --watch` |
| `krill_reload` | `reload APP` returns `restart`/`ok` with no ID for a restart request, or `deploy`/`running` with a `deployment_id` for a missing service or zero desired tasks. Confirm permission for a full deploy before calling. |
| `krill_stop` | `stop APP` |
| `krill_set_env` | legacy single edit; `env rm KEY APP` for removal. For values use `env batch` in stock; in fixed use Variables or the [single-key procedure](#fixed-single-key). |
| `krill_batch_env` | `env batch APP` — REST body on protected stdin, including `expected_revision` |
| `krill_app_placement`, `krill_set_placement` | `placement APP`, `set-placement APP` — JSON stdin for writes; use the placement revision, check `label_sync.status` |
| `krill_set_volume`, `krill_set_port`, `krill_set_healthcheck`, `krill_set_resources` | `set-volume APP`, `set-port APP`, `set-healthcheck APP`, `set-resources APP` — same stdin convention, no `app` in the body |
| `krill_backup_now` | `backups run KIND ID [--wait]` — `--wait` follows this run and compares `last_run_at` with `started_at` for you |
| `krill_create_*`, `krill_add_domain`, `krill_link_database` | none — provisioning is MCP or REST only |

Omit `--tag` to keep the saved source. Pass an explicit, nonempty `APP` to both
commands. `remote-deploy APP --tag ""` and `reload ""` exit 2 before any request;
`reload` without an argument uses the project target instead.

For `remote-deploy` and `reload`, exit 0 confirms a request, not readiness. Follow the
returned `deployment_id` with `deployment ID --watch` in the same context. `settling`
is still running. For a restart, check `status APP` directly. After a lost or invalid
reply or HTTP 500 (exit 4), inspect `deployments APP` and `status APP` in the same
context; the newest ID may belong to someone else. Never resubmit to recover an ID.
On `503 unavailable` respect `Retry-After` and recheck before deciding. A proxy's
HTML 503 after submission leaves the outcome unknown (exit 4), not a safe retry.
The stock-only `GET /backups` check before `remote-deploy` is not a lock.
Avoid ingress transitions and proxies that split the two requests.

Read the exit code, not the prose:

| Code | Meaning | What to do |
|---|---|---|
| `0` | `remote-deploy`, deploying `reload`, `apply-settings` and `rollback` only queued a deployment | follow the returned ID and verify the app separately |
| `1` | the deployment or this backup run failed (or an unexpected error) | read the log tail it printed and stop — rule 2 |
| `2` | arguments, a missing app, or a Krill too old for the command (the message says "Update Krill") | fix the call; for "too old", tell the user and fall back to what the old server has — do not guess the answer |
| `3` | write conflict: work in flight, a changed domain or deployment, or a refused action | inspect the conflict and current state; do not resend with a fresh revision or ID |
| `4` | stopped waiting, outcome unknown: a watch ran out of time, `logs --wait-for` did not see the line, a later backup run overwrote the result | check with `status` / the three-step log read / `backups`; never report success or failure from this code alone |
| `5` | deployed, but the service is not running its replicas | diagnose branch |
| `6` | the token was rejected or lacks the level | ask the user — rule 4, `login` |

The four rules below and the runbooks above hold on this path too: the CLI waits on the server for you (`deployment --watch`, `logs --wait-for`), so do not wrap it in a polling loop.

## Update or roll back Krill itself

This restarts the **control plane**, not one app. `krill_rollback` is for an
app; do not use it here. Check `krill_whoami` and the intended installation.
All five calls require an `operator` token and both live instance and org
admin rights, even to read an old result. They are unavailable in installed
Link ingress. Follow the CLI context and token rules above.

| MCP tool | krill-cli (`-c CONTEXT --json` …) |
|---|---|
| `krill_update_status` | `update status` |
| `krill_update_check` | `update check` |
| `krill_update_install` | `update install EXPECTED_TAG UUID` |
| `krill_update_rollback` | `update rollback EXPECTED_TAG UUID` |
| `krill_update_operation` | `update operation UUID` |

1. Read status. For install, check the release (once per minute). Compare
   `current` with `latest` for install or `previous` for rollback. Check
   `phase`, `install_blocked` or `rollback_blocked` and `busy`. `available`
   alone is not permission to install. `no_release` means nothing is published;
   `check_failed` means the lookup failed, not that the cached release is safe.
   On `installer_required`, stop
   and tell the operator; do not run an installer, bypass backup or switch ingress.
   A manual upgrade needs a coordinated window with both UI and API updates
   quiescent, including downloads and snapshots before timers appear.
2. Get explicit approval for that instance, action, exact version and restart.
   Rollback swaps the binary only, not the database. Generate and keep a fresh
   UUID **before** calling. Pass `{"expected_tag":"v1.2.3","id":"<uuid>"}`
   with the approved tag and that UUID. On a conflict, inspect the current
   state rather than changing the target or generating a different ID.
3. Expect a disconnect. After reconnecting to the same instance (new MCP
   session), read `krill_update_operation` with `{"id":"<uuid>"}` even if
   the first reply was lost. Any retry must repeat the identical action, tag
   and UUID. `running` or CLI exit 0 on submission is not success. Recheck
   that ID after startup. Report success only on `confirmed` for the right
   action and target. Report `failed`, `interrupted` or `reverted` and stop.
   `unknown`, CLI exit 4, a missing tool on an older release or an unreadable
   receipt is inconclusive. Never infer success from `whoami` or the version.
4. If a manual rollback is still awaiting restart 30 seconds after scheduling,
   the original process reports `unknown` even with phase `restarting`. The
   binary may already have changed. `unknown` with `reason: revert_failed`
   means the automatic restore needs attention. In either case, keep the UUID,
   stop submitting changes and refer the host operator to [recovery](../../docs/install.md#recover-a-stalled-update).
   Do not remove markers or swap again. Read that same ID after recovery.

## Manage Krill Link

1. Check `krill_whoami` against the intended installation, then read
   `krill_link_status` for the role, connection state, certificate
   fingerprints and expiry, and error categories. Instance-wide Link calls
   require an **operator** token and live organization and instance admin
   rights; an ordinary provision token cannot act on the Link instance.
2. Confirm instance-wide changes with the user before acting. Use
   `krill_link_set_role` with `role` (`off`, `client`, `relay`) and, for a relay,
   `link_host`. `krill_link_remove_peer` takes the relay peer's `name` and
   closes its session. `krill_link_unpair` forgets only the local client pair.
3. On the relay, `krill_link_pairing_code` takes `peer_name` and returns
   `{code, expires_at}`. The intended client must be able to reach **`link_host:443`**,
   the address embedded by the API. If it needs a different dial address, the relay
   operator can set an address override in Settings → Link when issuing the code;
   the certificate name and CA pin stay tied to the relay. On the client,
   `krill_link_pair` takes `{code}`. Use a channel that keeps the credential out
   of model transcripts, prompts, logs and chat, or let the operator pair directly.
   Issuance is not idempotent: **never retry it automatically** after a timeout
   or lost response. If redemption is uncertain, read status on both sides: check
   the client's saved pair and the relay's peer and open-code metadata. A saved
   pair, including `already_paired`, is not a reason to retry; that refusal does
   not prove which code was used. For an unpaired client with a retryable failure,
   retry only with the same still-live code in the same client process while it
   retains the original pending key. If that key or code is gone and either side
   has state left over, agree on the exact cleanup with the operator before
   removing a peer, unpairing or issuing a replacement.
4. To change an instance list, read its current value first and confirm the
   complete desired set, including any removals. On a relay call
   `krill_link_set_destinations` with `destinations` (an array of `host:port`
   strings); on a client call `krill_link_set_org_grants` with `orgs` (an array
   of numeric organization IDs). `[]` clears the whole list. Both replace
   atomically; invalid input leaves the current set intact. The rollback gate
   can refuse additions to `orgs` but never blocks revocation alone. Read
   status back; narrowing a list affects new egress connections.
5. In a granted client organization, use `krill_app_link` to read the saved
   and offered destinations. **Get explicit production confirmation before
   saving**, not just before deploying: a save can change routes for an app
   already attached to Link egress. With write access, pass `app` and the
   **complete** `destinations` array (such as `["api.example.test:443"]`) to
   `krill_app_set_egress`; use `[]` to clear it. A 404 also covers a missing grant.
6. `pending` compares the saved list with the last successful deployment that
   recorded Link; it is not a reachability check. Only deploy if requested and,
   for production, separately confirmed. After a deploy finishes, read
   `krill_app_link` again and verify connectivity from app behavior.

## Diagnose Link ingress

Run `krill_link_ingress_status` with `{}`, `krill-cli link ingress status`, or
`GET /api/v1/link/ingress` on the intended relay and client. This read works
on both stock Krill and the installed fixed-app runtime with the agent API
on. It requires an **operator** token with live organization admin and
instance admin rights, even in an existing MCP session. Use an authorized
context for each installation; do not ask for a token in chat or try another
route to bypass a refusal.

- `role: "unknown"` means saved Link settings could not be read, not that
  Link is off. On the relay, match the host and peer in the saved reservations.
  An empty known list means no reservations. A reservation does not mean the
  peer or route is live.
- On the client, read `domain` and `gateway_phase`, then read `confirmation`
  and `admission` separately. `confirmed` ownership can coexist with
  `confirmation.freshness: "unknown"`. Report `admission.state` together with
  its `reason`: for example `awaiting_confirmation`, `proof_lost`,
  `session_disconnected`, or `draining` can explain a closed local gate;
  `proof_stale`, `snapshot_unavailable`, `target_unavailable`, or
  `target_unverified` means current admission is unknown. During a named-volume
  handoff, a closed or newly published target cannot reuse its previous proof.
  `open` is a local observation for new connections, not an end-to-end result.
  A successful CLI exit means the report was read, even when it says `unknown`.
- During a gateway return the API itself may be down, including if the stock
  gateway does not verify. Report a connection or proxy failure as unavailable,
  not as `returning`. Refer the client operator to local `krill ingress status`
  and the [installed return procedure](../../docs/internals/networking.md#installed-fixed-application-ingress).

The report does not send a webhook, check public DNS/TLS, expose keys or raw
journals, or confirm, renew or change ingress. Do not turn it into permission
to take action. To conclude that a webhook reached the app, use separately
authorized end-to-end evidence.

## Manage installed Link ingress

Use only on explicit operator instruction, with separate authorized contexts for
relay and client. Verify the exact installation, host and peer first. Switching
restarts the control plane. Require an independent, secure management path and
local recovery access. Check the [installed prerequisites](../../docs/internals/networking.md#installed-fixed-application-ingress):
paired Linux/systemd client, enabled recovery unit, matching local helper,
allowed organization and one settled, manually prepared app replica. Only the
exact stock updater drop-in on `krill.service` is supported, none on recovery.
Do not install anything, deploy, change DNS, remove a pending-write marker or
broaden access to work around a refusal.

| MCP tool | `krill-cli link ingress` arguments |
|---|---|
| `krill_link_ingress_reserve` | `reserve HOST PEER --expected-peer-id N` |
| `krill_link_ingress_release` | `release HOST PEER --expected-peer-id N` |
| `krill_link_ingress_operation` | `operation current` or `operation ID` |
| `krill_link_ingress_prepare` | `prepare --request-id RID --expected-head HEAD` |
| `krill_link_ingress_start` | `start ID` |
| `krill_link_ingress_confirm` | `confirm ID` |
| `krill_link_ingress_return` | `return ID --attempt N` |

1. On the relay use `host`, `peer` and the exact integer `expected_peer_id`
   from `relay.peers`. **A new reservation has no source IP filter.** If IP
   restrictions are required, stop: `reserve` cannot set them. A matching
   reservation keeps its existing allowlist; never release and recreate it
   as a retry. Never substitute local `krill ingress reserve`: it
   replaces the whole list. Recheck the selected reservation and its neighbors.
2. On the client read `operation_id: "current"`. Prepare with its `head` as
   `expected_head` and a new random 32-character lowercase hex `request_id`.
   Save both and the returned `operation_id`. Prepare checks the existing
   deployment; it does not deploy or start a trial. Use the exact ID for start.
   Keep the organization grant in place. If a concurrent grant change wins,
   recheck the grant and the receipt before requesting a fresh preparation.
   Do not change the management port until release. After a port change, read
   the old receipt on the same installation and prepare afresh.
3. After a disconnect or `accepted: true`, reconnect and read that operation,
   not a new start. For a lost prepare reply match `request_id` or submit the
   identical pair. Stop on a changed head or host. Confirm only with explicit
   approval, a successful start, the expected `gateway_task`, pending status
   and time left before `deadline`. Check live admission and actual delivery
   separately. Do not try to clear `proof_lost` by confirming again.
4. Return uses the same `operation_id` and `attempt: 1`. If interrupted, read
   `returns` first. If start stopped before route selection, confirmation timed
   out, Swarm replaced the confirmed app task before restart, or return was
   interrupted, only operation and return may be available. A historical
   `confirm` success never authorizes a replacement task. Allow a pending
   systemd stop to finish before checking the same ID again.
   The watchdog can restore the gateway without releasing it. Do not start
   again; obtain explicit approval to return the same ID if it is still held.
   Never increment `attempt` automatically; an explicit next attempt requires
   the previous executor to be gone. If unreachable, use local operator recovery.
   Check `released`, the return result, stock panel, `direct_tls` and actual
   traffic. Return leaves DNS and relay reservations alone. Release the one
   relay host only when separately requested.

See [REST paths, payloads and retry rules](../../docs/internals/agent-api.md#link-ingress-lifecycle-krl-057).

## Diagnose a failure

1. `krill_app_status` — is it `running`, `error`, `idle`? What do replicas say, and when was the last deployment? Read `tasks` the way you would read `docker service ps`: a task `failed` with an `error` and `exit_code` (137 is usually out of memory — compare `usage.mem_bytes` with `mem_limit_bytes`), `rejected` (the node refused it: an image that does not pull, a missing volume or constraint), `starting` that never turns `running` (its healthcheck fails — see `health`, `failing_streak`). `failed_since_deploy > 0` is a crash loop since the last deploy.
2. `krill_deployments` — did the failure start with a deploy? Line the timestamps up against when the user says it broke. A service that has been down since a deploy and one that died on its own point at different causes.
3. `krill_deployment_status` on the suspect deployment — the build log tail usually names a failed build outright.
4. `krill_app_logs` with `level: "error"` first; if that is empty or unhelpful, widen to `info` and raise `tail`. A line with no detected level (`lvl: ""`) always passes the filter, and most unstructured output has none — so on such an app the result is not "all errors"; read the lines. For "what happened around 14:05", use `since`/`until` and `contains` instead of a large `tail`. A line longer than 16 KB is stored by Docker in pieces, and a search text that falls across two pieces is not found — a miss on such output is not proof. Empty logs at `0/n` replicas usually mean the container never got far enough to log.
5. `krill_list_env` when the logs point at configuration — a missing variable is a finding worth reporting (rule 3). `krill_app_config` shows the rest of the settings (resources, healthcheck timing, ports, volumes, domains, links) and `pending` — saved settings the running deployment does not have yet.
6. A domain that does not answer or answers with a browser warning: `krill_domain_status`. `points_at_gateway: false` means DNS answers with none of the addresses Krill knows for its gateway (its advertised address and the node its gateway runs on) — before calling it a wrong record, check with the user which public address should receive the traffic: behind NAT, a VPC or WireGuard, the public ingress can differ from every address Krill knows; `default_cert: true` means no certificate was issued for the host yet (DNS not pointing here, or the domain was added moments ago); `trusted: false` with a real issuer is worth reading `verify_error`.
7. Before a risky change to data: `krill_list_backups` for the app — is there a backup, is it `enabled`, when did it last succeed? To take one now, `krill_backup_now` (ask first in production, rule 4 — and say that the run applies the backup's retention, so it can delete the oldest stored copy), then `krill_list_backups` until `running` is false and check that `last_run_at` equals the `started_at` you got (earlier: this run recorded nothing — treat it as failed) and `last_status` is `ok`. `last_error` is Krill's summary; the full error is in the web UI.

Finish with a hypothesis and the evidence for it: which deployment, which log line, what you think happened. Propose the fix; do not silently apply one.

## Four rules

**1. Wait on the server, do not poll.** Call `krill_deployment_status` with `wait: 120`: it answers as soon as the deployment ends, or after two minutes with the state at that moment; repeat while it says `running`, and stop at about ten minutes — report where it got to and hand back. The same goes for a log line: `krill_app_logs` with `wait_for` (after a `contains` read, as in step 5 above), not a loop of log reads. Polling every few seconds fills your own context with identical "running" answers and evicts the task you were called for, and it burns the per-token budget of 60 requests/minute, which the user's other calls share; a waiting call costs one request however long it waits.

**2. Do not retry a failed deploy.** Nothing changed between the two attempts, so the same code fails the same way, and the second identical failure buries the first one's cause under a fresh log. Pull the log tail, name the cause, stop. Retry only after the user has changed something — and then say what changed.

**3. Never invent an environment variable's value.** The tools return names, not values, deliberately: everything you read reaches the model provider. You cannot see what `DATABASE_PASSWORD` is, so you cannot restore it, and a plausible-looking value written over a real one breaks the app quietly. Report a missing or suspect variable; set one only with a value the user gave you.

**4. Production changes ask first.** Get explicit confirmation before saving runtime drafts, deploying, rebuilding, applying settings, rolling back, stopping, reloading or saving an app's Link egress selection in a production environment. Separately: a read-level token cannot write at all, and rights are re-resolved on every call from the token's level and its owner's current role — so check `krill_whoami` (`can_write`) before a write instead of discovering it from a rejection.

## Errors

Error messages are written to be acted on — "this is a dockerfile app, use rebuild" rather than "invalid argument". Read them before changing approach. An app in another organization reports as *not found*, not *forbidden*, so a not-found on an app the user insists exists means the token is scoped to a different org: check `krill_whoami`.
