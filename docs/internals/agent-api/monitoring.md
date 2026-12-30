# Status, monitoring and telemetry

[Matrix key and mode definitions](../agent-api-coverage.md) · [REST, MCP and CLI guide](../../guides/agent-api/monitoring.md)

`AppStatus` attributes recent samples to tasks on a best-effort basis. The panel’s monitoring query spans tenants; its organization-specific labels are not an authorization filter. Never infer collector health from one application sample.

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| Inspect app and recent tasks | `GET A/`, `GET A/status` | `GET /apps/{ref}` | `krill_app_status` | `status` | read | SF | Covered: health and usage are best effort; unknown is not zero. |
| Cluster summary, node and service breakdown | `GET O/monitoring`, `GET O/monitoring/data` | `GET /monitoring` | `krill_monitoring` | `monitoring` | operator | S | Covered: cluster-wide aggregates only, optional bounded history; no tenant or component labels. |
| Node agent and collector status, targets and controls | `GET O/observability`, `POST O/observability`, `POST O/observability/check`, `POST O/observability/enable`, `POST O/observability/disable` | — | — | — | — | S | Gap [KRL-097] (observability): no credentials or arbitrary probes. |
| App metrics, endpoints and token rotation | `GET A/metrics/status`, `POST A/metrics/enable`, `POST A/metrics/disable`, `POST A/metrics/endpoints`, `POST A/metrics/endpoints/{epID}/delete`, `POST A/metrics/token-env`, `POST A/metrics/token/rotate` | — | — | — | — | S | Gap [KRL-098] (app_metrics): health and usage are not scrape status. |
| Read ordinary Telegram policy | `GET O/notifications` | `GET /notifications` | `krill_notifications` | `notifications status` | read | S | Covered: live org admin/owner only; no credentials, destination or infrastructure. |
| Read safe digest readiness | `GET O/notifications` | `GET /notifications/preview` | `krill_notification_preview` | `notifications preview` | read | S | Covered: live org admin/owner only; no destination, message body or infrastructure. |
| Save ordinary Telegram policy | `POST O/notifications` | `PUT /notifications` | `krill_set_notifications` | `notifications save` | operator | S | Covered: API requires live org admin/owner and instance admin; panel requires live org admin/owner. Full policy and expected revision; no credential or infrastructure changes. |
| Read Telegram infrastructure settings | `GET O/notifications` | `GET /notifications/infrastructure` | — | `notifications infrastructure` | operator | S | Exception: no MCP; infrastructure data requires both live roles on every surface. |
| Save Telegram infrastructure settings | `POST O/notifications/infrastructure` | `PUT /notifications/infrastructure` | — | `notifications save-infrastructure` | operator | S | Exception: no MCP; both live roles required. First enable requires separate protected confirmation at the saved destination. |
| Prepare a protected Telegram operation | `POST O/notifications/prepare/{kind}` | `POST /notifications/prepare` | — | `notifications pair`, `notifications enable-infrastructure`, `notifications test`, `notifications digest`, `notifications infrastructure-digest` | operator | S | Exception: no MCP; verified HTTPS and private input only. API requires both live roles; panel requires live org admin/owner and, for infrastructure, instance admin. Preparation never delivers. |
| Confirm a protected Telegram operation | `POST O/notifications/confirm/{kind}` | `POST /notifications/confirm` | — | `notifications pair`, `notifications enable-infrastructure`, `notifications test`, `notifications digest`, `notifications infrastructure-digest` | operator | S | Exception: no MCP; same HTTPS and role checks as prepare. No replay after admission. |
| Read a Telegram operation receipt | `GET O/notifications/operations/{receiptID}` | `GET /notifications/operations/{receiptID}` | — | `notifications receipt` | operator | S | Exception: no MCP; verified HTTPS and receipt ownership required. API requires both live roles; panel requires live org admin/owner and, for infrastructure, instance admin. |

## Cluster monitoring

`Service.Monitoring` checks `CanOperateLink` (operator level and both live roles)
before looking up any cluster data. `runAgentTool` uses the identity of this POST,
not the MCP session opener. Only the stock diagnostics registrations include this
read; disabled, fixed and return-only servers must not expose it. No response
cache or Docker calls. `configureStockDiagnostics` supplies the interval and the
sampler's in-memory self component key.

The optional `range` is exact: `1h`, `6h`, `24h`; omission means snapshot only.
The service reads a single read-only repeatable-read snapshot with a 15-second
deadline. `MonitoringInventory` captures database time and keys, not connection
details. Refuse a worker named `control-plane`: the sampler uses that same key
for the manager, so neither capacity nor usage is attributable.
`metrics.Classify` uses **all** current app and DB keys; no raw key or tenant
label crosses the wire. A deleted service can fall back to a generic group.
`MonitoringLatest` and `MonitoringBuckets` use a common exclusive upper bound;
see [aggregation](../cluster.md#monitoring). At most 64 nodes and 240 buckets
per series; each component query reads one extra row beyond 100,000 to detect
overflow and refuse partial sums. `TestKrillCLIMonitoring` compares wire JSON,
Projects, Monitoring and access loss; `TestMonitoringBoundsAndFreshness` pins
both window edges and the freshness cutoff using PostgreSQL transaction time.

## Telegram notifications

The stock operations resolve exactly one Telegram channel in the caller's org.
Reads require a known token level and live org admin/owner. A stock policy write
or any infrastructure/privileged operation requires the two live roles on an
`operator` token; even existing `write` and `provision` tokens are read-only here.
The protected REST protocol accepts `kind`, `revision` and `chat_id` at prepare;
only `pair` also takes `bot_token`. Supported kinds: `pair`,
`enable-infrastructure`, `test`, `digest`, `infrastructure-digest`. Confirm takes
only the prepared `id`, `kind` and `revision`. Infrastructure, exact previews and
receipts never enter the MCP protocol. Insufficient permission is forbidden
before the lookup; a foreign operation reference is not found. See
[manual delivery](../operations.md#notification-controls-and-manual-delivery).

[KRL-097]: ../../../tasks/KRL-097-observability-controls-api.md
[KRL-098]: ../../../tasks/KRL-098-app-metrics-api.md
[KRL-099]: ../../../tasks/KRL-099-notification-controls-api.md
