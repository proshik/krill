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

## Organization S3 destinations

Use `krill-cli --context NAME --json backups destinations list` and `show ID` to
inspect an organization's destinations. REST `GET /api/v1/backup-destinations` and
`GET /api/v1/backup-destinations/{id}` match `krill_list_backup_destinations` and
`krill_get_backup_destination` (`id` is an exact decimal integer). Counts include
paused schedules. `ready` means the local settings are usable, not that a network
probe just ran or that backups can be restored. No credential fields are returned.

Preview and delete require `operator` with both current organization admin/owner
and instance admin rights, including in open MCP sessions. Existing `write` and
`provision` tokens do not gain writes. A foreign ID is 404 after the access gate.
None of these operations is mounted in fixed or return-only ingress.

An **organization owner** with a live `operator` token personally runs:

```sh
krill-cli --context NAME backups destinations create --name offsite \
  --endpoint https://s3.example.com --region us-east-1 --bucket backups
```

Use a saved HTTPS context and a trusted, unrecorded foreground terminal, without
redirecting its streams or using server/token overrides. An empty endpoint selects
standard AWS. Verify organization, name, origin, region and bucket, then type
`confirm` and enter both keys at the hidden prompts. Do not supply keys as flags,
stdin, environment variables, in MCP arguments or to a model. Preview (`POST
/api/v1/backup-destinations/preview` or `krill_preview_backup_destination`) takes
`name`, `endpoint`, `region`, `bucket` and makes no S3 request. The CLI uses its own
short-lived confirmation, bound to its token and that target, for protected `POST
/api/v1/backup-destinations`. There is no MCP apply. The setup checks `HeadBucket`
only, not `PutObject`, `GetObject`, `DeleteObject` or restore. No record is written
if the check or encryption fails. For the cookie panel, use HTTPS or a trusted
local tunnel.

Delete via `backups destinations delete ID --confirm-id ID --expected-revision REV`,
using the exact revision from `show`. REST `POST /api/v1/backup-destinations/{id}/delete`
takes `confirm_id` and `expected_revision`; MCP `krill_delete_backup_destination`
adds `id`. A reference from any schedule prevents deletion; no S3 object is removed.
After exit 4, reread by name and ID on the same installation to establish what
was saved or removed. Never automatically repeat a credential submission or delete.
An exact creation repeat while the original row and confirmation exist does not
change the keys; other values conflict. A deleted destination needs a new preview.

[Actions, access and modes](../../internals/agent-api/backups.md) · [API setup](../agent-api.md) · [CLI setup](../krill-cli.md)
