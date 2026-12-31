# krill-cli — manage Krill and deploy apps

`krill-cli` uses Krill's REST API. Start with `krill-cli -c NAME --json whoami` to verify
which installation and organization will answer, then `krill-cli -c NAME --json workspace`
to find projects and environments on stock Krill. See [operations by topic](#operations-by-topic)
for commands, required roles and confirmation steps. `krill-cli version` reports the local
client version, not the server version.

Use `remote-deploy APP` to run the [server-side Deploy](#deploy-a-saved-source) from any directory.
Use `deploy` (alias `up`) to build an image **on your machine**, push it to a registry and
deploy it to an existing image app. Local delivery keeps the build off a small server.

Both deploy paths target an existing app. See [provisioning](agent-api/provision.md) for creation.

## Install

Download the latest release tarball for your platform — `linux` or `darwin`, `amd64` or
`arm64`:

```sh
VERSION=$(curl -sSLo /dev/null -w '%{url_effective}' https://github.com/proshik/krill/releases/latest | sed 's#.*/##')
curl -sSL "https://github.com/proshik/krill/releases/download/$VERSION/krill-cli_${VERSION}_darwin_arm64.tar.gz" \
  | tar -xz && sudo mv krill-cli /usr/local/bin/
```

or build it with Go:

```sh
go install github.com/proshik/krill/cmd/krill-cli@latest
```

## Deploy a saved source

On stock Krill, use a write-capable token whose owner is still an org admin or owner.
Check `whoami` in the intended context. Pass an explicit ID or exact path; the project
can select a context but cannot fill in the target. No local Git, Docker, `krill.yaml`,
tag calculation or push is required.

```sh
krill-cli -c prod --json remote-deploy acme/production/bot
# {"deployment_id":418,"status":"running"}
krill-cli -c prod --json deployment 418 --watch
krill-cli -c prod --json status acme/production/bot
```

`remote-deploy APP` uses the saved image and tag or builds the saved Dockerfile with
layer cache. `remote-deploy APP --tag v2` changes **only** an image app's tag on
admission. A repository, full image reference or tag on a Dockerfile app is invalid.
Use `rebuild APP` for a Dockerfile build **without** cache.

Omit `--tag` to keep the saved source. Omit `APP` on `reload` to use the app in
`krill.yaml`. An empty shell variable is **not** an omission: `remote-deploy APP --tag ""`,
`remote-deploy APP --tag=` and `reload ""` exit 2 without any HTTP request.

`reload [APP]` returns one of two receipts. If the service exists and wants tasks,
`{"action":"restart","status":"ok"}` requests a restart of its current spec. No new
settings are applied and there is no deployment ID. A missing service or zero desired
tasks (including global mode with no eligible node) triggers a **full deploy** instead:
`{"action":"deploy","status":"running","deployment_id":419}`. A failed state read
does not fall back to Deploy.

Exit 0 confirms the request, not readiness. Follow the returned ID as above;
`settling: true` is still running. Check replicas and health separately. Neither
submission retries: 401/403 means insufficient access (exit 6), 404 a missing or
foreign app or route (2), 409 a conflict (3), and Krill's `503 unavailable` a
temporary refusal (1; respect `Retry-After`). Other 5xx responses (including a
proxy's HTML 503), redirects and lost, incomplete or inconsistent replies after
submission mean **unknown** (4). A restart may have
reached Swarm even on HTTP 500. Inspect `deployments APP` and `status APP` on the
same server and in the same context before considering another write. The newest
ID might belong to someone else.

Fixed ingress has a different REST-only Deploy at the same URL. `remote-deploy`
first checks `GET /api/v1/backups`, an org read available only on stock Krill.
A blocked route, unavailable store or unreadable list prevents submission. This
check is not atomic: do not use it during an ingress transition or through a
proxy that caches or routes the two requests to different installations.

## Deploy

For local image delivery:

```sh
krill-cli login --server https://krill.example.com   # reads the API token from stdin
cd ~/code/my-bot
krill-cli init                                       # pick the app; writes krill.yaml
krill-cli deploy
```

```
$ krill-cli deploy

  app       acme/production/bot  (image)
  image     ghcr.io/acme/bot
  tag       main-a1b2c3d4e5f6
  platform  linux/amd64
  via       registry

✓ build    18.4s
✓ push     ghcr.io/acme/bot:main-a1b2c3d4e5f6   41.2s
✓ deploy   queued  #418
✓ rollout  1/1 running

https://bot.example.com
```

The token is an [API token](agent-api.md#1-issue-a-token) with write level.

## `krill.yaml`

Committed with your application. It holds **no secrets** — the token lives in
`~/.config/krill/config.json` — and an unknown key is a parse error, which keeps a `token:` from
quietly ending up in a commit.

```yaml
app: acme/production/bot
image:
  repository: ghcr.io/acme/bot    # must match the app's image in Krill
  platform: linux/amd64           # what the SERVER runs, not your laptop
build: { context: ., dockerfile: Dockerfile }
tag:   { strategy: git }          # git | timestamp
delivery: registry
```

**`platform` defaults to `linux/amd64`, not to your machine.** An image built for an
Apple-silicon laptop and deployed to an amd64 server loads fine and dies on start with
`exec format error`, visible only in the container log. If your server is arm64, say so here.

## How the image reaches the server

| `delivery` | What happens |
|------------|--------------|
| `registry` (default) | `docker push`, then Krill pulls. Only changed layers cross the network — usually a few MB per deploy. Needs a registry account; for a private repository, Krill also needs [its own pull credentials](registries.md#private-registries). |
| `upload` | **Planned, not implemented** — refused before anything is built. It would stream the image straight to Krill without a registry, at the cost of shipping the whole image on every deploy. |

## Operations by topic

- [Workspace and access](agent-api/workspace.md)
- [App sources and releases](agent-api/apps.md)
- [Provisioning](agent-api/provision.md)
- [Application domains](agent-api/domains.md)
- [Databases, buckets and bindings](agent-api/data.md)
- [Tenant and instance backups](agent-api/backups.md)
- [Instance operations](agent-api/operations.md)
- [Monitoring and telemetry](agent-api/monitoring.md)
- [Link and ingress](agent-api/link.md)

## Commands

Use the [action matrix](../internals/agent-api-coverage.md) to match a panel action to its
REST route, MCP tool and CLI command. For example, changing replica count on the app's
Advanced form corresponds to `PUT /api/v1/apps/{ref}/resources`, `krill_set_resources`
and `krill-cli -c NAME set-resources APP` with [JSON stdin](#save-a-runtime-draft).
The form needs org admin/owner; the API and CLI require a live operator. Neither deploys.

Other command groups include [release actions](../internals/agent-api.md#apply-settings-and-rollback-krl-058),
[domain settings](../internals/agent-api.md#existing-app-domains-krl-059),
[update](../internals/agent-api.md#instance-updates-krl-053),
[state-backup](../internals/agent-api.md#instance-state-backups-krl-054),
[link traffic](../internals/agent-api.md#link-traffic-krl-055) and
[link ingress](../internals/agent-api.md#link-ingress-lifecycle-krl-057).
`login`, `context`, `init`, `version` and shell completion manage local state or output.
`deploy` (alias `up`) still requires a project and `docker` on `PATH` even with
`--skip-build --skip-push --allow-missing-image`.
Use [remote-deploy](#deploy-a-saved-source) instead to run the server's saved source.
If Stop fails, check `status` and `deployments`: cancellation or scale-down may
already have happened. Stopping a global service removes it. Fixed ingress only
supports a special REST Deploy for the selected image, not these CLI actions.

For automation, select a saved login with `-c/--context NAME` and request `--json` where supported.
Unset `KRILL_SERVER` and `KRILL_TOKEN` when using a saved login: they can override its address
and credential. With `--json`,
read commands such as `whoami`, `apps`, `status`, `config`, `domains`, `logs`, `deployments`,
`deployment`, `env`, `backups`, plus `deployment ID --watch`, `remote-deploy`, `reload`,
`rebuild` and `backups run` print only JSON on stdout; messages go to stderr.
`deploy`, `stop` and `env set|rm` print progress or a confirmation line whatever
`--json` says — read their exit code. An `APP` argument is a numeric id or a
`project/environment/app` path. Only optional `[APP]` arguments default to `krill.yaml`'s `app`.

**Human-only commands.** For `set-autodeploy-secret`, `backups destinations create`,
`state-backup target` and private `notifications` actions (`pair`, `enable-infrastructure`,
`test`, `digest`, `infrastructure-digest`, `receipt`), the operator must use a trusted,
unrecorded foreground terminal with an explicit saved HTTPS context. Omit `--json` and
`--server`, unset `KRILL_SERVER`, `KRILL_TOKEN` and `KRILL_CLI_CONTEXT`, and do not redirect
input or output. [Link pairing](agent-api/link.md) uses `--relay-context` and `--client-context`
instead of `-c` and also refuses `--json`. Never send credentials through an agent.

Pass the exact name, not a URL: `krill-cli status 'Team A/prod/logs'` shows the app
named `logs`. The CLI escapes each segment, including `.` and `..`, and treats `%2F`
as literal text. A duplicate path is refused, not an old-server error. Check `whoami`
and `apps` in the intended context. Use the verified numeric ID for duplicates, names
containing `/`, or if an older server or proxy cannot preserve the exact path. For
noncanonical escapes or leading or trailing whitespace the CLI checks support with
`whoami` before requesting an action. `init --app 17` pins that ID in `krill.yaml`;
`init` never saves an ambiguous path and uses the selected ID for paths an older
server could misread, including app names like `logs`. The human-readable `apps`
list points out paths that require a numeric ID on the connected server.
On older servers use IDs for duplicate paths even if the server accepts a name.

| Common command | What it shows or does |
|---------|-----------------------|
| `whoami` | Organization, token level, the owner's live role, `can write`, and which installation answered — `instance` URL and version. App ids repeat across installations: check this before a write when you have several contexts. |
| `status [APP]` | Status, replicas, node, image, domains, last deployment, and when Swarm answers: the newest tasks (state, node, exit code, error — what `docker service ps` shows), tasks that ended since the last deploy, container health and memory/CPU. While the last deployment runs, it says whether it is applied and Swarm is still converging. |
| `config [APP]` | Saved settings without secrets — source, resources, placement, healthcheck timing, ports, volumes, domains, links — and `pending`: sections saved but not applied yet. |
| `domains [APP]` | Per domain: what DNS resolves it to, whether that is Krill's gateway, and the certificate the gateway serves (trusted, days left, or Traefik's default one: none issued yet). |
| `logs [APP]` | The runtime log, newest lines across all tasks. `--tail`, `--level`, a window `--since`/`--until` (RFC3339 or `10m`), `--contains TEXT` (ignores case). `--wait-for TEXT --timeout 90s` waits on the server for a **new** line instead (at most 2 minutes; not combinable with the window, `--contains` or `--level`). |
| `deployment ID [--watch]` | One deployment and its build log tail; `--watch` waits until it ends. |
| `backups [--app APP \| --env PROJECT/ENV]` | Configured backups: schedule, retention, running, last run, its status and error, last success. |
| `backups run KIND ID [--wait] [--timeout 30m]` | Start a configured backup now (write level). Before starting, the CLI reports the configured keep count on stderr when available, even for paused or manual-only schedules. `--wait` follows **this** run to its result; with `--json` it prints `{"started", "result"}` — `result` is the entry whose `last_run_at` equals `started_at`, `null` when the wait ended without it (the last entry seen is then under `last_seen`, never as `result`). A stored copy whose old copies could not be pruned is still `ok`, with the warning in `last_error`. |
| `backups schedules show KIND ID`, `backups schedules preview`, `backups schedules create`, `backups schedules pause`, `backups schedules resume`, `backups schedules delete CONFIRM_ID`, `backups schedules operation ID` | Review and save tenant schedule policy (live operator). Preview reads request JSON; apply reads the complete preview from stdin. |

**Waiting happens on the server.** `deploy`, `rebuild --watch` and `deployment ID --watch` ask
Krill to hold each request while the deployment runs and to answer the moment it ends, so a
ten-minute build costs a handful of requests. Each request waits up to 2 minutes and none is
started past `--timeout`; one already under way may take up to 5 s longer to answer.
(`rebuild --watch` has no `--timeout`: it watches for 10 minutes.) Krill saves the build log
when the deployment ends, so the log tail is printed then. With `--json`, `deployment ID --watch`
and `rebuild --watch` print no log and end with the last deployment the server sent — nothing
when none arrived, and on exit `4` one that may still read `running`: the outcome is unknown.
Ctrl-C stops a watch the same way (exit `4`, last deployment printed). Against a Krill too old to wait, the CLI notices the immediate
answers and falls back to its old poll schedule (1, 2, 3, then every 5–10 s), which stays inside
the token's rate limit. A `502`/`504` from a proxy in front of Krill counts as lost contact: it
is retried, and a watch that never gets an answer exits `4`, not `1`; after a `504` on a held
request the watch stops asking the server to hold and polls instead.

**An older Krill.** `whoami` shows no instance, and `config`, `domains`, `backups`,
`logs --since/--until/--contains` and `logs --wait-for` exit `2` saying the server needs an
update — they never print a plausible answer the server did not actually filter.

### Single variables and application actions

`krill-cli env set MODE=worker APP` writes a draft. `env set MODE= APP` sends
`{"key":"MODE","value":""}` and **keeps the key**. `env rm MODE APP` sends
`{"key":"MODE","remove":true}` without a value. A missing value is not an
empty string. Use [batch stdin](#save-a-runtime-draft) for secrets, not argv.

The CLI puts `APP` in the REST path, never in the body. `rebuild`, `reload` and
`stop` send `{}`. Stock Deploy takes `{}` or a string `tag`; the CLI delivery
flow sends the selected tag. All four routes also accept no body. For
`apply-settings APP --expected-latest-deployment-id ID` and
`rollback APP SOURCE --expected-latest-deployment-id ID`, copy the exact newest
attempt ID (0 for empty history) and a positive source ID for rollback. The CLI
sends integers `expected_latest_deployment_id` and, for rollback only,
`source_deployment_id`. Do not update the expected ID automatically on retry.
See [write formats and limits](agent-api.md#application-write-bodies). Fixed ingress
keeps single edits as drafts; its special Deploy is REST-only.

### Change placement

```sh
krill-cli -c prod placement acme/production/bot
krill-cli -c prod set-placement acme/production/bot < "$REQUEST_FILE"
krill-cli -c prod placement acme/production/bot
krill-cli -c prod --json status acme/production/bot
```

Both commands require an explicit app and a live `operator` for its organization
(org admin/owner **and** instance admin, including existing tokens). They print
JSON. For a proxy that normalizes encoded dot segments in project names, use
the verified numeric app ID. Review the [placement request](agent-api.md#change-application-placement)
before writing: send `expected_revision` from **placement**, not config, `mode`
and the entire `node_ids` array on stdin. No `app` in the body. No fixed ingress.

**Labels can move or stop running tasks immediately**, even though this does
not deploy. Exit 0 confirms saving, not scheduling. Inspect `label_sync.status`
and check the actual tasks. For `partial`, a lost response or exit 3, re-read
and compare before deciding whether to repeat the same selection with the
current revision. Never fall back to `any`. Apply or deploy separately. With
no tasks running after a switch to `any`, Apply is unavailable; a separately
approved Deploy is needed.

### Save a runtime draft

Run `krill-cli -c NAME --json config APP` first. Check the target and put its
`revision` into `expected_revision` in the [REST request](agent-api.md#save-runtime-settings).
Pass that JSON on stdin, without an `app` field. These commands require an
explicit APP, need no local project or Docker, and print `{id,revision}` as JSON:

| Command | Access | Body |
|---|---|---|
| `set-volume APP` | operator | `action` (`add`, `owner`, `detach`), `name`, mount path or owner as applicable |
| `set-port APP` | operator | `action` (`add`, `remove`), `host_port`, `protocol`; `container_port` on add |
| `set-healthcheck APP` | operator | Only the fields to change. Omit `command` to keep it. |
| `set-resources APP` | operator | Patch `memory_limit`, `cpu_limit`, `replicas`, `restart_condition` or `restart_max_attempts`. Omit to keep, use `""` to reset a limit. |
| `env batch APP` | write | `edits` array of literal sets and removals, all or none |

For example, to restore only the CPU default, put
`{"expected_revision":"<reviewed revision>","cpu_limit":""}` in a protected
file outside the repository. Use an operator token with current org admin/owner
and instance admin rights. Verify `resources.cpu_limit_source` is `default` or
`none` and check `pending` before deciding whether to Apply. Fixed ingress and
gateway transitions block saving.

```sh
krill-cli -c prod set-resources acme/production/bot < "$REQUEST_FILE"
krill-cli -c prod --json config acme/production/bot
```

For a literal env batch, use a separate file:

```sh
krill-cli -c prod env batch acme/production/bot < "$REQUEST_FILE"
```

For these commands and `set-placement`, supply one UTF-8 JSON object up to
64 KiB on protected stdin. Duplicate keys are not merged: the server rejects
them. You can interrupt an open pipe with Ctrl-C. The CLI does not follow
redirects or retry. If the draft request is refused, stderr reports the HTTP
status, a known code (or `http_STATUS`) and validated request ID and `Retry-After` seconds when
available, never the proxy's message. A missing or malformed receipt does not
prove the save failed. Read `config` or `placement` again before acting.

Never put commands or secret values in argv. Prefer `env batch` even for one
secret; legacy `env set` takes its value on the command line. No draft command
deploys. Inspect `config` and `pending` before applying separately. If `revision`
is missing, stop. On conflict (exit 3) or loss of contact re-read before deciding;
never automatically renew a revision or split a batch into single writes.

A panel save in Advanced or Variables can cause this conflict. CLI saves also
invalidate open forms: reload and review before saving again. `env set` and
`env rm` edit the latest draft but cannot detect a concurrent edit of the same
key. Use `env batch` for a conditional edit, even for one key. Literal edits do not change
classification; new literal keys are secret.

### Exit codes

| Code | Meaning |
|------|---------|
| `0` | accepted (not ready) for `remote-deploy` and `reload`; for `logs --wait-for`, the line was seen; for `backups run --wait`, this run succeeded |
| `1` | Krill's `503 unavailable` on submission, a failed deployment or an unexpected error; `backups run --wait`: this run failed or recorded nothing |
| `2` | configuration, arguments, missing app or route, or an unsupported command |
| `3` | runtime draft conflict, deploy already in flight (`remote-deploy`, deploying `reload`, or local `deploy --no-wait-for-lock`), or a backup of that one is already running |
| `4` | unknown submission or wait outcome: lost receipt, watch timeout or lost contact; `logs --wait-for` did not see the line (no proof it never came); `backups run --wait` timed out or a later run overwrote the result |
| `5` | deployed but not running |
| `6` | authentication — the token was rejected or lacks the level |

After exit `4`, do not repeat a write automatically. Inspect the target or the original
operation ID in the same context. For example, a schedule receipt with `scheduler: pending`
means the policy was saved but scheduler installation was not confirmed. Check
`backups schedules operation ID` rather than submitting another change.

## Notes

- **Checks run before the build.** The token's level, the app's existence and source type, and
  whether `image.repository` matches what Krill pulls are verified first — a repository
  mismatch would otherwise produce a green deploy of the *old* image.
- **Check the server mode.** See [provisioning](agent-api/provision.md) and
  [Link](agent-api/link.md) for client availability on stock Krill.
  Fixed ingress has a [reduced API](../internals/agent-api.md#agent-api-in-installed-fixed-ingress-krl-052);
  its special REST-only Deploy is not a CLI workflow. Return-only allows just ingress
  operation lookup and return. A disabled Agent API cannot be reached through the CLI.
- **Use a separate token per machine.** The 60 requests/minute limit is per token, so sharing
  one with an MCP session makes the two compete.
- **There is no `logs -f`.** Live streaming uses a WebSocket authenticated by a browser session,
  which an API token can't open. `logs --wait-for` covers the usual reason for one: waiting for
  a line such as `listening` after a deploy.
- A dirty working tree still builds; the tag gets a `-dirty-<HHMMSS>` suffix so two different
  trees never share a tag. `tag.require_clean: true` refuses instead.
