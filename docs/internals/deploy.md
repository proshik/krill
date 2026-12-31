# Deploys and builds

The deploy pipeline, its invariants, app settings that feed the Swarm spec, private images and git, auto-deploy, and app volumes.

## Deploy invariants

### Deploy waits for convergence before marking done — baseline-relative

Before `ServiceDeploy` the deployer snapshots the service's task IDs (`engine.ServiceProgress(name, nil)`), then polls `ServiceProgress(name, baseline)` until `Running >= Desired` counting ONLY tasks outside the baseline (`KRILL_CONVERGE_TIMEOUT`, 1s interval). Counting all tasks (old `ServiceState` behavior) would declare every redeploy converged instantly on the old StartFirst task. A `rollback_*` `UpdateState` fails the deploy ("update rolled back").

### A deploy is done only when Swarm is

*(2026-11-21)*

A service still starting after `KRILL_CONVERGE_TIMEOUT` used to be recorded `done` (app `deploying`, log "continuing in the background") while the new image was still pulling and the old version served — a live deploy said done 2 minutes before Swarm completed. Now `run` hands any not-yet-converged, not-failed service (`Found && (Desired > 0 || Global)` — `ServiceProgress.Global` because a global service's Desired is its count of new tasks, 0 while no eligible node is up; including a FIRST deploy still pulling, where Swarm reports no update status and Running=0, which used to be recorded `error`, and a rollback, which used to give up) to `Deployer.startSettle`: a goroutine (in `d.wg`, under `d.runCtx`, so `Stop` cancels and waits for it) that polls `ServiceProgress` every `settlePollInterval` for up to `settleTimeout` (20m) and records the real outcome — done via the same `complete` closure (release confirmation, `DeploySucceeded`), error on rollback / crash loop, or error `timed out waiting for the service to converge`. The build worker is free meanwhile, but the deployment row stays `running`, so the per-app in-flight check refuses another deploy of that app and it counts toward `KRILL_MAX_BUILDS_PER_ORG` and the self-update busy check. The placement oplock is NOT held during the settle. The watch ends early when the service is stopped/removed (`!Found || (Desired == 0 && !Global)` → deployment `error` "stopped before the service converged", app status left to the stop, no alert) and when another deploy of the app starts — only `EnqueueSystem` (the org-network migrator) can, since it bypasses the per-app check — via `supersedeSettle`, called just before that deploy's `ServiceDeploy` (not earlier: a system deploy failing while it prepares must leave the earlier rollout's watch alone) (`settling` map, `context.WithCancelCause(errSuperseded)`), so the old watch never confirms the newer spec. Known gap: `ServiceProgress` counts only desired-running tasks, so a replica slot that keeps crashing (each failed task gets desired=shutdown) is not seen as a crash loop and ends as a timeout. A shutdown (`stopping()`) records the deployment `error` "interrupted: krill stopped before the service converged" and leaves the app `deploying` (`finishInterrupted`; it used to be `done`). **Nothing used to rewrite such a `deploying` (2026-11-25, v0.13.4):** the comments promised a "live status poll" that never wrote the column, so an app interrupted this way — or by a crash, a shutdown with the job still queued, or v0.9.4's old "done, still starting" path (base13 on msk since deploy 36) — stayed `deploying` forever. `deploy.StartStatusHeal` (at startup after `FailOrphanedDeployments`, then once a minute) lists apps `deploying` with no `running` deployment (`ListStuckDeployingApplications`) and sets the status from `ServiceProgress` (nil baseline): running once converged with the update settled, error after a rollback, idle when scaled to zero, and for no service idle — or error when the last deployment failed (an interrupted first deploy); an unsettled update (whose old replica may still serve), a global service with no eligible node and a short service are waited for, then error once `settleTimeout` has passed since the last deployment ended. The write is conditional on the row's `updated_at` as listed (`HealApplicationStatus`), so a deploy that started — or started and ended — in between keeps what it wrote; every list, Docker read and write of a pass has its own 5s timeout (`healLookupTimeout`), and one app's failed lookup leaves only that app for the next pass. No notification. **A stopped app's stored status (2026-11-25, v0.13.5):** before v0.13.2 the agent API's Stop (`krill_stop`, `POST /api/v1/.../stop`) scaled the service to zero without writing `applications.status` — the UI's Stop always wrote `idle` — so an app stopped through MCP on v0.9.4 kept `running` at 0/0 on a production install. Since v0.13.2 both Stops write `idle` (`api.Service.Stop`, `Server.stopApp`). Every reader already derived "stopped" from a service at zero (`DeriveStatus`/`DisplayStatus`: the API, the app page, the canvas, the switcher health, search, topology); the health watcher and the digest never read the column, so the stale value showed only as the fallback while Swarm did not answer. The same pass now heals such rows too (`healStopped`): apps stored `running` or `error` with no `running` deployment (`ListStaleStoppedCandidateApplications`) whose replicated service (`ServiceState.Global` skips a global one before any detailed read) stands at zero with no replica left, its update settled and the service object unchanged for `stoppedHealAge` (1h; `ServiceProgress.UpdatedAt`) — and, for a stored `error`, changed after the app's latest deployment ended (a start that failed before it touched a long-stopped service keeps its `error`; a stored `running` needs no such check, since the deploy that wrote it left replicas, and comparing Postgres's clock with Swarm's would keep an old API stop that raced the deploy's finish unhealed) — are set `idle`, conditionally on both the listed status and `updated_at` (`HealStoppedApplicationStatus`). A volume restore marks `oplock.AppRestore(app)` (`oplock.Mark`, a counted marker, so restores of one app never wait for each other) from its scale-down to the end of its scale-back, taking the lock of that name only while it marks; the heal holds the lock from its read of the service to its write and skips a marked app, so no restore starts in between. The hour keeps a hand-made scale to zero from reading as a stop at once. One bulk `ServiceStates` call picks the services at zero; only those get a `ServiceProgress`, and the stopped half of a pass is capped at `stoppedPassBudget` (20s; candidates shuffled, so a cut-short pass does not keep missing the same apps) so a slow daemon cannot hold back the next pass's `deploying` rows. Any later spec change of the stopped service (a domain edit relabels it) moves `UpdatedAt`, so a stored `error` from a start that failed before it touched the service heals an hour after such a change. Once a row is `idle`, a service that later disappears (removed by hand) reads `idle` instead of the old `error`; the failed deploy stays in the deployment history. A global app stopped through the old API has its service removed and still reads its stored status; the owner chose not to heal that case (it would change what the UI and `krill_app_status` show). A restore whose scale-back failed for good (alerted as such) is at zero for real and heals to `idle` an hour later. No notification. A job whose own `jobTimeout` expired mid-wait also goes to the settle, not to the shutdown branch.

### Stop cancels an unfinished deploy

*(2026-11-24, v0.13.2)*

A Stop used to scale a service the queued or still-preparing deploy had not created or updated yet (a silent no-op), say "stopped", and the deploy then brought the app up (seen on v0.13.1 by the self-update acceptance run). Now both Stops (`stopApp`, `api.Service.Stop`) go through `Deployer.StopApp(ctx, appID, by, scale)` (`internal/deploy/stop.go`). Every accepted deploy is tracked by deployment id from `submit` until its outcome is written (`tracked`, phases queued → preparing → applying). Under `admitMu` (so no deploy of the app is between its row and its tracking) StopApp marks each queued/preparing deploy cancelled, cancels a preparing one's job context (`docker build` and predeploy are killed through it — a running predeploy command such as a migration is interrupted), and takes cancelled jobs out of the queue (`compactQueue`: a cancelled job used to keep its slot while its in-flight caps were free, so deploy+stop in a loop during a long build could fill the shared queue). The queue is a `jobQueue` (`internal/deploy/queue.go`, FIFO under a mutex, capacity `queueCapacity`) rather than a channel for exactly this: filtering a channel means emptying it, and meanwhile the worker could run a later job first or the shutdown drain could miss the jobs held aside. StopApp waits for `admitMu` only as long as its context allows (`lockAdmit`), and waits for a cancelled run to wind down (`exited`: its build killed, its predeploy container removed) before scaling. It writes each as `error` "stopped by <email> before it was applied" (deploy log too, no `DeployFailed` alert), so the per-app and per-org slots and the self-update busy check are free when it returns; a failed write is returned as an error and retried by the next Stop (`persisted`/`workerDone` keep the record until both hold; `persisting` makes two simultaneous Stops write it once). Deploy logs are made storable before any write (`storable` in `logs.go`: the byte caps can cut a multi-byte character, a command can print a NUL, and PostgreSQL then refuses the whole update, status included). It waits for a deploy writing its outcome at that moment (`finishing`/`done`), then calls `scale` under `oplock.AppRouting` — the lock the deployer holds from its last check (`enterApply`, the point of no return right before `ServiceDeploy`) to the end of `ServiceDeploy`. So exactly one wins: either the stop marked the deploy first and `enterApply` refuses it, or the deploy passed and the stop scales the spec it just wrote. Only after `scale` succeeded is an applied deploy marked `stoppedBy` (one that began recording its outcome meanwhile is waited for instead): it then ends within a poll once it sees the service at zero ("stopped by … before the service converged"; it used to wait out `KRILL_CONVERGE_TIMEOUT` and alert "service did not converge"), and what it records leaves the app status to the stop and sends no notification; a failed stop leaves it reporting normally. Paths that record an outcome on their own (`failQueued` at shutdown, a send refused at shutdown) claim it atomically (`claimFinish`). Queued, preparing, Dockerfile, rollback and `EnqueueSystem` deploys all take this path; a system deploy (the network migration) that finds its app's service at zero or gone (a stopped global service is removed) under the routing lock is skipped ("skipped: the application was stopped", no alert) instead of starting it. A tag carried by a cancelled image deploy stays the app's tag (it is written on acceptance). Not covered: other ways to take a service down mid-deploy (app delete, a volume restore's quiesce), and a `ServiceCreate` whose job deadline expires after the daemon accepted it. The acceptance harness's `endBusyDeploy` still waits for the applied spec before pressing Stop, on purpose.

### Deploy jobs carry their tag

*(2026-09-22)*

The worker reads the application row when it picks a job up, not when it was queued, so an image app's new image/tag must travel in the job: `Deployer.EnqueueImage(appID, trigger, image, tag)` puts them in `job`, the store applies them (`GetDeploymentApp(ctx, id, ImageRef)`) BEFORE the registry-credential host check so the credential is checked against the image actually pulled, and the application row is written (`SetApplicationImage`) only after the job was accepted into the queue. Never retag `applications` before enqueueing: a refused deploy would leave the tag behind, and a deploy already in flight could ship it.

### Saved settings that are not live yet, and "apply settings"

*(2026-11-26)*

Saving variables, links, resources, volumes, ports or placement only flashed "applies at the next deploy", and nothing showed afterwards that the app still ran the old settings. Every successful deploy now records what it applied: `deployments.applied_config` (JSONB, migration 000065, nullable) holds `{v, key, sections}`, one digest per settings section — `source` (image + tag, or git URL without credentials + branch + Dockerfile path, as the builder resolves them: `main`, `Dockerfile`, `path.Clean` — + build args + build secrets), `env` (the final env map: `env_text`, database and bucket link values, minus the metrics token variable), `metrics` (that variable and the token), `runtime` (command, port, replicas — none for a global service, which ignores them —, the memory/CPU limits after the instance defaults, restart policy, healthcheck), `predeploy` (the pre-deploy command, apart because rollbacks and the network migration skip it), `volumes`, `ports`, `placement`. Domains and metrics endpoints are not there: they apply at once (`ServiceUpdateLabels`, routing refresh). The stored and the current fingerprint come from ONE function, `Deployer.configFingerprint(App)` over `configSections`, fed with the `App` the deploy builds its spec from (`Store.GetApplication`): a new deploy input belongs in `configSections`, never in a second list. `recordAppliedConfig` works it out in the `complete` closure (so settle outcomes count; failures never write) and `finishAs` writes it with the `done` status in one update (`FinishDeploymentApplied`), so no row reads `done` without it or failed with it (`FailOrphanedDeployments` also clears it). What a deploy did not apply itself is inherited: a rollback's app is loaded without build settings, so its `source` digest is the rollback source's; a rollback and the network migration's system deploy skip the predeploy command, so their `predeploy` digest is the rollback source's or the previous deploy's — a command saved before a migration stays pending. A section with nothing to inherit is left out (unknown).

The digests are HMAC-SHA256 under a subkey derived from `KRILL_SECRET_KEY` (`secret.Fingerprint`), with the app id in the purpose, so equal settings of two apps never share a digest and one app's history says nothing about another's secrets; a digest of a short secret cannot be checked against guesses without the key. Without a key they are plain SHA-256, acceptable because the settings themselves are stored in plaintext then — with one caveat: history keeps the digest of a value that has since been replaced, so someone who reads the database and knows the rest of a section can test guesses for a short replaced secret (the installer always sets a key; setting one later leaves the old digests, which then read as unknown). `key` (`secret.FingerprintKeyID`) names the key, so a fingerprint made before a key rotation or before a key was set is unknown, not "changed"; so is a missing section and a deployment from before this release. Fingerprints are never logged.

`Deployer.PendingChanges(ctx, ids)` compares each app's current settings with its newest `done` deployment (`ListLatestAppliedDeployments`, one query for all apps: a `LIMIT 1` lookup per app on the partial `deployments_done_idx` plus the partial `deployments_running_idx` for a deploy in flight, neither walking the history) and returns the changed sections and `CanApply`. Apps with a deploy queued or running, without a comparable fingerprint, or whose settings fail to load get no entry; at most `pendingLimit` (60) apps are checked, by `pendingWorkers` (4) at a time, and the server bounds a page with `pendingTimeout` (3s). The server asks only for apps whose live status is `running`: a stopped app is started by a deploy of its current settings anyway. The UI shows it in the sheet head (`PendingMarker`), as a dot on the tab that holds the section (`tabSections`: variables → env, metrics → metrics, settings → the rest), on the canvas card (`Server.markPending`, called only by the pages that draw the cards), and on the deployments tab's current card ("changed after this deploy: …"). The app's own page (`Server.appPending`) also confirms `CanApply` against the live service (`Deployer.ConfirmApply`, one `ServiceProgress`), so apply is not offered when history names another image than the one that runs. The deployments poll (`DeploymentsPoll`) refreshes the head marker, the tab dots and the canvas card out of band, so they clear when the deploy that applies them ends. The two light polls look nothing up and only clear markers: the sheet's 3-second state poll (`AppStatePoll`, on every tab but the deployments overview, where `DeploymentsPoll` refreshes the head's state together with the "runs on" list — see [ui.md](ui.md#the-sheet-head-and-runs-on-share-the-deployments-poll)) when the app no longer runs, the canvas's 10-second status poll when an app no longer runs or has a deploy queued or running (`Deployer.AppsDeploying`, one query). A canvas left open does not pick up markers that appear, or clear after an apply made elsewhere, until it is reloaded.

**Apply settings** (`POST …/apply-settings`, admin, `Deployer.EnqueueApplySettings`): a deploy (trigger `manual`, same caps and typed refusals, plus `ErrNothingToApply`, `ErrApplyNeedsDeploy`, `ErrApplyTargetMoved`, `ErrApplyStopped`) of the current settings on the image the newest `done` deployment runs, taken from its `image_tag`. It is offered only when the app runs, something changed, the `source` section is known and unchanged, and that image is content-addressed (`docker.IsImmutableImage`) and is what the service runs: an image app whose digest was resolved, or a Dockerfile build pinned to its local `sha256:` ID (which happens when `KRILL_SECRET_KEY` is set or a predeploy command exists). A build deployed by its `krill-<app>:<deployment>` tag (no key, no predeploy) or an image app deployed by a plain tag because the registry lookup failed gets no apply: deploy again is the highlighted action, as it is when the image or build settings changed. Admission refuses a deploy in flight first, then checks the live service (`checkApplyTarget`) and is refused while a Stop of the app runs (`Deployer.appStops`, counted under `admitMu` for the whole `StopApp`): an apply admitted in the Stop's window between collecting what to cancel and scaling could otherwise run its predeploy command on an app being stopped. The job carries the image, the deployment it comes from and the `source` digest it was accepted for (`job.applyImage`/`applyFrom`/`applySource`). The worker loads the app with its build settings (not `SkipBuild`, so the digest is comparable) and, before it changes anything — placement labels, the predeploy command, the volume chown — checks that the source did not change (`ErrApplyNeedsDeploy`), that the newest `done` deployment is still `applyFrom` and the settings still differ from it (`checkApplyFresh`: a second apply queued on the same history would rerun the predeploy command and roll the service again; settings put back meanwhile leave nothing to apply), that the live service runs, settled, with a task running and exactly the queued image (`checkApplyTarget`, `ServiceProgress.Image` — history can differ from Swarm after a rollout Swarm finished once the settle gave up, or a rollback whose confirmation failed), and that a local `sha256:` image is on every node the app is to run on (`validateApplyImage`: `ValidateRelease` without the mounts, since an apply may add a volume, and before the labels are reconciled without comparing them). The live checks run again under the routing lock right before `ServiceDeploy`, with the labels compared. A refusal on any of these is an `applySkip`: recorded as `error` with its reason, no alert, and the app's status read from its service again (`finishApplySkipped`, `idle` when it is at zero or gone) rather than set to `error`. A registry digest needs no image check (Swarm pulls it by digest where a node lacks it, which needs the registry). The apply does no `ResolveDigest`, no clone and no build, writes "→ apply settings on image … of deployment N (no pull of a tag, no build)" to the log and runs the predeploy command as a redeploy would. The version shown in notifications is that of the deployment whose image it reuses. The [agent API](agent-api.md#apply-settings-and-rollback-krl-058) uses the same path and records trigger `api`.

### Placement changes

[Placement saves](cluster.md#application-placement) share `oplock.AppPlacement`
with the final phase of Deploy, Apply and rollback. A build can still lose to a
save: the worker rechecks its captured placement before changing labels. A
background settle no longer holds the lock, so both writers check the running
IDs against `Deployer.Settling` under the lock and refuse edits until it ends.
The stock gateway fence, when wired as for Advanced, covers label operations
as well as the save. `via_relay` blocks saving even without the Agent API.

Labels can affect a running constrained service immediately, including leaving
it with no eligible node on a switch to `any`. They do not change service mode,
prepare local images, move data or run chown. The deploy fingerprint already
covers `placement`; `pending` is not a comparison with live labels. Apply still
checks image availability and rollback requires compatible placement and labels.
Global mode ignores the stored replica count. A placement save queues neither.

### Rollback uses a confirmed historical release

`EnqueueRollback` requires an immutable image and a confirmed release snapshot
for the selected `done` deployment of the same app, readable with the configured
secret key. The worker rolls out the historical image, effective env, command,
port, replicas, limits, restart and healthcheck settings. After convergence it
restores the snapshot's saved runtime fields, including the source coordinates
and editor env, only if the saved settings still match what admission observed.
Rollback skips the saved predeploy command. Current routes and infrastructure
are not restored; placement, mounts, ports and dependencies must still be
compatible. Neither volume contents nor database schema or data are restored.

### Deploy refusals are typed

*(2026-11-06)*

`Deployer.enqueue` returns `(id, error)`: `ErrDeployInFlight`, `ErrOrgDeployLimit`, `ErrQueueFull`, `ErrDeployerStopped`, or a wrapped store error; the `Enqueue*Err` methods expose it (the `int64` ones remain for callers that only need the id). A full queue is refused under `admitMu` BEFORE a deployment row exists — it used to record a failed deployment and mark a possibly healthy app `error`. UI flashes say which refusal (`deployRefusalKey`); the API maps in-flight to `409 conflict` and the rest to `503 unavailable` + `Retry-After` (`api.refusal`).

### `ServiceSpec.LogDriver` is `json:",omitempty"` on purpose

The observability agents and the gateway hash the whole serialized `ServiceSpec`, so a new field that serializes when unset changes every fingerprint and redeploys those services on upgrade. Give any new optional `ServiceSpec` field the same tag. The gateway sets json-file 5×20m so its access log can't fill the disk.

### Build logs are bounded

**Build logs are bounded** — head (128 KB) + tail (128 KB) buffer with a `...[truncated N bytes]...` marker only when the middle is actually dropped (`internal/deploy/logs.go`).

## App lifecycle controls

`internal/deploy/app_lifecycle.go` acts on an already authorized stock app.
The panel calls it directly, even with the Agent API off. It passes `manual`;
[REST and MCP](agent-api.md#stock-application-lifecycle-krl-110) pass `api`.

- `Deployer.DeployApp` queues the saved source unless the image app has a complete
  image/tag override. The panel Git form submits an explicit Git source (blank
  branch keeps the previous branch). Both overrides travel with the job and are
  written to the app only after admission. An admitted job ships its coordinates
  even if persistence fails or another writer subsequently edits the row. A
  tagged stock API request and auto-deploy hooks recheck the coordinates read
  before admission; hooks also recheck enabled state and the stored hook secret.
  Rebuild uses `EnqueueRebuildErr` (`--no-cache` for Dockerfile builds). The panel
  hides the button for images but a direct panel POST still re-pulls; the API
  rejects it.
- [Agent source saves](agent-api/apps.md) do not deploy. Their short database
  transaction and queue admission share the same mutex; no accepted job can pick
  up a changed coordinate behind its back. A running row covers queued, building,
  applying, settling and rollback work. An unrelated full queue does not reserve
  a slot for or prevent a draft. A later Deploy refusal keeps that explicit draft,
  but not an unaccepted inline override.
- `ReloadApp` reads `ServiceState` once. Only `Found && Desired > 0` requests a
  restart of the existing spec, regardless of running count. Missing or zero
  desired queues an ordinary deploy: reviving an old spec could put the app back
  on a shared network. Global zero can mean no eligible node, not an intentional
  stop. A failed read or restart never falls back to Deploy.
- `StopApplication` requires both engine and deployer. It passes the actor to
  [StopApp](#stop-cancels-an-unfinished-deploy) and scales under its routing lock.
  `ServiceScale(0)` removes a global service; Deploy recreates it. Keep cancelled
  IDs even on error. A callback error is a scale failure. Other StopApp errors
  are cancellation or wait failures, possibly **after** successful scale. Only a
  clean return leads to `SetStatus(idle)`; that write can fail independently.
  Neither the scale nor cancellations are undone. This does not serialize the
  status write against a newly submitted ordinary deploy.

## Advanced container settings

nullable `applications` columns `memory_limit`/`cpu_limit`/`replicas`/`restart_condition`/`restart_max_attempts`/`healthcheck_*`; human units (`256m`/`0.5`/`30s`) parsed by `docker.ParseMemoryBytes`/`ParseNanoCPUs` → `ServiceSpec` `Resources.Limits` + `RestartPolicy` + `Healthcheck` in `buildSwarmSpec`; carried from the store into the deploy spec. UI: app "Advanced" tab (no reservations/placement/raw-JSON yet).

`api.ResourceChange.SaveAdvanced` validates the five resource fields for both
`saveAdvanced` and [conditional resource edits](agent-api.md#application-resource-drafts-krl-069).
The form supplies all fields, including commands and healthcheck. The API supplies
only requested resource changes over a locked copy of Advanced. Both use one
`UpdateApplicationAdvanced` and reject a domain marked `via_relay`. The form
also takes the gateway writer lock when wired; with the Agent API disabled,
`newStockAPI` is not constructed and no file lock is supplied to the panel.
The fixed-ingress router does not mount the Advanced POST.

[Both full forms](ui.md#conditional-application-forms-krl-109) save drafts only.
`HealthChange.Apply` validates the same single-line command, durations (zero or
at least 1 ms) and nonnegative int32 retries on a fresh Advanced form or a
locked API snapshot. A supplied start period must leave room for the deployer's
extra minute of convergence time. Blank form timings clear overrides, including retries;
clearing the command drops all timings. API omissions preserve existing fields.
Variables preserves raw text and order. Under `EnvReservationLock`, reject
duplicate names, DB and bucket link collisions and active metrics names.
Prune public names against the old text before adding keys unless the panel
explicitly classifies them, then prune against the new text.

Limit strings are trimmed. Blank restores inheritance independently. Nonblank
limits must reach 6 MiB or 0.01 CPU without overflow (including saturating float
conversions on arm64). Swarm can accept smaller values that the Linux container
runtime rejects. The form must correct or clear an old
invalid value on submission; an API patch need not send unrelated fields.
`config.resources` describes the next rollout, not live Swarm limits. The existing
`runtime` comparison uses effective limits, so removing an override equal to the
default, or changing replicas in global mode, need not mark the app pending.

### Editing the saved runtime through the agent API

[Conditional runtime edits](agent-api.md#runtime-drafts-krl-060) leave the running
service alone. The existing comparison covers the effective `env`, `runtime`
(including healthcheck), `ports` and `volumes` (including mount owner). A change
that leaves the effective spec identical need not show up as pending. A missing
comparison is not proof that the draft is live.

A healthcheck edit fills omitted fields, the hidden command and the rest of
`UpdateApplicationAdvanced` from the locked row. Removing the override does not
suppress the image's own healthcheck. Both resource and healthcheck patches use
`advancedSettings` from that row. Volume edits take `oplock.AppPlacement`
before the write transaction; [owner checks](cluster.md#application-placement)
include workers not registered in Krill. Chown happens at deployment, not at save.
API detach deletes only the mount record and refuses even disabled backup
schedules: the volume row is locked
before checking dependencies so a concurrent FK insert cannot be silently
cascade-deleted. No volume removal runs. Unlike API detach, the existing panel
removal can also remove schedules.

`api.CheckPublishedPort` checks the host/protocol pair globally, both managed DB
host port columns and the target app's metrics endpoints (the latter two TCP
only). `PortReservationLock` serializes this check through insertion with the
panel's DB, app port and metrics reservations in the single control plane. It
does not probe the host or reserve a socket; the old binding remains until rollout.

## Resource defaults & build caps

apps and DB instances with no explicit memory/CPU limit of their own now fall back to an instance-wide default — `KRILL_DEFAULT_MEMORY_LIMIT`/`KRILL_DEFAULT_CPU_LIMIT`, applied in `Deployer.withResourceDefaults` and `dbservice.Service.instanceSpec` only where the app/instance's own value is `0`, so an explicit per-resource value always wins and an unlimited container can no longer take the whole host by default. `KRILL_MAX_BUILDS_PER_ORG` caps how many deploys one organization may have in flight on the shared single-worker build queue at once, on top of the pre-existing per-app "one deploy in flight" check (`CountRunningDeploymentsByOrg`, checked in `Deployer.enqueue`; `<= 0` disables it, a query error fails closed and refuses the deploy). `internal/builder.StartCachePrune` runs `docker builder prune --force --reserved-space <KRILL_BUILD_CACHE_LIMIT>` on a `KRILL_BUILD_PRUNE_INTERVAL` ticker (Docker CLI 28+ renamed `--keep-storage` to `--reserved-space`; an older CLI that rejects the new flag gets `--keep-storage`, remembered after the first attempt) — nothing else ever trimmed the BuildKit cache, so a small VPS could otherwise fill its disk silently until builds start failing. There is deliberately no per-build network or resource isolation: BuildKit rejects a `--network` override outright and silently ignores `--memory`/`--cpu-quota`, so the queue cap and the cache prune are the only mitigations on the build side; the actual isolation for `krill-postgres` is the installer's `krill-state` network (see [Release, image and installer](operations.md#release-image-and-installer)).

## Registries (private image pull)

org-scoped `registries` table (registry_url/username/password, plaintext) + nullable `applications.registry_id`. `docker.EncodeRegistryAuth(user,pass,url)` → `ServiceSpec.RegistryAuth` → `EncodedRegistryAuth` on `ServiceCreate/Update` (Swarm `--with-registry-auth`); the deployer's store loads+encodes the app's registry. `Engine.RegistryCheck` validates creds on create (engine-gated, so nil-engine tests skip it). UI: org Registries page (admin) + a registry select on app create/General. Real private pull verified on a host.

## Credential host binding

Git and registry credentials are checked against the host they were created for before Krill will use them. `internal/builder.HostOf`/`NormalizeHost` and `internal/docker.RegistryHost`/`ImageHost` normalize the credential's stored host and the app's `git_url`/`image` host for comparison; `internal/deploy/store.go`'s `checkGitCredentialHost`/`checkRegistryHost` run inside `GetApplication`, before the deployer ever reaches a clone or a pull, and fail closed — including when the stored host itself normalizes to empty, which used to bypass the check entirely. `createGitCredential`/`createRegistry` also refuse to store a credential whose own host doesn't normalize to something usable, closing the same gap at the source. A Dockerfile app's `git_url` additionally goes through the existing SSRF egress guard (`internal/netguard.CheckHost`, gated by `KRILL_ALLOW_PRIVATE_EGRESS`) before the clone starts — the same treatment S3 and registry URLs already had.

## Build secrets/args + private git

org-scoped `git_credentials` (PAT, token `secret.Enc`; migration 000021) + nullable `applications.git_credential_id`; private HTTPS clone authenticates via a `GIT_ASKPASS` helper (`builder.gitAuthSetup`) — the token is fed to git through env vars, never embedded in the clone URL/argv or written to the member-visible build log (`sanitizeGitURL` also strips any credentials before echoing). `applications.build_args` (non-secret → `--build-arg`) + `build_secrets` (`secret.Enc` → BuildKit `--secret` via `0600` temp files outside the build context, `DOCKER_BUILDKIT=1`, defer cleanup). Dockerfile source only. UI: org "Git credentials" page + per-app select + build_args/secrets editors on the Advanced tab (secrets masked, plaintext admin-only). Deferred: SSH deploy-keys.

Git clone uses a direct HTTP(S) origin with redirects, ambient Git configuration,
credential helpers, `.netrc` and proxies disabled. Legacy direct HTTP remains supported for
public clones; a bound Git credential still requires HTTPS. `GIT_SSL_CAINFO` and
`GIT_SSL_CAPATH` can supply a private CA. The worker rejects raw parent segments
before clone and checks the resolved Dockerfile and its context within the checkout
before writing BuildKit secret files or invoking Docker. The DNS check is not
network isolation for the build itself.

The [installed service](operations.md#release-image-and-installer) runs with `ProtectHome=read-only`. Buildx needs to write state even for a local `docker build`, so its default `~/.docker/buildx` can fail before the first build step. For both deploy and rebuild, `gitBuilder.Build` gives the Docker child a private temporary `BUILDX_CONFIG` outside the clone and removes it on return, including failure and cancellation. It does not redirect `DOCKER_CONFIG`: registry credentials, contexts and CLI plugins stay visible. An explicit `BUILDX_CONFIG`, `DOCKER_CONFIG` or `BUILDX_BUILDER` keeps the operator's Buildx store instead; that store must be writable by the service.

## GitHub auto-deploy

Auto-deploy is opt-in per app (`applications.auto_deploy`, default false). One `webhook_secret` is
kept across disable → enable. Dockerfile apps accept `POST /webhooks/github/{appID}` with
`X-Hub-Signature-256` over the original body (limit 5 MiB). After signature verification, ping,
unknown events, deleted branches and refs other than the configured branch are acknowledged
without a job. Image apps accept `POST /webhooks/deploy/{appID}` with an `Authorization: Bearer`
header; a bare header value is rejected and `?token=` is ignored. The optional `?tag=` travels
with the admitted job; a refusal cannot retag the app. Both endpoints are public, outside
cookie/PAT authentication: wrong application/type, disabled hooks and invalid credentials
produce 404. A malformed authenticated push or invalid tag produces 400. An admitted job
returns 202, not convergence. Admission refusal, including a snapshot invalidated after
initial authentication, returns 503 with `Retry-After: 30`.

`internal/api/autodeploy.go` owns conditional settings writes. Stock agent status requires live
membership; toggles require `operator` plus live org admin/owner and instance admin. The panel
uses cookie authentication, CSRF and the same tenant chain, with no bearer requirement.
Panel toggles are admin/owner; credential writes require a live org **owner** on both surfaces
(the protected REST path still requires operator). HTTPS and storage encryption are mandatory
for credential writes. The saved credential is never displayed, returned or logged. Installation
and replacement require the hook to be off, reject the same value and do not enable the hook.
Disable works even if the old value is unreadable; enabling requires a nonempty readable
credential. Working legacy values are not rewritten.

Settings writes hold `Deployer.WithSourceAdmission` across the transaction under the stock
ingress fence, rechecking the app chain, grant and revision. The deployer also checks enabled,
source coordinates and the credential under the admission mutex. A change that wins first
refuses a stale delivery; a job that wins first stays admitted. Disable is not Stop, and
re-enabling the same value is not a replay barrier. The row revision is conservative: unrelated
application edits can require a new confirmation. See the [auto-deploy guide](../guides/agent-api/apps.md#auto-deploy)
for the protected workflow. Krill does not configure GitHub or CI.

**Same-tag re-pull fix:** `Engine.ResolveDigest` (registry `DistributionInspect`, no pull) pins image apps to `repo@sha256:…` in the deployer so a redeploy of an unchanged tag (`:latest`) actually pulls the new image (best-effort: `slog.Warn` + plain-tag fallback on error). Deferred: OAuth/GitHub App, repo/branch picker, auto-creating the webhook in GitHub, native GHCR `registry_package`, coalescing rapid pushes. See `docs/superpowers/specs/2026-06-20-krill-phase6-github-autodeploy-design.md`.

## App volumes/mounts + backup/restore

`app_volumes` table (migration 000018) + the Settings → Volumes section (`?tab=settings#s-vol`, admin); the deployer carries `Mounts` into `buildSpec` (fixes drift mount-loss on redeploy) and volumes are cleaned up on app/env/project delete. `docker.VolumeArchive`/`VolumeRestore` run a pinned-digest busybox sidecar (root, no network, ro archive) to tar a named volume → `volume_backups` + `internal/volume.VolumeService` (backup→gzip→S3 with count retention; restore quiesces the app first). A second `backup.Scheduler` drives cron; handlers are admin-gated with IDOR + cross-org destination checks. The live archive/restore path is verified on a real host (backup+restore round-trip of prod Readeck → MinIO).

Volume schedules use the [tenant backup schedule contract](databases.md#tenant-schedule-policy-krl-083),
including the shared run/restore admission slot and a verified version requirement for retention.
Saving, pausing or removing a schedule does not change the mounted data or existing archives.

Archive, restore and chown inspect the exact BusyBox `tag@digest` on the selected node. Docker 28.5.2 can omit that reference from a filtered image list even when it is usable offline. Only a not-found result triggers a pull by digest; `ensureImageOn` checks the pull stream and inspects the same reference again before starting the sidecar.

## Pitfalls

### Changing `UpdateConfig.Order` itself takes effect in the very rollout that changes it, not the next one

**Changing `UpdateConfig.Order` itself takes effect in the very rollout that changes it, not the next one** — verified empirically (`internal/docker.TestUpdateOrderChangeAppliesInSameRollout`, `-tags=integration`): a service redeployed from a start-first spec to a stop-first spec in one `ServiceDeploy` call stops the old task before starting the new one for THAT deploy, not just for deploys after it. Nothing in the docker/swarm client API documents this either way, so it isn't safe to assume — this is what makes "an existing DB instance protects itself at its next deploy" (see [Stateful services](databases.md#stateful-services--engine-drivers)) true without an extra scale-to-zero step.

### A volume restore REPLACES the volume's contents

*(2026-08-05)*

`VolumeRestore` clears the mount point (dotfiles included) before extracting, because `tar -x` alone only overwrites paths present in the archive — anything created after the backup used to survive, silently merging two points in time. Callers already quiesce the app first. Verified on real Docker by `TestVolumeRestoreReplacesExistingContent` (`-tags=integration`).
