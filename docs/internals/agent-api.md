# Agent API (MCP + REST)

The agent-facing API: operations, token auth, the MCP session binding, and provisioning.
For current coverage across the panel, REST, MCP and `krill-cli`, see the [executable action matrix](agent-api-coverage.md#updating-the-contract).

`internal/api` owns the agent operations, not the route list. For example, the app's Advanced
form and `PUT /api/v1/apps/{ref}/resources` / `krill_set_resources` / `krill-cli set-resources APP`
share resource validation and saving. The panel uses a cookie and org admin/owner, while the
agent clients require a live operator and config revision. Both save a draft without deploying.
Update the matrix in the same change as the action. Its tests compare actual registrations and
probe handlers; they do not make these distinct access policies interchangeable.

`TestAgentSurface` exercises stock, fixed and return-only with the API on and off. Stock off
means **not calling SetAPI**, as in `cmd/krill`; the config flag alone only suppresses MCP if
an authenticator was injected anyway. Fixed off takes a nil service, return-only off a 404
handler. The app suffix check includes `apiVerbs` and probes method combinations, because chi
itself sees only the wildcard. A special branch bypassing that dictionary needs its own probe.
`TestCommandCoverage` includes aliases and runnable parent commands. `TestKrillCLISurface`
checks the built binary against real handlers and a disposable database. These are local
contract tests, not live acceptance. The dated sections below describe successive additions.

## Registration and topic contracts

`Server.Router` mounts stock `api_routes_*.go` groups inside `RequireAPIToken`.
`SetAPI` wires the typed `dataServices` and `diagnostics` groups before building MCP.
The installed router and return-only router have separate mounts. `mountIngressCommands`
and the app dispatcher serve more than one mode: do not move their policy into a stock group.
`mcpsrv.stockTools` composes service groups with state backup and update bindings for
both registration and `ToolNames`. Restricted constructors filter `serviceTools` by
explicit name; fixed SetEnv keeps its draft-only description. Cobra builds a fresh tree
from `commands_*.go`; it uses HTTP, not server code. See [development](../development.md#parallel-api-work).

- [Workspace and access](agent-api/workspace.md)
- [App sources and releases](agent-api/apps.md)
- [Provisioning](agent-api/provision.md)
- [Application domains](agent-api/domains.md)
- [Databases, buckets and bindings](agent-api/data.md)
- [Tenant and instance backups](agent-api/backups.md)
- [Instance operations](agent-api/operations.md)
- [Monitoring and telemetry](agent-api/monitoring.md)
- [Link and ingress](agent-api/link.md)

## Application references (KRL-106)

All app arguments, including provisioning on an existing app and the backup
filter, use `parseAppRef`: a decimal int64 ID or three exact, nonempty UTF-8
names (no NUL). Do not trim names, clean paths or search `ListApps` for the
first match. Check the operation's capability first; for app Link check the
client role and organization grant before lookup, even for reads. `resolveApp`
checks the ID's tenant chain or uses `ApplicationsByExactPath` in one statement
snapshot. No row or another tenant means `not_found`; other database errors
remain internal. Two matches mean `invalid` with a numeric ID hint, never a
choice of target. Locked operations use the same selector with `LockResourceTargets`.
Conditional settings operations release preliminary grant and target locks before
local reservations and gateway acquisition. Check the same ID in the transaction.
After a wait, check expiry before looking up a name again; the original chain
is locked, so the uniqueness recheck need not lock any new namesake.

`SplitAppRef` only recognizes an operation after a complete reference. A bare
triple always selects status on GET. The method switch and fixed-ingress
allowlist still apply. Chi prefers RawPath: unescape the wildcard only in that
case and reject any change in slash count before trimming trailing slashes.
For a literal `%2F` send `%252F`; never unescape MCP names or parsed query
values again. `krill-cli` escapes each segment (including `.` and `..`). Older
servers may trim outer whitespace or use a noncanonical escape as the name.
Before requesting a suffix on those paths or filtering backups with outer
whitespace, the CLI checks for `Krill-App-References: exact` on REST `whoami`
without looking up the target. Status checks the returned path. `apps` and
`init` also check names that legacy routers misread as actions on status GET.
For an unsupported path, `apps` recommends the ID and `init` saves it.
Quote the YAML values so line breaks in names cannot fold into spaces.

## Application write bodies (KRL-107)

`internal/api/actions_input.go` decodes the original REST body or MCP `arguments`
with `validRuntimeUnicode` and `exactObject`. Each is one flat object, at most
64 KiB. Only MCP adds a required string `app`; REST takes the reference from the
path. Reject unknown, differently cased, duplicate (even escaped) and null fields,
wrong types, invalid Unicode and trailing JSON with `invalid`. Only Deploy,
Rebuild, Reload and Stop accept a zero-byte REST body instead of `{}`.

| POST suffix | Fields besides the target |
|---|---|
| `env` | `key` and an explicit single-line string `value` (including `""`; `remove:false` is optional with it), or `key` and `remove:true` without `value`. Draft only. |
| `deploy` | Optional string `tag`; empty or absent keeps the stock source. Fixed requires a different preloaded local tag, REST only. |
| `rebuild`, `reload`, `stop` | None. |
| `apply-settings` | Required integer `expected_latest_deployment_id` ≥ 0. |
| `rollback` | Same precondition plus integer `source_deployment_id` > 0. |

Use `readAppWrite` after mode dispatch: check write access before reading, set a
five-second read deadline and require the whole body. `addAppWrite` checks the
carrying request's identity before decoding. Use `srv.AddTool` with a discovery
schema, not the SDK's typed wrapper: it normalizes duplicates, can round int64
IDs through float64 and can expose arguments in diagnostics. Keep `requestScoped`
for Apply and Rollback only; Stop must finish cancellation and scaling even if
the POST disconnects. Pass only public errors or sanitized backend failures to
the adapters. Service methods retain their own write gate and direct Go callers
keep their existing semantics.

The SDK (go-sdk v1.8.0) can dispatch a valid prefix even if more JSON follows it.
`rpcPostBody` checks the entire MCP POST on the first read, after the SDK's header
and session checks but before its decoder receives any bytes. `json.Valid` requires
one JSON value (including a legacy batch) without re-encoding it. The whole POST
uses the SDK's 4 MiB limit, not the 64 KiB app argument limit. The five-second
read deadline ends before dispatch, so it does not limit waits or SSE. The SDK
still handles protocol versions, empty bodies, read failures and size errors;
`safeRPCWriter` redacts malformed frames and SDK parameter failures.

## Agent API — MCP + REST

*(2026-08-13)*

`internal/api` owns tenancy and level gates. REST (`/api/v1`) and streamable HTTP MCP
(`/mcp`) adapt those operations. The SDK's `DisableLocalhostProtection` avoids rejecting a
same-host reverse proxy forwarding a domain to loopback; the bearer remains mandatory.
App references are numeric IDs or `project/environment/app`; cross-org is **404, never 403**.
The agent surface does not expose container exec or terminal sessions.

**Auth:** org-scoped bearer tokens in `api_tokens` (**migration 000040**) — `krill_pat_<32B base64url>`, stored as SHA-256 + an 8-char lookup prefix (index NOT unique; candidates are compared constant-time), plaintext shown **once** via the `krill_flash_token` one-shot cookie and unrecoverable. `Identity.CanWrite()` = token `level` ∩ the owner's **live** role (`>= RoleAdmin`), re-resolved by `Authenticator.Authenticate` on every request — an actual role change revokes elevated and membership-scoped PATs; removing membership revokes all its org PATs. Ordinary read PATs survive role changes and use the current role. `RequireAPIToken` (`internal/server/api_middleware.go`) accepts the token **only** from `Authorization: Bearer` (never `?token=` — query strings land in proxy logs/history), rate-limits **60 req/min per token** (429 + `Retry-After`), and stashes the Identity via `api.WithIdentity` — which is why the identity ctx key lives in `internal/api` (`internal/mcpsrv` must not import `internal/server`; that would cycle). Both surfaces are registered BEFORE the `RequireAuth` group and exempted from `csrfGuard` (an MCP client sends no `Origin`); the ONE `mcpsrv` handler instance is mounted at both `/mcp` and `/mcp/*` (it owns the `Mcp-Session-Id` session table — two instances would lose sessions).

**An MCP tool must NOT read the Identity from its handler's `ctx` (2026-09-23):** in a stateful go-sdk session every handler runs on the context of the request that opened the session (`initialize`), so `ctx` kept the first request's identity (and request id) for the session's whole life — a demotion never reached an open session, and another valid token presented with a leaked `Mcp-Session-Id` ran as the session's owner. `mcpsrv.Handler` now lifts each request's Identity into an SDK `auth.TokenInfo` (`bindSession`, via `auth.RequireBearerToken` — the SDK's context key is unexported, and it verifies nothing new), tools read it from `req.Extra.TokenInfo` (`callerIdentity`), and `TokenInfo.UserID = "token:<id>"` binds the session to the token that opened it, so the SDK refuses any other token with 403 "session user mismatch" (`TestMCPSessionSeesDemotion`/`TestMCPSessionRejectsAnotherToken` in `internal/server`). REST has no sessions, so it never had this. **`KRILL_AGENT_API_ENABLED` (default true) gates BOTH surfaces** — false leaves the authenticator unwired and `/api/v1` 404s too. (It was `KRILL_MCP_ENABLED` until 2026-08-13; renamed because it never gated MCP alone.) Deploys are **async** (`{deployment_id, status}` → poll `krill_deployment_status`); logs are bounded (runtime tail default 200 / max 1000, build-log tail ~8 KB); **`krill_list_env` returns names + source (`literal`/`db-link`) and NEVER values** (everything an agent reads reaches its model provider); `krill_set_env` edits a single `env_text` line (order/comments preserved, duplicate key ⇒ conflict) and does **not** redeploy. Errors are `api.Error{Code,Message}` → HTTP status (REST) / `isError` text (MCP); internal errors never leak `err.Error()` (generic text + `request_id`). Every write logs an INFO audit line with `token_id`/`user_id` (never the token, never an env value); at startup a non-`https` public URL with the API enabled logs a warn. UI: Settings → **API tokens** (`/orgs/{id}/api-tokens`; create is admin-gated, list/revoke only need membership and only ever touch the caller's own tokens).

**Provisioning (2026-11-21):** four creating operations — `krill_create_database` / `POST /api/v1/environments/{project}/{env}/databases`, `krill_create_app` / `…/apps`, `krill_add_domain` / `POST /api/v1/apps/{app}/domains`, `krill_link_database` / `…/db-links` — for a third token level `provision` (migration 000063 widens `api_tokens_level_check`; `Identity.CanProvision` = provision ∩ live admin; `CanWrite` accepts provision too; the previous release treats a provision token as read-only, never stronger). These provisioning operations do not delete resources. `api.Service` owns the gate (`requireProvision` BEFORE resolving anything, like `requireWrite`) and tenancy (`resolveEnv` by project/environment NAMES, 404 outside the org); the work is `server.apiProvisioner` (wired in `SetAPI`), which reuses the UI's building blocks — `hostshare.CreateApplication/Add/UpdatePaths/SetTLS`, `dbservice.ProvisionLogicalDB` with the row-rollback, `syncAppLabelsCtx`, `linkVarTakenCtx` (ctx variants of the UI helpers) — so an API-created resource matches a UI-created one. Idempotency is by natural key (env+name, app+host, app+var): identical repeat → existing with `created:false` (a domain repeat also re-syncs labels, recovering a failed first sync); different settings → `409`. Create-app is image-only and never deploys; its primary domain defaults to `<name>.<base domain>`, internal. MCP argument structs embed the `api.*Input` REST bodies; `TestProvisionToolSchemasAreFlat` pins that the SDK flattens them. Review hardening (same date): each operation holds an `oplock` on its natural key (`api-provision:<kind>:<scope>:<name>`) from lookup to write, and a db-link to a logical database also waits on that database's key, so concurrent identical requests and a link racing a still-provisioning database are both safe (one process); the database is provisioned and rolled back on a context detached from the request (`provisionTimeout`); create-app writes the app, primary-domain settings and registry in ONE transaction under the host reservation (`hostshare.CreateApplicationConfigured`); the app repeat check includes the tag; `DomainInput.TLS` is `*bool` — on a shared host an omitted value inherits, an explicit different one is 409; a name-or-id reference matching one resource by name and another by id, and an environment path two projects share, are refused as ambiguous; `domains`/`db-links` require a complete app reference and POST, so apps with those names keep their GET status route. **`dbservice.ProvisionLogicalDB` now checks `pg_database`/`pg_roles` first and returns `ErrObjectsExist` without touching anything** — before, a collision with a database Krill did not create (restored by hand from a dump) failed CREATE and the compensating `DROP DATABASE … WITH (FORCE)` deleted it (UI and API alike); psql runs with `-X`. `syncAppLabelsCtx` skips the Swarm write when the labels already match (an unchanged ServiceUpdate resets UpdateStatus, which a converging deploy reads as done). The 000063 down migration maps provision tokens to `read`, not `write`. `KRILL_MCP_SESSION_TIMEOUT` (default `30m`, `0` disables) closes an idle MCP session and frees its goroutine: a session ends explicitly only on `DELETE /mcp`, which a crashed agent or a finished CI job never sends. Agent-side runbooks live in [`skills/krill-deploy/SKILL.md`](../../skills/krill-deploy/SKILL.md). See the matrix for separate live acceptance. See `docs/superpowers/specs/2026-08-13-krill-mcp-agent-api-design.md` / `docs/superpowers/plans/2026-08-13-krill-mcp-agent-api.md`.

**Diagnostics (2026-11-26):** four more operations and new parameters, because agents kept falling back to ssh for what the API did not show (task state and health, logs over a window with grep, waiting for a log line, settings and the `backups` table via `psql`, DNS and certificates via `dig`/`openssl`) and polled deployments every few seconds. Read: `krill_app_config` / `GET /api/v1/apps/{app}/config`, `krill_list_backups` / `GET /api/v1/backups?app=|environment=`, `krill_domain_status` / `GET /api/v1/apps/{app}/domain-status`; write: `krill_backup_now` / `POST /api/v1/backups/{kind}/{id}/run`. These brought the API to twenty operations before the Link additions. Each optional dependency the service cannot import is wired in `Server.SetAPI` like the `Provisioner`: `SetInstanceURL(s.baseURL)`, `SetStopping(s.streams())`, `SetMetricsInterval`, `SetResourceDefaults`, `SetBackups(apiBackups)`, `SetGateway(apiGateway)` (`internal/server/api_diagnostics.go`).
- **`krill_whoami.instance`** = `{url, version}`: `Server.baseURL` (`KRILL_PUBLIC_URL`, else the active panel domain, else `KRILL_HOST`), shown as scheme + host + path only (`publicBaseURL`: the public URL may carry a proxy's credentials) and `buildinfo.String()` — app ids repeat across installations, so an agent with several tells them apart by it.
- **`krill_app_status`** adds, all best-effort and `omitempty`: `tasks` (5 newest of `docker.TaskHistory.ServiceTaskHistory`, which also supplies `node` now — one Swarm task read instead of `ServiceTasks`; `TaskRecord` gained `NodeID`/`ContainerID`/`Created`), `failed_since_deploy`/`failed_since` (tasks created since the latest deployment's start that ended `failed`/`rejected`/`complete`; a lower bound, Swarm keeps ~5 tasks per slot), `health` and `usage` from `docker.ContainerProber.ProbeContainer` (one inspect + one `ContainerStatsOneShot` on the task's node through `selectClient`/`RemoteClientProvider`, for every task with desired `running` and a container — a task still `starting` behind its healthcheck included — in parallel under 3 s). **Probe output is never returned** (a probe can echo an env value). `node` is the first task both meant to run and running, by hostname or by node id when the name did not resolve. `usage.cpu_pct` comes from the sampler's `metric_samples` only when it can only be that container's (`attributeCPU`; no other task of the service on the node meant to run or still live — a start-first predecessor with desired shutdown counts — and no worker sharing the sampler key `control-plane`): rows are keyed by node + service and timed at insert, so only a task alone on its node, with a sample more than two sampler intervals after it was created and after every other task of the service there last changed; the samples are read before the task history, so a replacement that produced a sample is in the snapshot. Residual (no container id in `metric_samples` without a migration): a sampler tick delayed by more than that margin could still attribute a predecessor's sample; the sampler names the local node `control-plane` and a worker by `cluster_nodes.name` (matched on `swarm_node_id`). A live CPU% would need two samples (~2 s).
- **`krill_app_logs`** takes `since`/`until` (RFC3339 or a duration ago), `contains` (case-insensitive) and `wait_for` + `timeout` (default 60, max 120 s). **Swarm task logs have no `until`** (the pinned client drops it): `since` goes to Docker (`docker.WindowedLogs.ServiceLogsWindow`, `LogWindow`, `TailAll`; `inWindow` skips tasks that ended before `since` or were created after `until`), the end is applied to the lines in `logWindow.holds`; with `until` the read is from `since` with no tail, otherwise Docker's per-task tail bounds it (`containsScanLines` = 10 000 per task with `contains`). Every window read stays per task and bounded by `logparse.ReadWithin`/`BacklogTimeout` and `maxWindowScanLines` (50 000, `stopReader` ends the stream), kept to the newest `tail` lines, and a cut read ends with the existing incomplete notice. `wait_for` (`waitForLog`, at most `maxLogWaits` = 8 at once across all callers, more → 503) **watches new lines only** (narrowed 2026-11-26 after two review rounds kept finding gaps in the history-then-follow design: memory of a held window, the gap while the follow opens, history/live overlap, cross-task context order). It opens the follow stream (`LogWindow{Follow, Tail: 0, NoDetails}`, no time bound: Docker sends what is written from then on, so a worker whose clock lags the control plane cannot hide a line behind a timestamp cut) and reads until a match (plus up to 10 lines within 1 s), the timeout, the caller going away, the stream ending (`ended`) or breaking (`error`, `incomplete`) or Krill shutting down → `{found, stopped_by, match, lines, following_since, incomplete}`; `following_since` is when the follow call returned (Docker answers before each task's reader is attached and never says when, so the first moments after it may not be covered either; the runbook's closing `contains` read is what covers them). `since` is refused with it (as `contains`, `until`, `level`): earlier lines are an ordinary read's job, and the runbook closes the gap with a `contains` read before the wait and again after a timeout. Memory per wait: the 64-entry live queue and the context ring (exactly `tail` ≤ `maxWaitContext` = 200 entries, a real ring), each line already cut to 16 KB with its timestamp cloned (`keptLine`: a substring would keep the whole raw line, up to 1 MiB, alive), plus the 1 MiB scanner buffer — about 5 MiB at most, 40 MiB for all eight. API reads parse with `logparse.ParseTimestamped` (timestamp only: with `NoDetails` there is no details prefix to strip, and a message starting with `com.docker.swarm.task.id=` keeps it). `inWindow` skips a task only when it is clear of the window by `windowSkew` (1 min): task times are the manager's, log timestamps the worker's. Lines are matched (`contains`, `wait_for`) on the whole message; only the returned copy is cut at 16 KB (`truncMessage`), and the live reader parses, matches and cuts before queueing, so its queue holds small lines. API reads ask for no docker log details (`LogWindow.NoDetails`): Docker prefixes them per frame, so a line joined from two frames could carry a second prefix — a logging driver's env attributes — that the parser does not strip. Without task ids, a `contains` read is reported incomplete once `containsScanLines` lines were scanned (some task may have been capped). `until` still goes to the engine, only to skip tasks created after it. Without `wait_for` the answer is still the array. **Known limitation (round 3 of the code review, deferred by the owner to a separate task with the pre-existing findings):** `json-file` splits a line over 16 KB into several records, each with its own timestamp; `NewLogReader` (follow) and `copyTaskLog` (per task) demultiplex and concatenate the frames, and the parser strips only the first timestamp — so a `contains`/`wait_for` substring spanning two pieces is missed, the later pieces' timestamps stay inside the message, and within one task an unterminated stdout piece can absorb a following stderr record, which a window with `until` then admits under the earlier piece's timestamp. The fix is to decode frames (stream, timestamp) before joining, on the API path, keeping the UI's reader as it is.
- **`krill_deployment_status` `wait`** (`DeploymentStatusWait`, max 120 s, clamped): tenancy first, then `GetDeploymentStatus` (status only — the log can be 256 KB) once a second. `settling` = `Deployer.Settling(id)` (the background settle map): applied, Swarm still converging, still `running`. Polls (every 500 ms) run to the deadline, then the status is read once more and the final row read within `waitReadGrace` (250 ms) past it (`boundedRead`, also ended by the caller and by shutdown); a waiting call is tied to Krill's shutdown from its first lookup on (`withStopping`, both waits); failing the row, the status the wait saw is answered. A failed poll is retried; a deployment that disappears (its app deleted) is `not_found`. **Both waits end on Krill's shutdown**, not only on the request: an MCP tool runs on the session's context, which neither a shutdown nor a disconnected POST cancels, so the service watches the `StopStreams` context (`waitContext`) and MCP passes the carrying request's `Done` through `TokenInfo.Extra` (`extraRequestDone`, `requestScoped`). One waiting call is one request of the 60/min budget.
- **`krill_app_config`** (`api.AppConfig`): source (git URL as scheme + host + path only, an scp-style address as host:path, nothing at all when unparseable — `displayRepoURL`: userinfo, query and fragment can each carry a token; branch/Dockerfile as the builder resolves them; build args and secrets by name only), resources (limits with their source, explicit / instance default / none — an instance default the deployer cannot parse counts as none, and an app's own value that parses to zero falls back to the default, both as the deploy does; Krill has no reservations), placement (worker names), healthcheck timing **without the command**, ports, volumes, domains with protection kinds (never users/hashes/lists), links, and `pending` from `Deployer.PendingChanges` (the "Apply settings" comparison; `known:false` without a recorded fingerprint or with a deploy in flight). Never env values, the command or predeploy command, webhook secret, metrics token or credentials.
- **Backups:** `ListOrgDatabaseBackups`/`ListOrgVolumeBackups`/`ListOrgBucketBackups` + `ListLatestOkBackupRuns` (no migration). `running` comes from the services' new `Running(id)` over their `inFlight` maps; `last_success_at` is the row's own `last_run_at` when the last run succeeded (stable while the notifier journals that run), else the latest `ok` row of `backup_runs` (30 days); `last_error` is `backupErrorSummary`: a Krill-written category (credentials refused, destination unreachable, ran out of time, …), never the stored text — a regex mask was not enough (SDK errors echo access-key ids, quoted values, bearer tokens). `running` is sampled before the rows are read (`ListOrgBackupIDs`) and after, so a run that ends during the read still reads running instead of pairing `running:false` with the previous result. `last_run_at` and `started_at` are rendered to the microsecond (`formatMicro`), PostgreSQL's precision: the run's result is the entry whose `last_run_at` **equals** its `started_at`. `BackupNow`: `requireWrite` before any lookup, chain to the org (404), `apiBackups.Start` → the same `StartBackup`/`StartVolumeBackup` calls and timeouts as "Back up now"; busy → 409; answer carries `started_at` (the exact time `Start` was given, truncated to the microsecond), and the run's result is the entry whose `last_run_at` equals it once `running` is false — a later one is another run's (which overwrote the row) and leaves this run's outcome unknown. A manual run applies the configured retention like a scheduled one. Known gap (pre-existing): a successful upload whose retention pass exhausts the run deadline writes its `ok` on the expired context, so the run reads as having recorded nothing. On the way: a database or volume backup whose run deadline expired could not record its failure (the write used the expired context, leaving the previous `ok`); `fail` now writes on `context.WithoutCancel` bounded by `resultWriteTimeout` (10 s) and logs a failed write, in all three services (bucket backups had the detached write without the bound), so a stalled database cannot hold the run's claim.
- **`krill_domain_status`** (`internal/api/domains.go`): for each stored host of the app, `net.DefaultResolver` (3 s), `points_at_gateway` against `apiGateway.Addresses` (`apiGateway.Locate`, its own 3 s inside the budget so a slow Swarm leaves the DNS and TLS checks time, and inside it the advertised host's resolution and the placement lookup side by side: resolved `KRILL_ADVERTISE_ADDR` + the Swarm addresses of the nodes running a `krill-traefik` task — host-mode ports answer only there, not on every manager; absent when unknown, `gateway_known` false). The handshake goes to the node the gateway task runs on when known, else `KRILL_ADVERTISE_ADDR`, else loopback. DNS lookup errors are Krill's wording too (`lookupError`: the resolver's address stays out). **The addresses are never listed, and a failed handshake's error is Krill's own wording, without the dialed host or address or a resolver's** (`handshakeError`): node addresses are operator data (`RequireInstanceAdmin` territory), not an organization's, and for every `tls` domain — a non-exposed one too, it can carry an HTTPS redirect router — a handshake with `apiGateway.DialAddr()` (`KRILL_ADVERTISE_ADDR`, else `127.0.0.1`):443 with SNI = host, `InsecureSkipVerify` to see what is served, then `x509.Verify` against the system roots: issuer, validity, `days_left`, `trusted`, `default_cert` (`TRAEFIK DEFAULT CERT`). The only connection ever made goes to the configured gateway address, never to an address from DNS, so `netguard` is not involved. 4 in parallel, 15 s overall.
- **Routes:** `config` and `domain-status`, like all app actions, are recognized only after a well-formed reference (a numeric id or three segments), so an existing app named `config` keeps `GET …/proj/env/config`. See `docs/superpowers/specs/2026-11-26-agent-api-harness-gaps.md` (local).
- **krill-cli parity (2026-11-26):** the CLI (`internal/krillcli`) supports these diagnostics — `whoami`, `status` (tasks, health, usage; one extra deployment read for `settling` while the last deploy runs), `config`, `domains`, `logs --since/--until/--contains/--wait-for`, `backups [run --wait]` — and waits on deployments with `?wait=` (`deployflow.await`: 120 s per request — the log is saved only when a deployment ends, so a shorter window shows nothing sooner; long calls run on `client.long`, which has no 30 s `Client.Timeout`, bounded by wait + 30 s; the watch's requests and pauses run on a context ending at `--timeout` + 5 s, and a proxy's 502/504 is lost contact, exit 4; after a 504 on a held request the watch polls without `?wait=`). **An older server is detected, never guessed at:** an answer to `?wait=` back in under half the asked wait while `running` gets the old poll pause before the next request (an old server ignores the parameter and would otherwise be asked again at once, past 60/min); `config`/`domain-status` are sent only for well-formed refs, so a 400 "`<ref>/config` is neither a numeric id nor…" can only mean an older server (`client.refShaped`); a plain-text router 404 on `/backups` means an older server only once `whoami` works — otherwise the agent API is off (`client.routeMissing`); `--wait-for` is preceded by the same `whoami` probe (an older server's ordinary read can fail with a 500 before any shape shows) and an array answer is still an older server; the `/backups` probe returns whoami's own error unless it is the router 404 too, and a whoami that reports an instance means the route is blocked in between, not an old server; `--since/--until/--contains`, which an older server silently ignores, are preceded by a `whoami` probe (`instance.version` came in the same release). Each gives `client.OldServerError` → exit 2. `TestKrillCLIClientAgainstTheServer` (`internal/server`) drives the client against the real current handlers; the drift test now also compares nested objects.

## Stock application lifecycle (KRL-110)

`Service.Deploy`, `Reload` and `Stop` call the same [Go operations](deploy.md#app-lifecycle-controls)
as the panel, after `requireWrite` and `resolveApp`. The cookie path still requires
an admin or owner and checks each URL parent. It neither constructs an API identity
nor calls REST. Only the API validates a bare image tag with `webhook.ValidTag`;
it never edits the repository. Rebuild refuses images even though the panel's
unadvertised image Rebuild POST re-pulls.

Reload returns `restart/ok` without an ID or `deploy/running` with the accepted
ID. The latter follows ordinary admission, including on global zero desired.
In-flight maps to `conflict` (409), org cap, queue full and shutdown to
`unavailable` (503, `Retry-After: 30`). MCP prefixes tool errors with those codes.
A failed state read, restart or Stop stays an internal error, not a queue refusal.
Stop records the token owner and token ID on cancellation. Log failed stage,
scale result and cancelled IDs before `AppWriteError` redacts the cause. An error
can follow successful scale; check both live status and deployment history.

[Fixed ingress](#agent-api-in-installed-fixed-ingress-krl-052) dispatches its
selected-image REST Deploy before stock admission. No fixed MCP Deploy or
fixed Reload, Rebuild or Stop. Return-only mounts no app operations.

### CLI submission (KRL-103)

`Client.RemoteDeploy` and `Client.Reload` use `appPath` and send one POST without
local delivery, retry or waiting for admission. `remote-deploy` requires its own
argument, never `session.appRef`'s project fallback. Only an omitted `APP` on
`reload` uses the project default. Reject explicit `reload ""` and empty `--tag`
values on `remote-deploy` before any request (exit 2). This CLI distinction does
not change the stock API's treatment of an empty tag. Keep `Client.Deploy` for the
local `deploy`/`up` flow, which has different preflight and retry rules. `rebuild`
requests a no-cache build, not an ordinary Dockerfile Deploy.

Fixed and stock Deploy share the POST and receipt shape. `requireStock` requires
HTTP 200 and a complete JSON array from `GET /api/v1/backups` (up to 4 MiB,
nonempty kind and positive ID per entry). This stock-only org read needs no
operator permission, target lookup or live DNS probe. It costs one rate-limit
slot and depends on the backups route and store. Reject an unavailable or
unrecognized read before sending. This is not a lock: a switching installation,
stale cache or proxy splitting requests across modes defeats the check. Revisit
it before widening the fixed allowlist.

Read the entire bounded receipt (8 KiB), rejecting duplicates, trailing data,
unknown fields and inconsistent status, action or ID. `ErrSubmissionUnknown`
means exit 4, not a failed deployment. After a POST, only HTTP 503 with the
API code `unavailable` identifies a refusal among 5xx responses. A proxy's
HTML 503 is inconclusive even with `Retry-After`. Never print proxy bodies or locations.
Return the typed receipt in JSON; use `deployment ID --watch` separately for
that exact attempt, including background settling. See the [CLI guide](../guides/krill-cli.md#deploy-a-saved-source).

## Conditional application settings (KRL-108)

`readSettings` checks the section capability before reading a PUT with
`readAppWrite`. The service checks again before decoding the original REST
body or MCP arguments (64 KiB). `conditionalSettings` covers the six writes
and the placement read; it never falls back to an unlocked store.

1. In a short `WithConfigTx`, lock the live token, user and membership, then
   the unique project/environment/app chain. Keep only the ID across fences.
2. Try `AppPlacement` for volumes and placement writes, `EnvReservationLock`
   for batches, or `ContainerPortLock` then `PortReservationLock` for ports.
   Busy means conflict. Only then take the stock gateway writer fence.
3. Repeat grant and target locking in the write transaction. Require the same
   ID. Lock volumes, ports and domains in order by ID. Use `FOR SHARE` except
   for runtime edits, which take `FOR UPDATE` on volumes and ports to guard
   foreign keys. Refuse `via_relay`. Recheck expiry and unique path after waits
   and before committing a write, including after owner discovery.
4. Compare and recompute the revision inside that transaction. Only placement
   includes the sorted eligible node IDs. Reconcile placement labels only
   after commit, still under both fences. Do not enqueue a deploy.

The CLI uses `draftCommand` and `settingsRequest` for unchanged stdin bytes.
It validates a single bounded receipt, including numeric target identity, and
reports only local diagnostics with safe error metadata. Never replay a draft
or print a proxy response or redirect location.

## Application placement (KRL-070)

`GET` and `PUT /api/v1/apps/{app}/placement`, `krill_app_placement` and
`krill_set_placement`, `krill-cli placement APP` and `set-placement APP` require
an `operator` token for this organization, including previously issued tokens.
Check both live org admin/owner and instance admin before lookup on every call,
including an open MCP session. Foreign targets are 404 after the gate. No new
rights for `read`, `write` or `provision`: `config` remains an org read. Neither
operation is on the fixed-ingress allowlist. The panel retains cookie auth and
org admin/owner access even when the Agent API is disabled. Shared placement
code in `internal/api` saves before reconciling node labels; those can change
scheduling immediately without enqueueing a deploy.

Use the [placement request and recovery procedure](../guides/agent-api.md#change-application-placement).
The placement revision covers `runtimeRevision` and sorted ready/active Swarm IDs.
It is not a deployment ID, `config.revision` or a fingerprint of actual labels.
`Service.AppPlacement` and `Service.SavePlacement` use the original arguments,
`exactObject`, `validRuntimeUnicode`, the gateway fence and `WithConfigTx`.
Lock the live grant, resolve and lock a unique tenant chain, fence existing
children and reject `via_relay`. Repeat name and expiry checks after waiting.
The API never filters a requested selection down to a subset. The form can
filter stale checkboxes with a warning, but never save empty pin/global.
See [label ordering](cluster.md#application-placement) and
[deployment interaction](deploy.md#placement-changes).

## Application resource drafts (KRL-069)

`config` stays an organization-scoped `read` but now refuses ambiguous paths
rather than returning another app's revision. Unique lookups use
`ApplicationsByExactPath` to resolve names in one statement snapshot, including
when projects are renamed concurrently. `PUT /api/v1/apps/{app}/resources`,
`krill_set_resources` and `krill-cli set-resources APP` require an `operator`
token in that organization, including tokens already issued. Neither `write`
nor `provision` gains this permission. Both live org admin/owner and instance
admin are required even in an open MCP session. No change to the fixed-ingress
allowlist. The panel keeps cookie authentication and org admin/owner RBAC,
independent of the Agent API switch.

`Service.SaveResources` takes the [runtime draft](#runtime-drafts-krl-060)
precondition and returns the same `{id,revision}` receipt. Both adapters pass
original JSON to `exactObject` after `validRuntimeUnicode`. Check access before
reading a REST body and again in the service. Hold the stock gateway writer lock
through commit. Inside `WithConfigTx`, lock the grant before resolving the app
and check expiry again after lock waits. `LockResourceTargets` joins and locks
the tenant chain, returning up to two matches to detect ambiguous names. After
locking existing ports, volumes and domains, check the path again in a fresh
statement snapshot: a different project may have taken that name while waiting.
Compare `runtimeRevision` and take all omitted fields from the locked row. Reject
`via_relay` and use the [same save as the form](deploy.md#advanced-container-settings).
No change to the single-key env exception or the separate Apply precondition.

## Runtime drafts (KRL-060)

| PUT under `/api/v1/apps/{app}` | MCP | CLI (JSON stdin) | Minimum |
|---|---|---|---|
| `/volumes` | `krill_set_volume` | `set-volume APP` | operator |
| `/ports` | `krill_set_port` | `set-port APP` | operator |
| `/healthcheck` | `krill_set_healthcheck` | `set-healthcheck APP` | operator |
| `/env-batch` | `krill_batch_env` | `env batch APP` | write |

See [request fields](../guides/agent-api.md#save-runtime-settings). Each returns
`{id,revision}` for a saved draft only. Never enqueue or mutate Docker. Setting
an owner without explicit placement requires a successful Swarm membership read.
The server checks the current bearer before reading REST bodies (5 s deadline), then
`Service.SaveRuntime` checks capability, unique app resolution and organization.
Even an operator can change only apps in the token's organization. The transaction
rechecks and locks the token, membership and user, checking expiry after lock waits.
The installed ingress allowlist is unchanged, including the old single-key draft
operation. Stock uses the gateway writer fence from `SetDomainWriteLock` through
commit, and rejects a domain already marked `via_relay` (423). Before entering
that fence, writes try the process-local placement, port or per-app env lock
as applicable (busy → 409). The same reservations cover panel port/DB/metrics
writers and creation of DB/bucket links. Only host ports need a global lock;
metrics take the app's container-port lock so waiting for a label update never
blocks another app's ports. The provisioner re-reads the app under
the env lock: merely fencing FK inserts would let an earlier name check go stale.

The ordinary `config` read adds volume `owner` when set and a runtime `revision`.
`Deployer.WithConfigTx` uses the existing store pool; reads without it have no
revision and conditional writes fail closed. App row, ports, volumes and revision
share a repeatable-read snapshot. The revision hashes row IDs, PostgreSQL `xmin`
versions and the app update time, not secret values. It is **not** a sequence,
a deployment ID or a revision of domains, links or `pending`. A status write can
invalidate it. A write locks the app (also fencing child FK inserts), then the
existing volumes and ports before comparing. The returned revision is computed
inside the transaction. `409 conflict` means re-inspect, not auto-retry.
[Advanced and Variables](ui.md#conditional-application-forms-krl-109) use the
same precondition in both directions. A panel save, including classification
alone, invalidates a previous API read; stale MCP writes return `conflict:`.

Both transports use `decodeRuntime` on the original JSON, including nested env
edits. Unknown, case-variant, repeated and null fields are invalid. Do not use
SDK validation errors or log driver diagnostics that could quote an input.
`safeRPCWriter` strips SDK parameter-decoding diagnostics before they reach
clients, including failures before tool dispatch. When upgrading the SDK, check
that each write still carries a complete JSON response or SSE frame (a legacy
batch with `subscriptions/listen` forces SSE). Reject unpaired UTF-16 escapes
before Go can replace them silently. Batch values must survive the
`envtext` parser unchanged; reject leading and trailing whitespace.
`runAgentTool` uses request-scoped identity, not the session opener. CLI sends
the stdin document to REST and does not print raw response errors. The batch
preserves comments, order and classification through the same line editing and
`envtext.PublicKeys` as the single-key path. Both reserve the app's env names
and reject setting linked or active metrics names. Neither grants classification
or link editing. `saveSingleEnv` rereads the row under `FOR UPDATE` and rechecks
the request's live bearer grant. It has no revision: the last explicit edit of
the same key wins. Fixed ingress wires `PoolConfigTx` directly for this edit and
the panel, not for conditional API writes. Never rely on fixed `config.revision`
or fall back to writing the earlier, unlocked text.

## Existing app domains (KRL-059)

| REST under `/api/v1/apps/{app}` | MCP | krill-cli | Level |
|---|---|---|---|
| `GET /domain-settings?host=HOST` | `krill_domain_settings` | `domain-settings APP HOST` | read |
| `PUT /domain-settings` | `krill_set_domain` | `set-domain APP HOST SETTING true\|false --expected-revision REV` | write |

Use the exact `host` spelling from app config, including case. The selector is
one existing host on the resolved app, never a wildcard or implicit primary. A missing or foreign app or domain is 404. An ambiguous app path is
400; use the app ID after identifying the intended app. The GET returns the saved
`ConfigDomain` as `saved` (protection kinds only), `primary_host`, `host_apps`
(number of apps on this host) and an opaque `revision`. Send the following
flat JSON object on PUT; MCP takes the same fields plus `app` on writes,
and just `app` and `host` on reads. Writes reject additional, duplicate and
null fields; the maximum write body (MCP arguments) is 4096 bytes.

```json
{"host":"old.example.test","setting":"redirect_to_primary","value":true,"expected_revision":"<revision from the read>"}
```

- `host_tls` sets `tls` for **all** apps sharing the host.
- `exposed` changes only exposure. Existing paths and protection survive.
- `redirect_to_primary` redirects the **entire** host even when not exposed.
  It cannot be enabled on a shared host or the primary.
- `primary` accepts only `true`: select the new primary, moving existing
  redirects with it. A shared or redirecting target is refused.

The REST handler checks write access before reading the PUT body and bounds
that read to five seconds. The write returns the saved snapshot after the
decision. `changed` reports only a database change. With the current revision,
an already satisfied request returns `changed:false` and the same revision,
but still reconciles labels. A stale revision, including replay after a successful
change, is `409 conflict` before sync; read again and compare, never automatically renew the
precondition. Sharing and reservation conflicts are also 409. Neither operation
is on the installed ingress allowlist. The stock service fences writes against
an ingress transition; if it cannot establish ownership it refuses the write.

`label_sync` is `not_requested`, `requested` (sync completed without error,
possibly no deployed service), or `failed` (saved, but one or more apps could
not be synced). **HTTP 200 / CLI exit 0 is about saved state**; inspect this
field. `route` is always `unverified`. Check DNS and the certificate separately
with `krill_domain_status`, then test the actual route and any redirect Location.
After `failed`, the old public route may still be active. Confirm intent and
scope against a fresh read before retrying the same value with the current
revision. Check every app on the host for `host_tls`. See [domain locking](networking.md#conditional-domain-settings)
and the [recovery runbook](../../skills/krill-deploy/SKILL.md#change-an-existing-app-domain).

For a settings GET, `krill-cli` recognizes the old router's invalid app reference
response via `refShaped`. On a plain router 404 for either command it probes
`whoami`: if that works, check fixed ingress, server version or proxy routing,
not whether the entire API is disabled. A JSON 404 remains a missing resource.

## Apply settings and rollback (KRL-058)

`POST /api/v1/apps/{app}/apply-settings` / `krill_apply_settings` and
`POST /api/v1/apps/{app}/rollback` / `krill_rollback` are app writes. They share
`requireWrite` and `resolveApp`; rollback also checks that the selected
`source_deployment_id` belongs to that app. A missing or foreign target is
`404`, including a deployment of another app in the same organization.
Neither operation is allowed while installed Link ingress owns the gateway.

Both require `expected_latest_deployment_id`: the first ID from deployment
history (ordered by descending ID, including failed attempts), or `0` when
history is empty. Retrying the same request cannot queue another rollout once
an attempt was recorded, even if it failed or Krill restarted. The precondition
is checked before preparation and again under the deployer's admission lock.
A stale request gets `409 deployment_head_changed`: inspect history; do not
refresh the precondition automatically. CLI uses `apply-settings APP` or
`rollback APP DEPLOYMENT_ID` with `--expected-latest-deployment-id ID`.

The response is `{deployment_id,status}` with `status: "running"` on admission;
rollback adds `source_deployment_id` and `scope`, not snapshot values.
History includes `rollback_eligible: true` for confirmed snapshots; admission
still checks key availability, image and compatibility. Follow
with the existing deployment status operation. Apply uses the live pinned
image (no tag resolution or build, but Swarm can pull that digest); rollback
uses the chosen confirmed historical snapshot. See [Deploys](deploy.md) for
what is restored. Apply conflicts have codes `nothing_to_apply`,
`apply_target_moved`, `apply_needs_deploy`, `app_stopped`. `nothing_to_apply`
also covers releases without comparable applied settings. Unavailable or
incompatible rollback snapshots report `release_unavailable` or `release_drift`.
Ordinary queue refusals retain `409 conflict` (app in flight) and
`503 unavailable` with `Retry-After` (org limit, queue full, or shutdown).
If shutdown interrupted submission after a row was created, that attempt still
consumes the precondition; inspect history before initiating a new write.

## Krill Link (KRL-004, stage 1)

`operator` is a fourth token level, not a second token type. It keeps the
organization scope for app and provisioning calls. Only a live org admin or
owner who is also an instance admin can mint it. Both rights are checked on
each bearer request, including each call in an already-open MCP session. Loss of the instance flag removes elevated privileges while the token remains valid. A membership role change revokes the operator PAT outright. Unknown levels never grant write, provision or operator rights. The
previous binary treats `operator` as read-only; migration 000068 keeps old
levels writable in the database. A manual down maps `operator` to `read`.

| MCP tool | REST route (`/api/v1` prefix) | Input | Minimum level |
|---|---|---|---|
| `krill_link_status` | `GET /link` | none | operator |
| `krill_link_set_role` | `PUT /link/role` | `role`, `link_host` (relay only) | operator |
| `krill_link_pairing_code` | `POST /link/pairing-codes` | `peer_name` (relay only) | operator |
| `krill_link_pair` | `POST /link/pair` | `code` (client only) | operator |
| `krill_link_remove_peer` | `POST /link/peers/{name}/remove` | `name` (MCP argument or REST path) | operator |
| `krill_link_unpair` | `POST /link/unpair` | none | operator |
| `krill_link_set_destinations` | `PUT /link/destinations` | `destinations` (complete array of `host:port` strings, relay only) | operator |
| `krill_link_set_org_grants` | `PUT /link/org-grants` | `orgs` (complete array of integer organization IDs, client only) | operator |
| `krill_app_link` | `GET /apps/{app}/link` | `app` (MCP argument or REST path) | read |
| `krill_app_set_egress` | `PUT /apps/{app}/egress` | `app` (argument or path), `destinations` (`host:port` strings) | write |

The operator calls act on the **entire instance**. Remove-peer, unpair and
narrowing an instance list are the first agent API operations that remove
configuration. Removing an absent peer or unpairing an already unpaired
client is a no-op. Changing a role can interrupt active links. Reapplying a relay role still checks
listener prerequisites and hostname reservation, without rewriting healthy,
unchanged settings. A route conflict is reported as `link_host_conflict`.
Status returns the role (`whoami` is unchanged), certificate fingerprints and expiry times,
and failure categories rather than raw diagnostics. It returns no keys,
full certificates, pairing codes or code hashes.

Issuance returns `{code, expires_at}` with the expiry from PostgreSQL. It is
intentionally **not idempotent**: each successful request issues a fresh
one-time credential and the original cannot be recovered. Do not retry
issuance automatically after a timeout or lost response. Pairing refuses an
already-configured client with REST HTTP 409 (`code: "already_paired"`) or an
MCP tool error prefixed `already_paired:`. It neither replaces the pair nor
contacts the relay or validates the submitted code in that case. Successful
instance mutations other than issuance return `{status: "ok"}`.

Both instance list writes replace the whole set (`[]` clears it; `null` or
omission is invalid). One invalid element rejects the whole write. Entries
are normalized and deduplicated; the relay cap of 50 applies to that set.
Reordering or resending the same canonical set is a no-op. The transaction
serializes with UI edits. If the result of a relay COMMIT is unknown, the call
still fails, but the list worker checks the database and delivers any confirmed
change without retrying the write. Check status before deciding what to do next.
The rollback gate applies to
adding organization grants, not to revoking grants or repeating the same
set. A removal affects new egress connections; it does not promise to close
existing streams.

App-level Link requires a client installation and a grant for the token's
organization. Writes check write capability first (403). Missing grants and foreign apps are then 404. Both
route suffixes require a full reference, so an app named `link` or `egress` retains
its status URL. Egress saves use the app's existing selection checks and
rollback gate. Send the complete selection (`[]` to clear). **Confirm before
saving a production selection**: if the app is already attached to Link egress,
changes can affect new connections before any redeploy. Save does not enqueue a
deploy. `pending` compares the saved list with the latest successful deployment
that recorded a Link selection; it does not report whether each route is live.
A separately authorized `krill_deploy` updates attachments as needed.

Ingress is a separate stage (KRL-005).

### Agent API in installed fixed ingress (KRL-052)

With `KRILL_AGENT_API_ENABLED=true`, both transports use the usual bearer
middleware, live membership checks and organization scoping. The MCP session
is still bound to the initializing token and checks its owner's current role
on every request. Before activating ingress, issue an organization token of the
needed access level in **Settings → API tokens** and keep it in the agent's
secret store. Token issuance and revocation in the UI require a verified return
to stock Krill. Use the **F** entries of the [action matrix](agent-api-coverage.md)
for the exact method, path, tool and CLI allowlist. Besides the listed reads, only a
single-key env draft, ingress start replay, confirm and return are available to MCP.
REST also has the special fixed-app Deploy; this is not the stock Deploy workflow.

Saving env changes the draft only; it does not restart the app or rewrite the
route. Fixed-ingress Deploy preserves the running environment; apply the draft
in stock Krill after return. Env reads return names and sources, not values.
Other REST writes are
rejected after bearer authentication with HTTP 423 and code
`ingress_gateway_locked`, before dispatch to a service. Disabled MCP tools
are not advertised; calls to unavailable Krill tools return an `isError`
result prefixed `ingress_gateway_locked:`. The ordinary routes only resume
after the verified return releases gateway ownership. See the
[installed ingress runbook](networking.md#installed-fixed-application-ingress).

## Link ingress diagnostics (KRL-056)

| MCP tool | REST route | krill-cli |
|---|---|---|
| `krill_link_ingress_status` (`{}`) | `GET /api/v1/link/ingress` | `krill-cli link ingress status` |

The same report is available on stock Krill and on the installed fixed-app
runtime when the agent API is enabled. It needs an `operator` bearer token and
its owner's live org-admin (or owner) and instance-admin rights on every call,
including in open MCP sessions. It adds no writes or live probes; bearer auth
continues to record `last_used_at`. REST does not cache the report. A successful
read (including CLI exit 0) does not imply that traffic is admitted.

- `role` selects the relay or client object; `off` has neither. The relay
  lists saved `{host, peer, peer_id}` reservations and `peers` (`name`, `peer_id`,
  including peers without hosts), read together with the role in one database snapshot. `reservations_state: "known"` with `[]` means no
  saved reservations. If that snapshot cannot be read, the entire report is
  `{"role":"unknown"}`. A reservation proves neither a connected peer nor a
  serving route.
- On the client, `domain` is the journal's selection, also shown as the last
  selection after `returned`. `gateway_phase` comes from the journal
  (`prepared`, `armed`, `pending`, `confirmed`, `returning`, `returned`), from
  the stock runtime without a journal (`legacy`), or is `unknown`. An incomplete
  return still holds ownership and reports `returning` **if the API is up**.
  Return stops the fixed runtime before verifying and starting stock Krill;
  a failed verification can leave REST, MCP and the remote CLI unavailable.
  Treat a connection or proxy error as unavailability, not as a phase. On the
  client host use `krill ingress status` and the
  [installed return procedure](networking.md#installed-fixed-application-ingress).
- `confirmation.source` is `none`, `journal`, or `live_link`; only `live_link`
  can be `fresh`. `observed_at`, when present, is the UTC time of the existing
  local Link observation, not the time of this request. An authenticated journal
  can say `confirmed` while live proof is `unknown`.
- `admission` concerns **new ordinary HTTPS streams**. The pair `open` /
  `confirmed` is a fresh local observation, not a guarantee for the next
  request. `closed` reasons are `gateway_not_owned`, `awaiting_confirmation`,
  `trial_expired`, `return_in_progress`, `proof_lost`, `session_disconnected`,
  `not_admitted`, or `draining`. `unknown` reasons include `journal_unavailable`,
  `runtime_unavailable`, `observation_in_progress`, `observation_changed`,
  `drain_pending`, `snapshot_unavailable`, `target_unavailable`,
  `target_unverified`, and `proof_stale`. Do not present them as healthy or
  infer why a specific request failed from them. A planned drain may keep older
  streams alive. Closing the active target invalidates its proof; publishing
  a replacement or restoring the same target requires a new ordinary witness.

The report does not check public DNS, public TLS, or webhook delivery. It
returns no credentials, raw journal or runtime errors. It does not reserve or
switch a gateway, confirm ingress, or extend admission.

## Link ingress lifecycle (KRL-057)

All seven operations require the same live operator as ingress status. These are
instance-wide actions, not permissions granted by an app's Deploy token. Use the
relay and client separately. REST paths below follow `/api/v1/link/ingress/`;
MCP tools have prefix `krill_link_ingress_`, CLI commands `krill-cli link ingress`.
POST bodies and MCP arguments are flat JSON objects (4 KiB maximum); every listed
field is required, with no extras, duplicate keys or case variants. REST checks
operator rights before reading a mutation body and limits that read to five
seconds. This deadline does not apply to MCP streams.

| REST | MCP suffix | Fields | CLI suffix |
|---|---|---|---|
| `POST reserve` | `reserve` | `host`, `peer`, `expected_peer_id` | `reserve HOST PEER --expected-peer-id N` |
| `POST release` | `release` | `host`, `peer`, `expected_peer_id` | `release HOST PEER --expected-peer-id N` |
| `GET operations/{id}` | `operation` | `operation_id` (REST path only) | `operation ID` or `operation current` |
| `POST prepare` | `prepare` | `request_id`, `expected_head` | `prepare --request-id RID --expected-head HEAD` |
| `POST start` | `start` | `operation_id` | `start ID` |
| `POST confirm` | `confirm` | `operation_id` | `confirm ID` |
| `POST return` | `return` | `operation_id`, `attempt` | `return ID --attempt N` |

- Relay: copy the exact positive integer `peer_id` and name from status. The
  response has the canonical `host` and `changed` (false for an existing match
  or already absent release). A reused peer name with a new ID is a conflict.
  **A new reservation has no source IP filter.** Once the other admission
  checks pass, any valid source IP is eligible. Repeating `reserve` for the
  same owner preserves the existing allowlist. There is no IP argument; do
  not release and recreate a restricted reservation to update it. Relay
  writes recheck and lock the token and both roles in the host transaction.
- Client: `operations/current` gives `head` (`none` initially). Supply it to
  prepare with a fresh random 32-digit lowercase hexadecimal `request_id`.
  Repeating the same pair retrieves the retained result without extending
  `expires_at` (10 minutes). A new prepare supersedes the previous ID only if
  its head still matches, no start is unresolved and no trial holds the gateway.
  Use the returned `operation_id` for mutations, never `current`. The client
  chooses neither the host nor any process arguments, paths or endpoints.
- `accepted: true` (HTTP 202) means submitted, not success. A disconnect or
  HTTP 503 can also follow a durable write. Reconnect (initialize a new MCP
  session), read the exact ID and compare `head`. For a lost prepare reply
  compare `request_id` or repeat the same pair. Do not blindly retry mutations.
  HTTP 200 can be a replay. HTTP 400 means invalid arguments, 403 insufficient
  rights, 409 conflict, 404 unknown or evicted ID on the operation route.
- Inspect `prepare`, `start`, `confirm` and `returns[]` separately. A step
  carries `at`, `state` (`submitted`, `running`, `succeeded`, `failed`,
  `interrupted` or `unknown`), optional `reason` and, for return, `attempt`.
  Only a witnessed start with `gateway_task` can be confirmed before `deadline`.
  A confirmation receipt is historical, not a live admission check. The client
  retains the current and 16 preceding operations and up to 16 return attempts
  per operation. A superseded or evicted ID cannot switch the gateway.
  Once released, changing the management port on the same installation keeps
  retained receipts readable; prepare again against the current configuration.
  Confirm and return recheck the live token and roles after preflight, at the
  admission decision. A refusal there does not confirm or start draining.
- Return starts at integer `attempt: 1`. Read the latest attempt before an
  explicit continuation; only the next number can replace a stopped executor
  that can no longer claim its request. Never advance the number automatically.
  `released: true` means the installed hold ended, not that stock readiness,
  direct TLS (`direct_tls`), DNS or delivery succeeded. Check each separately.
  If start stopped before selecting the route, a pending trial expired, the
  confirmed application task cannot be restored, or return was interrupted
  before release, a restarted client offers only
  `operation` and `return` on the existing management listener, if available.
  The watchdog restores the gateway on pending expiry, **not** the release.
  Read the ID and explicitly return; do not start again. This mode does not
  expose `status`, login, Deploy or a new fallback port. See the
  [installed runbook](networking.md#installed-fixed-application-ingress).

## Link traffic (KRL-055)

| MCP tool | REST route (`/api/v1` prefix) | krill-cli |
|---|---|---|
| `krill_link_traffic` | `GET /link/traffic?peer=PEER[&service_id=ID][&destination=HOST:PORT]` | `link traffic PEER [--service-id ID] [--destination HOST:PORT]` |

This relay-only read uses the same live `operator` gate as Link status, including
on an already-open MCP session. `peer` is required and is the paired client's
name from Link status. `service_id` is an exact signed 64-bit **peer-local** ID,
not an app reference on the relay. `destination` is normalized as `host:port`.
An invalid query is 400, an unknown peer 404 and a non-relay role 409. The CLI
prints the snapshot as JSON; the MCP tool returns the same JSON as text and
decodes the original numeric ID without floating-point rounding.

Compare two snapshots for the same relay, `peer_id` and `counter_set_id`, and
compare only matching `series` keys (`service_id`, `destination`). A changed
`peer_id` can mean the name was paired again; a changed `counter_set_id` means the
in-memory counter set was replaced. `sampled_at` is UTC server time. In-flight
traffic can change individual counters during a read. `bytes_to_destination`
is from the paired client towards the TLS destination; `bytes_from_destination`
is from the destination back to the client. These are cumulative forwarded
stream bytes, including TLS framing and handshake, not HTTP or application
payload sizes. `connections` counts successful destination dials; `refused`
counts failed dials in detailed rows.

`series` contains at most 256 rows. An empty array means no matching tracked
detail, not zero traffic; zeros are meaningful only in returned counters. The
optional `peer_overflow` and `global_overflow` are separate, unfiltered buckets:
the first holds excess keys of the selected peer, the second holds keys from
**any** peer that did not fit in the 4096-cell table (including refusals that
could not get a peer bucket). They cannot be attributed to a service or
filtered destination; global overflow cannot even be attributed to the selected
peer. An optional `peer_refused` counts refusals before detail admission that
were tracked in that peer's refusal bucket. An absent bucket is not a measured
zero for a selected series. A delta provides evidence of bytes through Link,
not evidence of a particular HTTP request or application command.

## Instance updates (KRL-053)

These calls affect **Krill itself**, not an application or the CLI. All five
require an `operator` bearer token with live org admin/owner and instance admin
rights on every request, including replays, result reads and calls in an open
MCP session. They are not in the installed Link ingress allowlist. No call
accepts a repository, URL, command, backup override or installer argument.

| REST under `/api/v1/updates` | MCP tool | krill-cli |
|---|---|---|
| `GET` | `krill_update_status` | `update status` |
| `POST /check` | `krill_update_check` | `update check` |
| `POST /install` | `krill_update_install` | `update install EXPECTED_TAG UUID` |
| `POST /rollback` | `krill_update_rollback` | `update rollback EXPECTED_TAG UUID` |
| `GET /operations/{id}` | `krill_update_operation` | `update operation UUID` |

Status and check take no arguments. Check uses the same manual lookup as the
UI (one per minute; `check_throttled` on a repeat). Status reads the cached
result. `current`, `latest`, `previous` (eligible rollback target), `available`
(newer, **not** necessarily installable), `phase`, optional job `target`,
`check` (`not_checked`, `ok`, `failed`), optional `busy`, `install_blocked` and
`rollback_blocked` describe the instance. After a failed check the last known
release may still be visible. A new process may not have checked yet.

For install and rollback send exactly `{"expected_tag":"v1.2.3","id":"<uuid>"}`
in the REST body or MCP arguments. Copy the checked latest or previous version
respectively; never silently change it after a refusal. MCP operation lookup
takes `{"id":"<uuid>"}`. Supply one flat object (4 KiB maximum; no duplicate,
extra or differently cased fields); REST POST reads are bounded to five seconds.
Invalid input is 400. `POST /check` returns 404 `not_found` with message
`no_release` when there is no published release (not a missing route), 503
`unavailable` with `check_failed` on lookup failure, or 409 `conflict` with
`check_throttled` during cooldown. Other conflicts are 409 `conflict` with a machine-readable
message such as `target_changed`, `busy`, `no_previous`, `update_running` or
`installer_required` (MCP `conflict: installer_required`). An installer boundary
cannot be crossed here. A changed requirement during a job can also appear as
`reason: installer_required` on the failed operation.

Generate and save a fresh nonzero hyphenated UUID **before sending**. This is
both the instance-wide idempotency key and operation ID, returned lowercase.
A new admission is HTTP 202. A repeat with the same action, ID and target
returns the current receipt (200), even after a later update; reusing an
accepted ID for a different request gives `id_conflict`. A refusal before
reservation does not consume the ID. If the database cannot confirm the final
operator transaction after reservation, the server refuses launch with 503;
the reserved ID remains `unknown` and cannot start another job. A disconnect
after admission does not cancel the job. After a dropped response reconnect to
the same installation, initialize a new MCP session and read that ID. A 404
can mean no reservation yet or an older binary without these routes. If the
intent still holds, retry **only the identical request**, never a fresh ID.

`{id,action,from,to,status,reason?}` refers to one attempt. After scheduling a
manual rollback restart the source process reports `running` for at most 30
more seconds, then `unknown` even if the instance phase is still `restarting`.
The rollback marker still blocks another swap. An automatic restore failure
returns `unknown` with `reason: revert_failed` while the failure marker remains.
Both allow later [host recovery](../install.md#recover-a-stalled-update) and
confirmation on the same ID; neither authorizes a new attempt.
Only `confirmed` proves that the target reached startup
confirmation for this ID. `failed`, `interrupted` and `reverted` are not
success. `unknown` means there is insufficient evidence; it can also occur
briefly while startup confirmation runs. Neither the current version nor
another operation's result resolves it. The CLI prints JSON. For mutations
and operation reads, exit 0 includes `running`; exit 1 marks an unsuccessful
result, 3 a conflict, 4 an unknown or unreadable outcome, 6 an auth refusal.
See [receipt persistence](operations.md#instance-update-receipts) and the
[operator runbook](../../skills/krill-deploy/SKILL.md#update-or-roll-back-krill-itself).

## Instance state backups (KRL-054)

These are snapshots of Krill's own database, not the organization resource
backups at `/api/v1/backups`. Every call requires an `operator` token whose
owner is still both an org admin (or owner) and an instance admin. This also
applies to previously opened MCP sessions and repeats of accepted requests.

| MCP tool | REST route (`/api/v1` prefix) | krill-cli |
|---|---|---|
| `krill_state_backup_overview` | `GET /state-backup` | `state-backup status` |
| `krill_state_backup_run` | `POST /state-backup/runs` | `state-backup run UUID [--wait]` |
| `krill_state_backup_status` | `GET /state-backup/runs/{id}` | `state-backup status UUID` |

The overview includes `ready` (storage and recipient are set), `enabled`
(automatic backups are on), `busy`, an opaque settings `revision`, the saved
`schedule` and `retention`, `next_run_at` (a prediction, null if none), and
`pre_update_snapshot`. `last_success` and the ten most recent finished runs
report UTC times, trigger, verified bytes when known and fixed error/warning
categories. They omit storage paths and raw diagnostics. History can refer to
a previous target; it is not a substitute for the result of a UUID run.

A manual
run uses the saved settings and applies retention, even while automatic runs
are paused. A start refused because of a busy slot, an update in progress or
missing settings is a `conflict` (REST 409); it does not reserve an ID.

For a new run, generate and keep a fresh UUID before sending `{"id":"<uuid>"}`
(also the MCP argument for status). The ID is the instance-wide idempotency
key. REST returns 202 for a new admission and 200 for a repeat; a repeat never
launches again and returns that run's current result, including after a Krill
restart. After a timeout or lost start response, retry with the **same** ID.
A status lookup for an ID never accepted is `not_found` (REST 404).

Only `id`, `status`, `started_at` and, when recorded, `finished_at` are returned.
`running` is an active run; `stored` means upload and stored size were verified
at completion (not that the object is still retained or that a restore works);
`failed` is a definite failure; `unknown` means the outcome could not be
verified or recorded. Neither a previous success nor a successful retry of the
status request turns an unknown operation into a confirmed snapshot. With
`--wait`, the CLI polls this exact ID. Both a wait and a standalone status
lookup exit 1 for `failed` and 4 if the outcome is unknown or cannot be read;
3 and 6 keep their usual conflict and auth meanings. No restore, download,
or raw diagnostics are exposed.

### Conditional state backup settings (KRL-086)

- `PUT /state-backup/settings` / `krill_state_backup_set_settings`: `kind: policy`
  sets `schedule` (cron or `off`) and `retention` (1–1000); `kind: preview` requires
  a complete public `target` (`endpoint`, `bucket`, `region`, `prefix`, `recipient`,
  `schedule`, `retention`). Both require `expected_revision`. A preview normalizes
  only the submitted candidate, performs no S3 request, and does not save anything.
- `PUT /state-backup/enabled` / `krill_state_backup_set_enabled`: send `enabled`
  and `expected_revision`. Changing to paused requires `confirm_skip_snapshot: true`.
  Pausing stops scheduled and pre-update snapshots but keeps manual UUID runs.
  `schedule: off` alone does not skip the pre-update snapshot.
- `PUT /state-backup/target` is a protected REST apply, used by the local CLI after
  operator review. It requires a confirmation from a TLS preview, the complete
  normalized candidate and its revision, and a new S3 pair supplied by the person
  out of the model. The confirmation is short-lived and token-bound, not auth or
  attestation of a person at a TTY. Server-side TLS is direct TLS or Krill's
  authenticated HTTPS gateway. MCP never accepts credentials; `kind: apply` on
  the settings surface returns `protected_input_required` without write or probe.
  Changing the age recipient requires a different bucket or prefix.

These routes are stock only; none is added to active ingress or return-only.
New writes take the stock writer fence and recheck the live token, expiry and
both admin roles after waiting. Apply rechecks before sending the S3 probe and
again in the save transaction; no grant transaction spans the probe. HTTP 409 and
MCP `conflict` distinguish stale revision, busy, confirmation and protected-input
refusals using fixed messages. The CLI requires one complete, bounded JSON receipt
with unique fields. A redirect, timeout, or ambiguous write response exits 4;
read status before taking further action rather than repeating the write.
See [the backup guide](../guides/agent-api/backups.md) for the operator-only CLI.

## Organization membership (KRL-090)

Stock only. Membership access is an opt-in grant on a new finite `read` PAT,
not another bearer level. This neither extends old tokens nor changes ordinary
read privileges for the scoped token. The panel verifies direct or authenticated
gateway HTTPS at issuance and displays the new PAT once in a non-cacheable page.
The stock adapters use current request authority and a shared transactional
membership service. See [workspace internals](agent-api/workspace.md#organization-members-krl-090)
and the [operator guide](../guides/agent-api/workspace.md#organization-members).
