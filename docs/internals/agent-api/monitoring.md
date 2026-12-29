# Status, monitoring and telemetry

[Matrix key and mode definitions](../agent-api-coverage.md) · [REST, MCP and CLI guide](../../guides/agent-api/monitoring.md)

`AppStatus` attributes recent samples to tasks on a best-effort basis. The panel’s monitoring query spans tenants; its organization-specific labels are not an authorization filter. Never infer collector health from one application sample.

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| Inspect app and recent tasks | `GET A/`, `GET A/status` | `GET /apps/{ref}` | `krill_app_status` | `status` | read | SF | Covered: health and usage are best effort; unknown is not zero. |
| Cluster summary, node and service breakdown | `GET O/monitoring`, `GET O/monitoring/data` | — | — | — | — | S | Gap [KRL-096] (monitoring): app usage is not operator monitoring. |
| Node agent and collector status, targets and controls | `GET O/observability`, `POST O/observability`, `POST O/observability/check`, `POST O/observability/enable`, `POST O/observability/disable` | — | — | — | — | S | Gap [KRL-097] (observability): no credentials or arbitrary probes. |
| App metrics, endpoints and token rotation | `GET A/metrics/status`, `POST A/metrics/enable`, `POST A/metrics/disable`, `POST A/metrics/endpoints`, `POST A/metrics/endpoints/{epID}/delete`, `POST A/metrics/token-env`, `POST A/metrics/token/rotate` | — | — | — | — | S | Gap [KRL-098] (app_metrics): health and usage are not scrape status. |
| Telegram settings, events, thresholds, digest and test | `GET O/notifications`, `POST O/notifications`, `POST O/notifications/test`, `POST O/notifications/digest` | — | — | — | — | S | Gap [KRL-099] (notifications): org admin with operator-only infrastructure data and switches. |

[KRL-096]: ../../../tasks/KRL-096-cluster-monitoring-api.md
[KRL-097]: ../../../tasks/KRL-097-observability-controls-api.md
[KRL-098]: ../../../tasks/KRL-098-app-metrics-api.md
[KRL-099]: ../../../tasks/KRL-099-notification-controls-api.md
