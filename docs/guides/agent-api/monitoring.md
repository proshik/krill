# Monitoring and telemetry

For a single application, use `GET /api/v1/apps/{ref}`, `krill_app_status` or
`krill-cli -c NAME --json status APP`. Compare desired and running replicas, recent
tasks and individual health checks. Missing CPU or memory is not zero. A recent
failure can belong to an older task.

## Cluster CPU and memory

Use an **operator** bearer on stock Krill with the Agent API enabled. The owner
must still be both an organization admin or owner and an instance admin on every
call, including in an open MCP session. Neither `write` nor `provision` suffices.
Fixed ingress and return-only mode do not expose this operation. A direct MCP
call is locked (`ingress_gateway_locked`) on fixed ingress and unknown on return-only.

| Client | Summary | With history |
|---|---|---|
| REST | `GET /api/v1/monitoring` | `GET /api/v1/monitoring?range=6h` |
| MCP | `krill_monitoring {}` | `krill_monitoring {"range":"6h"}` |
| CLI | `krill-cli -c NAME --json monitoring` | `krill-cli -c NAME --json monitoring --range 6h` |

Omit `range` or supply it once as `1h`, `6h` or `24h`. Empty, repeated or unknown
values are invalid, not a request for a full day. REST returns 400 for invalid input
and 403 for insufficient rights; MCP reports `invalid` or `forbidden`; the CLI exits
2 or 6 respectively. A missing route (404) may also mean the API is off.
A registered worker named `control-plane` causes `conflict` (409): its samples
share the manager's key and cannot be separated. Even after renaming the worker,
ignore history from the period when the names collided.

- `scope: cluster` includes **all tenants**. Nodes and their `groups` (`control`,
  `infra`, `app`, `db`, `other`) have a `current` snapshot and `last_sample_at`,
  the latest measurement in the data read, or `null`. Only observed groups appear.
  No collection is triggered. `fresh_since` is three sampler intervals or two
  minutes before `as_of`, whichever spans more time. Times are UTC.
- `cpu_core_pct` uses 100% for one fully busy core. `memory_bytes` is working-set
  memory. A node's `cpu_node_pct` divides current CPU by `ncpu`. Missing or
  nonpositive capacity is `null` per field. `capacity_sampled_at` dates the last
  known capacity, not the usage or the historical machine size.
- `listed` means the control plane or a currently registered worker. An old name
  can still have history. `stale` means no fresh node samples: `current` and
  `cpu_node_pct` are then `null`. A measured zero is a number. A fresh total
  includes only reporting components and does not prove that every service is up.
- With a range, divide `[start, as_of)` into `bucket_count` equal intervals
  (12–240). Each `history` array runs oldest first. A point sums per-component
  averages in that interval; `null` means a gap, including before retention.
  Reports exceeding 64 nodes, 100,000 fresh components or 100,000 component
  buckets fail with `unavailable` rather than returning partial totals.

To verify, compare fresh `cpu_node_pct` and current `memory_bytes` with Monitoring
and the rounded CPU and truncated memory percentage on Projects. Compare the same
nodes and time window, allowing for panel caching and moving boundaries. Compare
node totals, not group totals: the panel only recognizes apps and databases of
the selected organization, whereas the API groups services across all tenants.
This is neither per-replica accounting nor evidence that an external collector
can scrape a service. Keep [application metrics](../metrics.md) separate from
[node collection](../observability.md).

[Actions, access and modes](../../internals/agent-api/monitoring.md) · [API setup](../agent-api.md) · [CLI setup](../krill-cli.md)
