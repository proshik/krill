# krill-cli — build locally, deploy to Krill

`krill-cli` builds a container image **on your machine** and deploys it to an existing Krill
app. It is for when building in CI isn't an option — free build minutes run out — and a
2 vCPU / 2 GB server is not where you want to run `docker build` either.

It deploys apps that already exist; projects, environments and apps are created in the web UI.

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

## Deploy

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
For plain remote Deploy use stock REST or MCP. **Reload can deploy** when the service
is missing or wants zero tasks, including global mode with no eligible node. This
CLI does not report which action ran or its ID. For an exact receipt use REST or MCP at
submission time. Do not attribute another caller's newest deployment to your command.
If Stop fails, check `status` and `deployments`: cancellation or scale-down may
already have happened. Stopping a global service removes it. Fixed ingress only
supports a special REST Deploy for the selected image, not these CLI actions.

Every command takes `-c/--context NAME` (which stored login to use) and `--json`. With `--json`,
the read commands (`whoami`, `apps`, `status`, `config`, `domains`, `logs`, `deployments`,
`deployment`, `env`, `backups`), `deployment ID --watch`, `rebuild` and `backups run` print only
the server's answer on stdout, as JSON, and messages go to stderr. `deploy`, `stop`, `reload`
and `env set|rm` print progress or a confirmation line whatever `--json` says — read their exit
code. An `APP` argument is a numeric id or a `project/environment/app` path and defaults to
`krill.yaml`'s `app`.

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

| Command | What it shows or does |
|---------|-----------------------|
| `whoami` | Organization, token level, the owner's live role, `can write`, and which installation answered — `instance` URL and version. App ids repeat across installations: check this before a write when you have several contexts. |
| `status [APP]` | Status, replicas, node, image, domains, last deployment, and when Swarm answers: the newest tasks (state, node, exit code, error — what `docker service ps` shows), tasks that ended since the last deploy, container health and memory/CPU. While the last deployment runs, it says whether it is applied and Swarm is still converging. |
| `config [APP]` | Saved settings without secrets — source, resources, placement, healthcheck timing, ports, volumes, domains, links — and `pending`: sections saved but not applied yet. |
| `domains [APP]` | Per domain: what DNS resolves it to, whether that is Krill's gateway, and the certificate the gateway serves (trusted, days left, or Traefik's default one: none issued yet). |
| `logs [APP]` | The runtime log, newest lines across all tasks. `--tail`, `--level`, a window `--since`/`--until` (RFC3339 or `10m`), `--contains TEXT` (ignores case). `--wait-for TEXT --timeout 90s` waits on the server for a **new** line instead (at most 2 minutes; not combinable with the window, `--contains` or `--level`). |
| `deployment ID [--watch]` | One deployment and its build log tail; `--watch` waits until it ends. |
| `backups [--app APP \| --env PROJECT/ENV]` | Configured backups: schedule, retention, running, last run, its status and error, last success. |
| `backups run KIND ID [--wait] [--timeout 30m]` | Start a configured backup now (write level). It applies the backup's retention. `--wait` follows **this** run to its result; with `--json` it prints `{"started", "result"}` — `result` is the entry whose `last_run_at` equals `started_at`, `null` when the wait ended without it (the last entry seen is then under `last_seen`, never as `result`). A stored copy whose old copies could not be pruned is still `ok`, with the warning in `last_error`. |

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
key. Use `env batch` for a conditional edit, even for one key. Only the panel
can change classification; new CLI keys are secret.

### Exit codes

| Code | Meaning |
|------|---------|
| `0` | ok; for `logs --wait-for`, the line was seen; for `backups run --wait`, this run succeeded |
| `1` | the deployment failed; `backups run --wait`: this run failed or recorded nothing; also an unexpected error |
| `2` | configuration or arguments — a bad flag, a missing or ill-formed app, a contradictory filter, or a Krill too old for the command. Nothing was attempted |
| `3` | runtime draft conflict, another deploy was in flight (`--no-wait-for-lock`), or a backup of that one is already running |
| `4` | stopped waiting and the outcome is unknown: a watch timed out (or lost the server); `logs --wait-for` did not see the line (timeout, the log ended, or a broken live read — no proof it never came); `backups run --wait` timed out or a later run overwrote the result |
| `5` | deployed but not running |
| `6` | authentication — the token was rejected or lacks the level |

## Notes

- **Checks run before the build.** The token's level, the app's existence and source type, and
  whether `image.repository` matches what Krill pulls are verified first — a repository
  mismatch would otherwise produce a green deploy of the *old* image.
- **`krill-cli` and MCP complement each other.** Provisioning, Link status, app egress and
  instance Link configuration have no CLI command. Use REST or MCP on stock Krill.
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
