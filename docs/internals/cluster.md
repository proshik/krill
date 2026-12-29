# Cluster, topology and monitoring

Worker nodes and placement, node-aware exec, the topology map, the environment canvas (systems), and cluster-wide monitoring.

## Multi-server (cluster)

Stage 1+2 merged to master, live-checked on 2 nodes. **Model: 1 control-plane Krill + N worker nodes** (NOT N installs). Engine swarm methods (`Nodes`/`NodeSetAvailability`/`NodeRemove`/`SwarmWorkerToken`/`ServiceTasks`/`NodeSetLabel`/`NodeDeleteLabel`); `cluster_nodes` table (migration 000022; SSH access, key `secret.Enc`) is a **global** (NOT org-scoped) infra resource gated by **`RequireInstanceAdmin`** (`users.is_admin`), NOT org-scoped RoleAdmin — see [the instance-operator rule](security.md#instance-operator-vs-org-admin-security-critical); `internal/cluster` SSH-joins workers (`docker swarm join`, accept-new host-key); the Nodes page (list + add-by-SSH / drain / remove) is instance-admin-only (non-operators get 404) + `KRILL_ADVERTISE_ADDR`; the control-plane node is guarded from drain/remove. Placement (migration 000023 `applications.placement_mode`/`placement_nodes`, `postgres_dbs`/`redis_dbs.node_hostname` at the time — carried forward as `db_instances.node_hostname` by migration 000029; migration 000024 node labels): `ServiceSpec.Global`/`SpreadNodeID` in `buildSwarmSpec`; any/pin/global modes reconciled via `krill.place.<appID>` labels; a DB instance pins to a chosen node (`node.hostname==X`, node-local volume, apps reach it over overlay DNS). Deferred: stateful HA/replication, HA control-plane, network storage, per-replica hard pin.

## Application placement

`api.PlacementChange.Save` validates and stores the mode and Swarm IDs for the
panel and [Agent API](agent-api.md#application-placement-krl-070). The IDs are
not worker display names. The panel drops departed IDs with a warning but keeps
present members under maintenance and ignores checkboxes for `any`. The API
requires the entire selection to be ready and active. Neither
allows empty `pin` or `global`. Switching to `any` checks owned volumes against
both the Swarm membership and registered workers. The add-volume and edit-owner
forms and the volume API take `AppPlacement` before checking the current app.
`CheckVolumePlacement` uses **all** Swarm members, including unregistered and
unavailable ones, or any registered worker. Without explicit placement a missing
engine, empty list or failed discovery cannot establish single-node safety.
Clearing the owner does not depend on discovery.

`reconcilePlacementLabels` runs after persistence, still under `AppPlacement`.
Re-list nodes; clear only `krill.place.<appID>` on unselected nodes, including
unavailable ones. If any removal fails, skip additions to avoid widening the
eligible set. Otherwise set `1` on each selected node still eligible. A list
failure (even for `any`), missing target or failed operation gives `partial`.
Successful operations include idempotent no-ops. These are acknowledgements,
not a second independent read of labels. A fresh conditional save repairs drift.
Direct `deleteApp` uses the same clearing pass without blocking deletion on a
Docker error. This is not a cleanup guarantee for project or environment cascades.

## Topology (visual cluster map)

a read-only, org-scoped page (`RequireRole(RoleAdmin)`, NOT `RequireInstanceAdmin` — it only ever exposes the org's own apps/DB instances/links) at `/orgs/{id}/topology` (+ `/topology/data` JSON) draws node lanes (control-plane + workers from `engine.Nodes`) holding the org's apps and DB instances by actual placement, resolved via the new `docker.Engine.Tasks` method (one `ServiceList`+`NodeList`+`TaskList` sweep for every service's node, instead of a per-service `ServiceTasks` call). Logical databases render as chips inside their Postgres instance's box; `app_db_links` draw as colored threads (color = target engine Postgres/Redis; a cross-node thread — app and DB on different nodes — renders thicker + dashed). **v2** (2026-07-05) adds: an **Ingress lane** (Internet → the `krill-traefik` gateway service → exposed app, edge labelled with the domain from `ListDomainsByApplication`), directional arrows (SVG markers) on every edge, connection **detection from raw `env_text` DSNs** (`topology.DetectEnvLinks` scans each app's parsed env for `<db_instance_app_name>:5432`/`:6379`, matching down to the logical database when a `/<db_name>` suffix is present) alongside the modeled `app_db_links` (deduped — a modeled link wins over a detected one to the same target), and collapsing of multiple per-field links from one app to the same DB into a single thread. Pure `internal/topology` package (`Build`, `DetectEnvLinks`, graph types `Graph`/`GNode`/`GService`/`GDB`/`GLink`) — no DB/docker access itself, fed by a thin adapter in `internal/server/topology_handlers.go`. **No migration, no new SQL query** (v2 only adds an exported `traefik.ServiceName` const, replacing an inline literal). Since the 2026-11-22 UI redesign the page is drawn on the server from the same graph (`topoView` in `topology_handlers.go`: an ingress lane, one lane per node, cards with `data-to`/`data-detected`, a `?project=` filter) and the client only draws the wires (`mountWiredMap` in `app.js`, shared with the canvas and the nodes page); `/topology/data` still serves the JSON. A wire's colour is the engine family of the server it reaches (`data-engine` on the server card, `krillEngineFamily` in `app.js`: `w-pg` Postgres, `w-redis` Redis/Valkey/DragonFly, `w-s3` MinIO), while its line style keeps the relation (solid same node `w-link`, dashed other node `w-cross`, dotted found in variables `w-detected`; ingress unchanged); the environment canvas shares `mountWiredMap` and colours its wires the same way (2026-11-27). Lane order is Docker's node order, so a lane can sit between the ingress lane and the apps it routes to (msk, v0.13.3: the gateway's wires ran under a database server's lane and seemed to leave its card); `routeAround` (`app.js`, 2026-11-25) sends any wire whose plain curve would enter a third lane through the gutter beside its own lane, along the gap above the target's row and down the gutter beside the target lane, database wires 6px apart from gateway ones. See `docs/superpowers/specs/2026-07-04-krill-topology-graph-design.md` / `docs/superpowers/plans/2026-07-04-krill-topology-graph.md` (v1) and `docs/superpowers/specs/2026-07-05-krill-topology-v2-ingress-design.md` / `docs/superpowers/plans/2026-07-05-krill-topology-v2-ingress.md` (v2).

Only instance operators get links from topology or firewall to `/orgs/{id}/nodes#swarm-<Swarm ID>`. A firewall check key identifies a local record, not a lane: match registered workers to the live snapshot by `SwarmNodeID`. Link the control plane only when there is exactly one manager; the leader is not necessarily local. A failed snapshot leaves the names as text. `krillFragment` scrolls to and highlights the lane; legacy `#node-<name>` works only for one exact display-name match.

## Systems

*(2026-11-06)*

env-scoped `systems` + `system_members` (migration 000058; `application_id` is the key, so one system per app; both FKs CASCADE, so deleting a system or an app only drops membership). The environment page builds `topology.BuildEnvView` (pure, `internal/topology/env.go`) from a thin adapter (`Server.envView`, `internal/server/system_handlers.go`): modeled DB links, bucket links and `DetectEnvLinks` DSN detection (detected uses are marked, a modeled link wins), and `CountResourcesByInstance` for the "shared" flag (a resource is shared when used outside the system or its server hosts other databases/buckets). Since the 2026-11-22 UI redesign the environment page is a canvas: `topology.LayoutCanvas` (pure, `internal/topology/canvas.go`) places each system as a framed group (apps left, the resources they use right) and everything else in a "not in a system" group; `Server.canvasFor` (`internal/server/env_pages.go`) turns that into cards placed on the nodes their tasks run on, and `mountWiredMap` in `app.js` draws the links (dashed for `AppView.Detected`), the node filter, zoom and pan. App and logical-database cards keep the `cs-app-<id>`/`cs-ldb-<id>` state ids, so the `envStatuses` OOB refresh (polled every 10s) still works. Systems are managed on the environment's settings page. See `docs/guides/systems.md`.

The environment canvas uses 320px cards, a 136px row step, 800px two-column frames and a 368px side column. `Canvas.NextSlot` positions either the creation preview or a single notice after the loose cards or beside the systems. `mountWiredMap` accounts for wrapped names and includes the slot in fit bounds, but does not reset a manual pan or zoom on a status refresh. Wires sit above the group and lane fills, below the cards and outside pointer hit testing. Engine and relation still determine the normal stroke; the highlighted canvas stroke is 2.6px.

`Server.canvasFor` passes only this environment's application IDs to `ListLatestDeploymentFailures`. It checks each app's newest attempt (`started_at DESC, id DESC`) before filtering failures, returning only the app ID and end time (start time if missing). Every failed head gets a marker, even for an online app. The latest by event time then deployment ID gets a link, with clone review taking priority. The initial render and 10s poll use the same data; retries and successes replace stale indicators with empty slots. See [UI](ui.md#signals-across-the-panel).

`CanvasRefresh` renders card keys in sorted order so Go map iteration never triggers a spurious update. The 10s poll still checks ownership and recomputes the snapshot. A matching `X-Krill-Canvas` from `#canvas-live` returns 204 without touching the map. If the sheet's newer read shows a pending dot on a card the bulk read marked `NotRunning`, `initialCanvasPart` leaves the marker present but unversioned: the first poll must actually clear the dot before the browser acknowledges that snapshot. The sheet's `deploy-live` still describes the visible dot. After a changed OOB batch, `krillSettle` refreshes the existing plane once. Fit measures card and slot heights before writing shifts; wire drawing builds a detached SVG fragment and replaces the paths together. The canvas can clear, but never set, an app's pending dot. The deployments poll also writes this slot; see [DOM versions](ui.md#dom-versions-and-polling).

Search links to the canvas group by `#system-<ID>`. When history restores the same URL without that fragment, refit the tall canvas after removing the old selection. Empty systems still have groups. With no cards, `canvasFor` omits node filters from both the page and `CanvasRefresh`; sending counts without their `cn-*` targets breaks a full OOB refresh. Both renders retain clone notices, but only editors can follow them to environment settings.

### Stock systems API (KRL-089)

`AgentSystems` returns a single snapshot of groups (including empty groups),
application IDs and membership. The revision is a digest of that canonical view,
not a Swarm state or a credential. `ChangeSystems` checks the live token and both
roles after the gateway wait, locks the project and environment before application
rows, checks expiry after waits, and compares the revision before writing. Panel
writes keep cookie/RBAC and their existing behavior, but take the same database
locks; removal addresses the actual `(application_id, system_id)` pair. Group
deletion uses only the membership cascade. Application inserts and deletion serialize
with the environment and application row locks respectively.

`AgentTopology` builds separate arrays in a single tenant-scoped SQL snapshot.
The Go projection builds modeled and detected edges before returning an allowlisted
DTO; the API does not serialize the panel graph with its domain or hostname labels.
DSN detection matches connection URI host, port and database path, not substrings
or query values. PostgreSQL URIs without an exact in-scope database produce no
server fallback. Only selected services are observed. Actual uses current `running`
tasks, regardless of their desired state; a timeout, unavailable source or truncated
history leaves `actual.known` false. Desired constraints are separate. A server pin
retains an opaque `desired.target` even if live resolution to `desired.nodes` fails.
See [workspace access and modes](agent-api/workspace.md#systems-and-topology).

## Monitoring

Projects shows operators a read-only cluster table with one link to Nodes. A stale sample or missing capacity shows a dash instead of the affected percentage; a measured zero stays `0%`. On Monitoring, changing range cancels the previous fetch. Keep the node buttons when the list is unchanged so a poll does not steal focus. On history restore, remount from the pressed range and node buttons, not a serialized mounted flag.

The [stock workspace catalog](agent-api/workspace.md#workspace-catalog-krl-087) is
separate from the Projects panel and the organization topology: it reports stored
app status counts, never nodes, live observations or placement, even for an operator.

The [operator API](agent-api/monitoring.md) reads the same samples, not the panel cache.
`metrics.Freshness` and `metrics.BucketCount` are shared with the panel. For a node or service
group, sum the latest fresh value per `(node, component)` for the snapshot and sum **per-component
means** for each history bucket. These are component estimates, not per-replica accounting: the
sampler may store several containers under one service key. The API uses the database clock,
which stamps the samples. The panel uses the host clock and caches by organization, range and
locale; compare stable samples away from bucket boundaries. The API reports an unlisted node
while its samples are in range, even after its capacity was pruned. A listed node without a
fresh sample has no current usage; capacity is last-known, not a heartbeat.

*(Phase 7 + cluster-wide)*

**instance-admin-only** CPU/memory page (`/orgs/{id}/monitoring`, sidebar entry; the host-/cluster-wide view spans every tenant, so it is gated by `RequireInstanceAdmin` — NOT org-scoped RoleAdmin — and the sidebar/tab links show only for instance operators; non-operators get 404), now **cluster-wide**. A `metrics.Sampler` (`internal/metrics`) samples every `KRILL_METRICS_INTERVAL` into `metric_samples` (each row tagged with its `node`), pruned after `KRILL_METRICS_RETENTION`. The sampler drives a `metrics.ClusterSource` that collects the **control-plane node** (local daemon) plus **every `cluster_nodes` worker** in parallel: per worker it `cluster.DialVerified`s the stored SSH creds and forwards the remote `unix:///var/run/docker.sock` into a `docker.NewRemoteStats` client, reusing the same `statsCollector` (CPU% via `cpuPercent`, working-set memory; a per-connection `CPUCache` keyed by container ID — one per node so identical IDs don't mix). Each worker runs under `KRILL_METRICS_NODE_TIMEOUT`; an unreachable worker is warn-logged and skipped (the tick and other nodes proceed; the node renders **stale**). Per-node capacity (NCPU/MemTotal) is upserted into the `node_capacity` table each tick so `/monitoring/data` needs no SSH. `/monitoring/data?range=1h|6h|24h` returns a **per-node summary array** (`node`, cpu%, mem used/total, ncpu, containers, stale) + per-component series/rows tagged with `node` (series keyed by `(node, component)`), bucketed onto a shared grid (`metrics.GridTimes`/`BucketAvg`, nil = gap) and grouped by `metrics.Classify` (control/infra/app/db). The control-plane node is labelled `"control-plane"` (a friendly, stable name set in `cmd/krill/main.go`, matching the rest of the UI) rather than its raw Swarm hostname; workers use their `cluster_nodes.name` (e.g. `worker-1`). Each tick the sampler also `PruneCapacityExcept`s — dropping `node_capacity` for nodes no longer in the cluster (renamed/removed) so they stop showing as stale phantoms, while a still-listed-but-down worker stays (and renders stale). The client island `mountMonitoring` (`.mon`) draws CPU and memory per node as SVG lines (the components' series summed per node, as % of the node), a column per node with its containers (rows of the org's own apps and servers link to them via `monRow.Href`), and a node switch that filters both; uPlot is gone. The 10s poll timer is `window.__krillMonTimer`, cleared by `krillEnhance` on nav. The live `docker stats` path (local + SSH-tunnelled) is verified on a real host (no Swarm/SSH in unit tests). Migration `000027` adds `metric_samples.node` + `node_capacity`. See `docs/superpowers/specs/2026-06-08-krill-phase7-metrics-design.md` + `docs/superpowers/specs/2026-06-21-krill-cluster-monitoring-design.md`.

## Pitfalls

### Exec operations (logical-DB provisioning, pg_dump backups, restore, web terminal) are node-aware

`Engine.Exec` and `ExecInteractive` locate the running task's node (`runningContainerID` → NodeID) and via an injectable `RemoteClientProvider` (wired in `cmd/krill/main.go`) select the docker client: local for control-plane, or remote via SSH tunnel to a worker's docker socket (`docker.NewRemoteClient` + `cluster.DialVerified`, lookup `cluster_nodes` by `swarm_node_id`). `cluster_nodes` holds only workers → a non-worker task = control-plane = local. Provider nil (tests / single-node) → always local. `ServiceLogs` already worked cross-node (Swarm API, not exec). **Docker-client opt-order gotcha (bit us on the live 3-node cluster):** in `NewRemoteClient`/`NewRemoteStats`, `client.WithHost("unix://…")` MUST come BEFORE `client.WithDialContext(dial)`. `WithHost` for a unix host calls `sockets.ConfigureTransport`, which OVERWRITES `transport.DialContext` with a local-socket dialer — so if `WithDialContext` runs first, the tunnel dialer is silently clobbered and the "remote" client talks to the LOCAL daemon (symptom: worker exec fails "No such container", and cluster monitoring silently reported the manager's stats as the worker's). Set the tunnel dialer LAST.
