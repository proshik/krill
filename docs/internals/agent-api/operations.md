# Instance operations

[Matrix key and mode definitions](../agent-api-coverage.md) · [REST, MCP and CLI guide](../../guides/agent-api/operations.md)

Update operations use `api.Updates`, not the app deployer. Operator rights are checked on each request. A reachable panel page in fixed ingress does not make its stock API available.

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| Inspect Krill version and blockers | `GET O/updates`, `GET O/updates/status` | `GET /updates` | `krill_update_status` | `update status` | operator | S | Covered: cached; use blockers, not UI hints or last-job text. |
| Refresh release | `POST O/updates/check` | `POST /updates/check` | `krill_update_check` | `update check` | operator | S | Covered: once per minute; newer need not be installable. |
| Install checked latest | `POST O/updates/install` | `POST /updates/install` | `krill_update_install` | `update install` | operator | S | Covered: exact tag and UUID; no installer bypass. |
| Roll back Krill | `POST O/updates/rollback` | `POST /updates/rollback` | `krill_update_rollback` | `update rollback` | operator | S | Covered: previous tag and UUID. |
| Inspect exact update receipt | — | `GET /updates/operations/{id}` | `krill_update_operation` | `update operation` | operator | S | Exception: caller UUID, not the last UI job. Require confirmed; unknown is inconclusive. |
| Nodes, tasks, checks, MTU, labels, availability, join/remove | `GET O/nodes`, `POST O/nodes`, `POST O/nodes/{nodeID}/availability`, `POST O/nodes/{nodeID}/label`, `POST O/nodes/{nodeID}/remove` | — | — | — | — | S | Gap [KRL-093] (nodes): no arbitrary SSH, key return, forced removal or manager drain. |
| Firewall status, lockdown, confirm and reopen | `GET O/firewall`, `POST O/firewall/lockdown`, `POST O/firewall/confirm`, `POST O/firewall/open` | — | — | — | — | S | Gap [KRL-094] (firewall): retain dead-man switch and fresh connection proof. |
| Inspect panel domain | `GET O/panel-domain` | — | — | — | — | SF | Gap [KRL-095] (panel_domain): operator view. |
| Set, confirm, restrict or disable panel domain; direct port | `POST O/panel-domain`, `POST O/panel-domain/confirm`, `POST O/panel-domain/disable`, `POST O/panel-domain/allowed-ips`, `POST O/panel-domain/hsts`, `POST O/panel-domain/direct-port/close`, `POST O/panel-domain/direct-port/confirm`, `POST O/panel-domain/direct-port/open`, `POST O/panel-domain/direct-port/record` | — | — | — | — | S | Gap [KRL-095] (panel_domain): domain and direct-port proofs are distinct. |

[KRL-093]: ../../../tasks/KRL-093-cluster-nodes-api.md
[KRL-094]: ../../../tasks/KRL-094-firewall-controls-api.md
[KRL-095]: ../../../tasks/KRL-095-panel-domain-api.md
