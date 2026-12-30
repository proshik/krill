# Status and monitoring

Read `krill_app_status` or `krill-cli -c CONTEXT --json status APP`. Separate
desired replicas, actual task states, health and available samples. Never turn
missing CPU or memory into zero. Check the deployment ID and time before attributing
a failure to the current release.

For **cluster-wide** CPU and memory, confirm the installation and permission to
read across tenants. On stock Krill with Agent API enabled, use `krill_monitoring {}`
for the summary or `krill_monitoring {"range":"1h"}` for history. Equivalents:
`GET /api/v1/monitoring?range=1h` and `krill-cli -c CONTEXT --json monitoring --range 1h`.
For a summary omit the range. Otherwise supply `1h`, `6h` or `24h` exactly once.
The existing `operator` token must still have both organization admin/owner and
instance admin rights. Stop on `forbidden`; `write` and `provision` are insufficient.
The operation is absent on fixed and return-only ingress. Do not bypass those limits.

Check `scope`, `as_of`, `listed`, `stale` and `last_sample_at` before comparing
nodes or service groups. A `null` current value, capacity or history bucket is not
zero. History is oldest first, at most 240 buckets over `[start, as_of)`. CPU is
percent of one core; compare `cpu_node_pct` and working-set bytes against Monitoring
and Projects for the same node, allowing for panel caching and rounding. Repeating
the read does not collect samples. An oversized report fails rather than dropping
nodes. On `conflict` from a worker named `control-plane`, report that the stored
samples cannot distinguish it from the manager. Do not attribute a group to a
tenant or infer scrape health from usage.

## Telegram notifications

On stock Krill, read `krill_notifications {}` for ordinary policy and
`krill_notification_preview {}` for safe digest readiness, or use
`krill-cli -c CONTEXT --json notifications status` / `notifications preview`.
An existing read-level or higher PAT still needs a live organization admin or
owner. Readiness is not delivery or a Telegram connectivity check.

Only an existing `operator` PAT with both live roles may save ordinary policy.
With approval, pass all current policy fields and the current integer `revision`
to `krill_set_notifications` (drop the read-only `configured`). On `stale_revision`,
read the new policy and review the difference. This write does not change the
bot, destination or infrastructure.

Never ask for the bot token, saved chat ID, private preview or receipt in the
model. Infrastructure, credentials and manual confirmation are not MCP tools.
Direct the operator to their own trusted, unrecorded terminal: `krill-cli --context
CONTEXT notifications pair`, `enable-infrastructure`, `test`, `digest` or
`infrastructure-digest`. `--preview-only` stops before confirmation. After exit 4
or a lost response, only read `notifications receipt` or the settings; never repeat
an uncertain delivery automatically. Do not use fixed or return-only ingress as a
workaround.

[Context, approval and secret handling](../SKILL.md#four-rules)
