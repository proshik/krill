# Tenant and instance backups

For an application, compare `GET /api/v1/backups?app=ID`, `krill_list_backups`
with `app`, and `krill-cli -c NAME --json backups --app ID`. Pick the kind and ID
from the same entry. `backups run KIND ID --wait` starts a real run with retention;
check that the result belongs to its `started_at`, not a later run.

For Krill's own state use the [operator contract](../../internals/agent-api.md#instance-state-backups-krl-054).
`state-backup status` reports readiness. Add the original UUID to check one run.
Stored does not mean tested for restore.

[Actions, access and modes](../../internals/agent-api/backups.md) · [API setup](../agent-api.md) · [CLI setup](../krill-cli.md)
