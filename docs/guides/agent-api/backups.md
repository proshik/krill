# Tenant and instance backups

For an application, compare `GET /api/v1/backups?app=ID`, `krill_list_backups`
with `app`, and `krill-cli -c NAME --json backups --app ID`. Pick the kind and ID
from the same entry. `backups run KIND ID --wait` starts a real run with retention;
check that the result belongs to its `started_at`, not a later run.

For Krill's own state use the [operator contract](../../internals/agent-api.md#instance-state-backups-krl-054).
`state-backup status --json` reports the schedule, next scheduled run, revision,
last success and safe history. Add the original UUID to check one run. A stored
result does not mean tested for restore.

Use the current revision for `state-backup settings --revision REV --schedule '0 3 * * *' --retention 14`,
`state-backup pause --revision REV --confirm-skip-snapshot`, or `state-backup resume --revision REV`.
Pausing skips the next install's pre-update snapshot and timed runs, not manual
UUID runs. `settings` and `target` accept `--retention` once, in decimal.
A stale revision requires re-reading and reviewing. Exit 4 after a write means
the outcome could not be confirmed; check the saved state before another write.

To replace the destination, the **human operator** runs `krill-cli --context NAME
state-backup target --endpoint HTTPS_ORIGIN --bucket BUCKET --prefix PREFIX
--recipient PUBLIC_AGE_RECIPIENT --region REGION --schedule off --retention 14`
in a trusted, unrecorded foreground terminal. Review the normalized target and
revision, type `confirm`, then enter both keys at the hidden prompts. An empty
endpoint selects AWS. Do not give the CLI an override, redirect its streams, or
supply credentials as flags, environment variables, or to a model. The saved
context must point to an HTTPS server (direct TLS or the authenticated Krill
gateway). If protected input is unavailable, there is no credential-bearing
fallback through MCP or the ordinary settings API. A changed recipient requires
a different bucket or prefix; keep the old private key off Krill.

[Actions, access and modes](../../internals/agent-api/backups.md) · [API setup](../agent-api.md) · [CLI setup](../krill-cli.md)
