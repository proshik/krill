# Agent and CI API (REST + MCP)

Krill exposes operations for AI agents and CI pipelines over two surfaces backed by the
same code: **REST/JSON at `/api/v1`** for scripts, and an **MCP server (streamable HTTP) at
`/mcp`** for agents. Both use the same organization-scoped bearer tokens and the same tenancy
checks. The [action matrix](../internals/agent-api-coverage.md) maps panel actions to REST,
MCP and `krill-cli`, including unavailable clients and mode restrictions. For example, saving
replicas on the app's Advanced form corresponds to `PUT /api/v1/apps/{ref}/resources`,
`krill_set_resources` or `krill-cli -c NAME set-resources APP` with JSON stdin. The panel
needs org admin/owner; all three agent paths require a live operator and a config revision.
This saves a draft, not a deployment.

The tables below cover common stock operations. See also [release actions](../internals/agent-api.md#apply-settings-and-rollback-krl-058),
[updates](../internals/agent-api.md#instance-updates-krl-053), [state backups](../internals/agent-api.md#instance-state-backups-krl-054),
[Link traffic](../internals/agent-api.md#link-traffic-krl-055) and [ingress](../internals/agent-api.md#link-ingress-lifecycle-krl-057).
Fixed ingress has a [smaller allowlist](../internals/agent-api.md#agent-api-in-installed-fixed-ingress-krl-052),
including a special REST-only Deploy that preserves the running environment. Return-only
exposes just operation lookup and return. Switching the Agent API off disables both transports.

You can **read and operate what already exists** — status (with Swarm tasks, container health and
memory/CPU), logs (with a time window, a substring filter and waiting for a line), saved settings,
backups, domain settings, DNS and certificate checks, deploy / rebuild / reload / stop,
env edits, [runtime drafts](#save-runtime-settings) and starting a configured backup. Four operations **create** what moving an
app onto Krill needs — a logical database, an image app, a domain, a database link — and only for
a token with **provision** access. Krill Link has app-scoped operations
and **instance-wide** operations for operator tokens. Link operators can remove peers,
unpair clients and narrow instance allowlists and grants. No API operation deletes an organization,
project, environment, app, database, domain or volume, and there is no container shell. A backup
started through the API applies its configured retention as a scheduled one does, which can delete
old copies. See the [Link runbook](../../skills/krill-deploy/SKILL.md#manage-krill-link) and the
[REST/MCP contract](../internals/agent-api.md#krill-link-krl-004-stage-1).

## 1. Issue a token

Open **Settings → API tokens** and create one: a name, a level (**read**, **write**,
**provision**, or **operator**) and an expiry (never, 30 or 90 days). Each level includes
the previous one when the owner has the required rights. Give CI the lowest level it needs:
use write for deploys and env drafts, provision for resource creation, and operator
for privileged runtime changes and instance operations. Organization admins and owners can create tokens; only an instance admin
can choose operator. Any member can list and revoke their own.

- The token (`krill_pat_…`) is shown **once**. Krill stores only its SHA-256 hash; a lost token
  can't be recovered — revoke it and issue a new one.
- Rights are checked **on every request**: the token's level, capped by its owner's *current*
  role in the organization. Demote the owner to `member` or remove them, and their write token
  stops writing at once, with no separate revocation. Operator requires a live organization
  admin or owner **and** the live instance-admin flag for all elevated operations, even in an
  open MCP session. Loss of either right makes it read-only while membership remains.
- A token belongs to one organization. An app in another organization answers *not found*,
  never *forbidden*.

## 2. Connect an agent (MCP)

```sh
claude mcp add --transport http krill https://krill.example.com/mcp \
  --header "Authorization: Bearer krill_pat_..."
```

| Level | Tools |
|-------|-------|
| read | `krill_whoami`, `krill_list_apps`, `krill_app_status`, `krill_app_logs`, `krill_deployments`, `krill_deployment_status`, `krill_list_env`, `krill_app_config`, `krill_list_backups`, `krill_domain_status`, `krill_domain_settings`, `krill_app_link` (granted client org) |
| write | `krill_deploy`, `krill_apply_settings`, `krill_rollback`, `krill_rebuild`, `krill_reload`, `krill_stop`, `krill_set_env`, `krill_batch_env`, `krill_set_domain`, `krill_backup_now`, `krill_app_set_egress` (granted client org; confirm production saves before calling) |
| provision | `krill_create_database`, `krill_create_app`, `krill_add_domain`, `krill_link_database` |
| operator | `krill_set_volume`, `krill_set_port`, `krill_set_healthcheck`, `krill_set_resources`, `krill_app_placement`, `krill_set_placement`, `krill_link_status`, `krill_link_set_role`, `krill_link_pairing_code`, `krill_link_pair`, `krill_link_remove_peer`, `krill_link_unpair`, `krill_link_set_destinations`, `krill_link_set_org_grants` |

Use a numeric application ID or an exact `project/environment/app` from `krill_list_apps`
(`GET /api/v1/apps`). Only one app in the token's organization may match, including for
backup filters, Deploy, Stop and provisioning on an existing app. A missing or foreign app
is `404 not_found`. A malformed or ambiguous reference is `400 invalid`. For duplicate paths
or names containing `/`, verify the installation, organization and target, then use its ID.
Older servers may select the first duplicate: use IDs there too.

Pass literal names to MCP and the CLI. For REST, percent-encode each path segment once,
leaving the two `/` separators intact. Encode `.` as `%2E` and `..` as `%2E%2E`;
if a proxy normalizes them, use the ID. An encoded slash (`%2F` or `%2f`) is invalid;
for the literal text `%2F` send `%252F`. For `backups?app=` encode the entire reference
as one query value (`+` as `%2B`). For example, `GET /api/v1/apps/Team%20A/prod/logs`
returns **status** for the app named `logs`. Append `/logs` to read its logs.

[`skills/krill-deploy`](../../skills/krill-deploy/SKILL.md) teaches an agent the
deploy-and-verify and diagnose-a-failure runbooks: wait on the server instead of polling, don't
retry a failed deploy, never invent a variable's value, ask before touching production. It is meant to
be used from your application's repository, so install it globally:

```sh
cp -r skills/krill-deploy ~/.claude/skills/
```

## 3. Call it from CI (REST)

The token goes in the `Authorization` header and **only** there — `?token=` is not accepted,
because query strings end up in proxy logs and browser history.

```sh
# Deploy an image app at a new tag, then check the deployment
DEPLOY=$(curl -sS -X POST \
  -H "Authorization: Bearer $KRILL_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"tag":"v1.2.3"}' \
  https://krill.example.com/api/v1/apps/acme/production/bot/deploy)

ID=$(echo "$DEPLOY" | jq -r .deployment_id)
# Answers once the deployment is done or failed, or after 120 s
curl -sS -H "Authorization: Bearer $KRILL_TOKEN" \
  "https://krill.example.com/api/v1/deployments/$ID?wait=120"
```

[`krill-cli`](krill-cli.md) is a client of these same routes, with one stored login per
installation: `krill-cli -c prod --json status acme/production/bot`, `… logs --wait-for
listening`, `… deployment $ID --watch` (it waits with `?wait=`), `… config`, `… domains`,
`… backups`, `… backups run database 3 --wait`. The token stays in its config file, out of the
command line. It has no provisioning commands. On stock Krill, use
[`remote-deploy APP [--tag TAG]`](krill-cli.md#deploy-a-saved-source) for `krill_deploy`:
the saved image or cached Dockerfile build, with a bare tag override only for images.
Unlike the REST body, the CLI requires a nonempty value if `--tag` is present.
Omit the flag to keep the saved source. `reload ""` is invalid; only `reload`
without an argument uses the project target.
`deploy`/`up` remains local image delivery even with both skip flags. `--json reload APP`
returns the same action and status as `krill_reload`. Follow only an accepted
`deployment_id` with `deployment ID --watch`; `restart` has none. Neither receipt
proves readiness. If the reply is lost, inspect history and status without resubmitting.
Fixed ingress uses the same Deploy URL for a different REST-only operation. The CLI
checks the stock-only backups read first; this cannot exclude a concurrent mode change.

| Route | Level | Notes |
|-------|-------|-------|
| `GET /api/v1/whoami` | read | User, organization, token level, live role, `can_write`, and `instance` — this installation's public URL and version, to tell installations apart (app ids repeat across them). |
| `GET /api/v1/apps` | read | Every app in the organization: path, id, status, source type, image and tag, domains. |
| `GET /api/v1/apps/{app}` | read | One app: status, `running/desired` replicas, node, domains, last deployment; and, when Swarm answers, its five newest `tasks` (node, state, desired state, error, exit code, times — what `docker service ps` shows), `failed_since_deploy` (tasks created since the last deployment started that crashed, were refused or exited; a lower bound, as Swarm keeps about five tasks per replica), `health` of each container meant to run (status, failing streak, last probe's exit code and time — never its output) and `usage` (memory read live; CPU from the monitoring sampler when it can only be that container's). A part that cannot be read is left out. |
| `GET /api/v1/apps/{app}/logs` | read | Runtime log tail: the most recent lines across all of the app's tasks (current and recently stopped), merged by time, oldest first. `?tail=` (default 200, max 1000), `?level=` (`trace` … `fatal`) — drops only lines whose detected level is below it; a line with no detected level (`"lvl": ""`) is always kept. The level comes from a `level=` field or a severity word (`INFO`, `WARN`, `ERROR`, …) near the start of the line, so most unstructured output has none and passes the filter. `?since=` and `?until=` take an RFC3339 time or a duration ago (`10m`, `2h`); `until` needs `since`. `?contains=` keeps lines whose message contains the text, ignoring case (it searches up to each task's last 10 000 lines of the window, or 50 000 lines in all for a window with an end; a search that may have missed lines ends with a "log read incomplete" line). A line over 16 KB is cut, saying so. `?wait_for=` waits instead — see below. |
| `GET /api/v1/apps/{app}/deployments` | read | History, newest first. `?limit=` (default 20, max 50). |
| `GET /api/v1/deployments/{id}` | read | One deployment and the last ~8 KB of its build log. `?wait=` (seconds, max 120) waits while it is still running and answers once it is done or failed, or when the time is up (plus at most a quarter second for the closing reads — give a client timeout of the wait plus a few seconds). `"settling": true` means the spec is applied and Swarm is still converging — still `running`, not done. |
| `GET /api/v1/apps/{app}/config` | read | Saved settings, never a secret: source (image and tag, or git repository — scheme, host and path only, left out when it cannot be read safely —, branch, Dockerfile path, build args and secrets by name), resources (replicas, memory/CPU limits and whether they are the app's own or the instance default, restart policy, placement), healthcheck timing (not its command), ports, volumes with owners, [runtime revision](#save-runtime-settings), domains (paths, exposed, HTTPS, redirect, which protection kinds), links by variable, and `pending` — the settings sections saved but not applied yet. |
| `GET /api/v1/apps/{app}/placement` | operator | [Saved selection, eligible IDs and placement revision](#change-application-placement). |
| `PUT /api/v1/apps/{app}/placement` | operator | Save the complete selection and reconcile node labels. Check `label_sync.status`. |
| `GET /api/v1/apps/{app}/domain-settings?host=HOST` | read | [Saved settings](../internals/agent-api.md#existing-app-domains-krl-059) of one existing domain, its revision, the primary host and how many apps share this host. |
| `PUT /api/v1/apps/{app}/domain-settings` | write | Set one boolean with `host`, `setting`, `value` and `expected_revision`. Check `label_sync` separately from `changed`. |
| `GET /api/v1/apps/{app}/domain-status` | read | For each domain: what DNS resolves it to from the control plane, whether that is one of the addresses Krill knows for its gateway — `KRILL_ADVERTISE_ADDR` and the node its gateway task runs on (`points_at_gateway`; `gateway_known` is false when Krill knows none, and the addresses themselves are not listed — they are the nodes'). Behind NAT or a private network, the public address can be none of them, and for an HTTPS domain the certificate the gateway serves for it — issuer, validity, `days_left`, `trusted`, `default_cert` (Traefik's own self-signed certificate: none issued yet). |
| `GET /api/v1/backups` | read | Every configured backup of the organization — `database` (pg_dump), `volume` and `bucket` — with target, destination, schedule, retention, `enabled`, `running`, last run (`last_run_at`, to the microsecond; `last_status`; `last_error` — a summary Krill writes of what went wrong, never the stored text, which can carry a credential: the full error is on the backup's page in the UI) and `last_success_at`. `?app=` (its volumes and the databases and buckets it is linked to) or `?environment=project/env`. |
| `GET /api/v1/apps/{app}/env` | read | Variable **names** and their source (`literal` / `db-link` / `bucket-link`) — never values. |
| `POST /api/v1/apps/{app}/deploy` | write | Optional body `{"tag":"v1.2.3"}` for image apps — a bare tag, not a full image reference. Returns `{deployment_id, status}`. |
| `POST /api/v1/apps/{app}/rebuild` | write | Build without cache; Dockerfile apps only. Returns `{deployment_id, status}`. |
| `POST /api/v1/apps/{app}/reload` | write | If the service exists and wants tasks, restart its current spec (`{"action":"restart","status":"ok"}`). Missing or zero desired queues a deploy (`{"action":"deploy","status":"running","deployment_id":…}`), even for a global service without eligible nodes. A failed read does neither. |
| `POST /api/v1/apps/{app}/stop` | write | Cancel unapplied deployments, then scale to zero or remove a global service. An admitted tag stays saved. A later Deploy starts the app with the saved settings. |
| `POST /api/v1/apps/{app}/apply-settings` | write | `{"expected_latest_deployment_id":42}` — apply saved settings to the pinned image. |
| `POST /api/v1/apps/{app}/rollback` | write | `{"expected_latest_deployment_id":42,"source_deployment_id":37}` — roll out a confirmed snapshot, not database or volume contents. |
| `POST /api/v1/apps/{app}/env` | write | `{"key":"K","value":"V"}` or `{"key":"K","remove":true}` — one line, the rest untouched. The value must be a single line (base64-encode a PEM key or JSON). |
| `POST /api/v1/backups/{kind}/{id}/run` | write | Start a configured backup now, like **Back up now** in the UI. It applies the backup's retention like a scheduled run, so it can delete the oldest stored copies (with retention 1, the only older one). Answers `{"status":"started","started_at":…}`; follow it in `GET /api/v1/backups` until `running` is false — its result is the one whose `last_run_at` equals `started_at` (a later one is a later run's; an earlier one means this run recorded nothing). `409` when a backup or restore of it is already running. |
| `POST /api/v1/environments/{project}/{env}/databases` | provision | `{"name":"app","server":"main"}` (+ optional `db_name`, `username`) — a logical database and its owner user inside an existing Postgres server, which must be running. The password is never returned. |
| `POST /api/v1/environments/{project}/{env}/apps` | provision | `{"name":"bot","image":"ghcr.io/acme/bot","tag":"v1","port":8080}` (+ optional `registry`, `domain`) — an image app, **not deployed**. `domain` is `{"host","tls","exposed","paths"}`; without it the app gets `<name>.<base domain>`, internal and without HTTPS. |
| `POST /api/v1/apps/{app}/domains` | provision | `{"host":"bot.example.com","tls":true,"exposed":true,"paths":["/webhook"]}` — another domain of the app; routing applies at once to a deployed app. A host other apps already use has one HTTPS setting for all of them: omit `tls` to take it, or pass the same value. |
| `POST /api/v1/apps/{app}/db-links` | provision | `{"var":"DATABASE_URL","database":"app"}` (a logical database of the app's environment) or `{"var":"REDIS_URL","server":"cache"}` (a Redis-compatible server); optional `field` — default `url`; an S3 server needs one of `endpoint`, `access_key`, `secret_key`, `region` (`{"var":"S3_ENDPOINT","server":"files","field":"endpoint"}`) — and, for Postgres, `scheme` (`postgres` or `postgresql`). Applied on the next deploy. |

A database server or registry is named by its name or id; a reference that is one's name and
another's id is refused as ambiguous, and so is an environment path when two projects share a
name. A new database is refused (`409`) when the server already has a database or role of that
name that Krill does not manage — it is never touched.

The four creating routes are **idempotent** on a natural key — the name in the environment, the
host on the app, the variable on the app. Repeating a request that already took effect returns
the existing resource with `"created": false`; one that names an existing resource with other
settings answers `409 conflict` and changes nothing. Use the web UI for deletion.

**Editing an existing domain** requires write access, not a new provisioning request. Read
`domain-settings` with the exact host from app config (including case), then send one change:

```json
{"host":"old.example.test","setting":"redirect_to_primary","value":true,"expected_revision":"<revision from the read>"}
```

`host_tls` affects every app sharing the host. `exposed` preserves paths and protection.
`redirect_to_primary` redirects the whole host even when exposure is off. Selecting a new
primary (`setting: "primary"`, `value: true`) retargets existing redirects. On conflict, reread
and compare; never refresh the revision automatically. Fixed Link ingress excludes these routes.

`changed` describes the saved setting, not live traffic. If `label_sync` is `failed`, the old
route may still be public. Check the saved state and scope again. If they match the intended
change, repeating the same value with the current revision reconciles labels without rewriting
the setting. Even when `label_sync` is `requested`, verify traffic, including each shared app's
paths after a TLS change. See the [revision and sync contract](../internals/agent-api.md#existing-app-domains-krl-059)
and [operator recovery steps](../../skills/krill-deploy/SKILL.md#change-an-existing-app-domain).

If **Stop** fails, check live status and deployment history before any retry.
Cancellation can precede a scale failure. Conversely, the service may already
be down while a cancelled deployment still reads `running` or the saved app
status is stale. If stopping is still intended and no new work has started,
Stop again to retry recording the cancellation and status.

Deploys are **asynchronous**: `deploy`, `rebuild` and Reload with `action: "deploy"` return a `deployment_id` at once, and the
caller waits with `GET /api/v1/deployments/{id}?wait=120` (repeat while it still says `running`)
until `running` becomes `done` or `error`. `done`
means Swarm finished the rolling update with the new tasks running. A deployment is `running`
while it waits in the queue and builds, then for the convergence wait —
`KRILL_CONVERGE_TIMEOUT`, or a healthcheck's start period plus a minute when that is longer —
and, if the service is still starting then (an image still pulling), for up to 20 more
minutes before it becomes `done` or `error`; keep polling. While it runs, `log_tail` is empty — the build log is saved
when the deployment ends, and the live log is on the app's Deploys tab. A deploy that never
converges ends `error` with `⚠ service still starting` and `❌ service did not converge` in its
log. While it is in that last phase the answer says `"settling": true`. An env
edit changes the app's configuration but restarts nothing; it takes effect on the next deploy.

### Application write bodies

For `env`, `deploy`, `rebuild`, `reload`, `stop`, `apply-settings` and `rollback`,
send one flat JSON object, up to 64 KiB per REST body or MCP `arguments`.
Only MCP adds a required string `app` to the same fields. Invalid Unicode, extra,
repeated or differently cased keys, `null`, wrong types and trailing data are
`invalid` (REST 400). A read-only token gets 403 before REST reads the body.

Send one JSON-RPC message or supported batch per MCP POST (4 MiB total).
Trailing JSON causes HTTP 400 without executing the first message. The server
allows five seconds to read the REST body or MCP POST, not to run the tool.

- `{"key":"MODE","value":""}` saves an empty literal, not a removal. Omit `value`
  only for `{"key":"MODE","remove":true}`. `remove:false` alone is invalid.
- Rebuild, Reload and Stop take no fields. Stock Deploy can omit `tag` or use
  `"tag":""` to keep the saved source. For these four REST calls, `{}` or no
  body is valid. Fixed ingress allows only single env drafts and its special
  REST Deploy with a different preloaded local tag.
- For [Apply and Rollback](../internals/agent-api.md#apply-settings-and-rollback-krl-058),
  copy the newest attempt ID (including failures, `0` for empty history). For
  rollback also supply the positive source ID. Use exact signed 64-bit JSON
  integers, not strings, fractions or exponents. Never refresh the expected ID
  automatically after a conflict.

### Change application placement

`GET /api/v1/apps/{app}/placement` (`krill_app_placement` with `app`) returns
`id`, saved `mode` and `node_ids`, `eligible_node_ids` (ready and active now)
and `revision`. A saved ID can be missing from the choices. Use full Swarm IDs,
not the display names in `config`. Both reading choices and writing require
`operator` in this organization, including previously issued tokens, with live
org admin/owner and instance admin on every call, even in an open MCP session.
`read`, `write` and `provision` gain nothing. `config` remains an org read.

**Confirm before saving.** Changing node labels can move or stop tasks immediately
if the running service already requires the label. Switching to `any` may leave
that service with no matching node until a rollout. If no task is running,
Apply cannot start it: request approval for Deploy. Check local images, volume
data and permissions first: this does not copy data, run chown, change the
service mode or deploy.

`PUT /api/v1/apps/{app}/placement` (`krill_set_placement` adds `app`) takes
one exact object, at most 64 KiB, no extra, duplicate or null fields:

```json
{"expected_revision":"<placement revision>","mode":"pin","node_ids":["<eligible ID>"]}
```

- `pin` spreads replicas over selected nodes; `global` runs one task per
  selected eligible node, ignoring the replica count. Both require at least one
  distinct ID. Provide the whole set. `any` requires `[]` and allows all nodes;
  owned volumes block it on a multi-node cluster.
- Use the **placement** revision, not `config.revision`. A changed draft or
  eligible set, a missing or unavailable selection or a busy placement is a
  conflict (409). Invalid bodies and ambiguous paths are 400. Insufficient
  rights are 403 before lookup; a foreign app is 404. Gateway transitions and
  `via_relay` lock the operation (423). Fixed ingress hides GET (404), refuses
  PUT (423) and omits both tools. A failed initial node lookup is 503.
- Success returns the saved snapshot plus `label_sync`. Check `status` even on
  HTTP 200: `complete` means Docker acknowledged each operation, including no-ops;
  `partial` includes a failure to list nodes after saving. `set`, `cleared`,
  `failed` and `skipped` list node IDs when known and nonempty. Failed removals
  block additions. Acknowledgement is not proof of running tasks.
- After `partial`, conflict or lost contact, read placement again and compare
  intent, scope and eligibility. Only if still approved, repeat the full selection
  with the current revision to reconcile labels. Never silently drop nodes or
  switch to `any`. Check app status and `config.pending`; Apply or deploy the
  service specification separately and verify the rollout.

### Save runtime settings

First read `GET /api/v1/apps/{app}/config` (`krill_app_config`). It shows saved
ports, mount paths and owners, healthcheck timing and an opaque `revision` in
stock Krill. Send that value as `expected_revision` **in every body** below.
MCP takes the same object plus `app`. One JSON object, at most 64 KiB, exact
field names, no duplicates, nulls or extra fields. These writes are unavailable
in fixed ingress. Use protected stdin or a secure HTTPS client for sensitive
values and commands, not command arguments, query parameters or a model transcript.

| PUT under `/api/v1/apps/{app}` | MCP | Minimum | Fields besides `expected_revision` |
|---|---|---|---|
| `/volumes` | `krill_set_volume` | operator | `action: "add"`, `name`, `mount_path`, optional `owner`; `action: "owner"`, `name`, `owner`; or `action: "detach"`, `name`. |
| `/ports` | `krill_set_port` | operator | `action: "add"` or `"remove"`, `host_port`, `protocol` (`tcp` or `udp`). Include `container_port` only for add. Ports are integers 1–65535. |
| `/healthcheck` | `krill_set_healthcheck` | operator | Patch `command`, `interval`, `timeout`, `start_period`, `retries` (integer 0–2147483647). Omitted fields stay unchanged. |
| `/resources` | `krill_set_resources` | operator | At least one of `memory_limit`, `cpu_limit` (strings), `replicas` (integer 1–20), `restart_condition` (`any`, `on-failure`, `none`), `restart_max_attempts` (integer 0–2147483647; 0 means unlimited). |
| `/env-batch` | `krill_batch_env` | write | `edits`: 1–128 distinct keys, each with `value` (including `""`) or `remove:true`. |

Example resource draft: set half a CPU and two replicas, restore memory
inheritance and leave restart settings unchanged.

```json
{"expected_revision":"<revision>","cpu_limit":"0.5","memory_limit":"","replicas":2}
```

Resource writes are restricted to the token's organization. Existing `operator`
tokens qualify only while the owner is both an org admin/owner and an instance
admin, even on an open MCP session. `write` and `provision` do not qualify.
Use a unique app path or the verified ID. Both `config` and resource writes
reject ambiguous paths (400); a foreign app is 404 after the permissions check.
Ingress ownership or transition blocks these writes (423).

Limits use the same units as Advanced (`256m`, `1g`, `0.5` CPUs). Surrounding
whitespace is trimmed. A nonempty limit must be finite, positive, fit in the
supported integer range and reach 6 MiB or 0.01 CPU respectively. Send `""`
to clear one override, not `0` or `null`. Omit fields to keep them. In `config`,
`resources.memory_limit_source` and `cpu_limit_source` are `explicit`, `default`
or `none` (no limit value). These are effective **next-deploy** settings, not a
live measurement. A changed effective spec appears under `pending.sections` as
`runtime` when comparable. Global placement ignores replica count.

Example batch (replace the revision with the one reviewed):

```json
{"expected_revision":"<revision>","edits":[{"key":"MODE","value":"worker"},{"key":"OLD_MODE","remove":true}]}
```

- Named mounts need a unique slug and clean absolute path on this app. `owner`
  is `uid:gid` or `uid` (0–65535); `""` clears automatic chown. Select `pin` or
  `global` first if the Swarm has multiple members or Krill has a registered
  worker. Even drained or unregistered members count. With `any`, missing or
  failed Swarm discovery blocks setting an owner (503), not clearing it.
  Detach keeps Docker data and refuses any backup schedule, even paused.
  Review schedules instead of deleting them to retry.
- Published ports bypass Traefik. The host/protocol pair must be free; TCP also
  checks DB and console ports and refuses publishing a metrics endpoint.
- A new check needs a single-line command. Omit it when editing timings only.
  Use duration strings such as `30s` (zero or at least `1ms`), `""` to reset a
  duration, or `command:""` alone to clear the override and its timings. The
  image's healthcheck may still run. The command runs inside the container on a
  later rollout; do not embed credentials.
- Only literal `KEY=VALUE` lines change. No CR, LF, NUL or leading/trailing
  whitespace in values. Internal spaces are preserved. A duplicate key, an
  attempt to set a linked or active metrics variable, or any invalid edit
  rejects the batch. Removal does not unlink. Surviving keys keep their public or
  secret classification; new keys default to secret.

Success returns `{id,revision}`, **not a deployment**. Read `config` again:
`pending.known:false` means no reliable comparison, not that settings are live.
Apply settings or deploy separately. Re-read after a lost response or `409`
(stale revision, placement, schedule or port conflict); never automatically
refresh the precondition. Advanced and Variables save whole sections in the
panel. A panel save invalidates older conditional API writes and vice versa.
Reload the page and review the latest settings before reapplying an edit.
Single-key `POST /env` edits the latest draft without a precondition, even in
fixed ingress. A later edit to that key wins. Prefer an app ID: a concurrent
rename does not retarget or cancel an already resolved single-key edit. Use a conditional batch in stock
when a concurrent change must stop the edit. Only the panel can classify keys.

### Waiting for a log line

`GET /api/v1/apps/{app}/logs?wait_for=listening&timeout=90` watches the app's log for a **new**
line containing `listening` (ignoring case), at most `timeout` seconds (default 60, max 120). It
looks only at lines written after the call opened the live stream, whatever their timestamps (a
worker's clock may lag); it does not search what was logged before. The answer is an object:
`{"found", "stopped_by", "match", "lines", "following_since", "incomplete"}` — `stopped_by` is
`match`, `timeout`, `ended` (the service went away), `error` (the live read broke),
`shutdown` (Krill is restarting) or `cancelled`; `lines` are the `tail` lines before the match
(default 20), the match and a few after it; `following_since` is when Docker accepted the live
read — lines written before it are not covered, and neither, possibly, are the first moments after
it (Docker attaches each task's reader a little later and does not say when); `incomplete` says the
live read broke, so a missing match is no proof the line never appeared. `wait_for` cannot be combined with `since`, `until`,
`contains` or `level`. An installation runs a few log waits at once; a further one answers
`503 unavailable` — retry shortly.

To look for a line after a deploy across the gaps between calls:

1. Read with `contains=listening&since=<the deployment's started_at>`. If the line is there, done.
2. Otherwise wait: `wait_for=listening&timeout=90`.
3. If the wait ends without a match — a timeout, `ended` or `error` — read with `contains` and the
   same `since` once more. It covers the moments between steps 1 and 2 and the start of the wait.

The last read is bounded too (a scan cap and a time limit): when it ends with the "log read
incomplete" line, or the wait said `incomplete`, the answer is inconclusive, not "not there". And a
generic line such as `listening` can come from the previous release's task while a rollout is under
way — `since` is the time the deploy was queued, not when the new task started. To prove the new
release is up, look for a line only it prints (its version), and check the replicas and `health`
in the app status as well.

**Known limitation — lines over 16 KB.** Docker's `json-file` logging driver stores a line longer
than 16 KB as several records, each with its own timestamp, and Krill joins them as they come
without telling the pieces apart. So a `contains` or `wait_for` text that falls across the join
of two pieces is not found, and the joined line carries the second piece's timestamp inside its
message. Within one task, an unfinished stdout piece can also run into a stderr record that
follows it; when the two sit on either side of `until`, the stderr text is let into the window
under the earlier piece's time. Shorter lines are not affected. A fix is planned.

## Notes

- `KRILL_AGENT_API_ENABLED` (default `true`) switches **both** surfaces; with `false`, `/api/v1`
  and `/mcp` answer 404.
- **60 requests per minute per token**, then `429` with `Retry-After`. MCP spends the budget
  faster than REST: a session costs an `initialize` and a `tools/list` before the first call.
  Give each machine or agent its own token. A call that waits (`wait`, `wait_for`) counts once,
  however long it waits, and ends early when Krill shuts down.
- `401` means the token was rejected. `503 unavailable` can mean the token could
  not be checked, the transactional store is unavailable or Swarm discovery
  failed. Do not reissue the token or automatically replay a conditional save.
  Respect `Retry-After`, then re-read config or placement and verify intent.
- Stock Deploy, Rebuild and Reload **when it needs a deployment** can be refused:
  `409 conflict` when this app already has a deployment in progress (poll it), `503
  unavailable` with `Retry-After: 30` when the queue is full, the organization has
  `KRILL_MAX_BUILDS_PER_ORG` deployments in progress, or Krill is shutting down.
  A refused tag is not saved. Admission returns a `deployment_id`; a restart does not.
- Reading env values is deliberately impossible: everything an agent reads reaches its model
  provider. Writing a value is allowed.
- Tokens cross the network in clear text over plain HTTP. Krill logs a warning at startup when
  the API is on and the public URL isn't `https://` — put Krill behind TLS.
- Every write is logged with the token id and user id — never the token or an env value.
- Several installations: app ids repeat across them. Check `instance` in `whoami` before a write
  and prefer a unique path (`krill-cli -c NAME whoami` shows the instance per stored login). `instance.url` tells installations apart only when each has its own
  `KRILL_PUBLIC_URL` or panel domain; two that both say `http://localhost` cannot be told apart
  this way.

## Webhooks

Separately from the API, each app can opt into **auto-deploy** in its **Settings** tab, **Auto-deploy**:

- **Dockerfile apps:** add the shown URL and secret as a GitHub webhook for `push` events. A push
  to the configured branch builds and deploys; the signature (`X-Hub-Signature-256`) is
  verified.
- **Image apps:** call the deploy hook from CI after `docker push`, with the secret as a bearer
  token and an optional `?tag=`.

When a deploy can't be queued — one is already running for that app, or the organization is at
`KRILL_MAX_BUILDS_PER_ORG` — both endpoints answer `503` with `Retry-After`. GitHub does not
retry failed deliveries; redeliver from the webhook's *Recent Deliveries* page.
