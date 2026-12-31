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

## Configure tenant schedules

Use a live operator PAT in stock Krill, including a previously issued one whose
owner still has **both** the organization admin/owner role and instance admin
rights. The panel uses its existing admin/owner cookie and works with Agent API
off. No new write/provision or installed ingress permissions.

Choose `database`, `volume` or `bucket` and the exact source ID (logical database,
app volume or managed bucket). Pick an existing destination in the same org.
The following request is for preview only; send it to `POST /api/v1/backups/schedules/preview`,
`krill_preview_backup_schedule`, or `krill-cli backups schedules preview` on stdin:

```json
{"action":"create","kind":"database","source_id":17,"destination_id":3,"prefix":"daily","retention":7,"preset":"daily"}
```

Use `preset` (`off`, `hourly`, `daily`, `weekly`, `monthly`) **or** `cron` (a
standard five-field cron expression), not both. `off` is manual-only, not a pause.
Retention is 1–1000 copies, not days. An empty prefix must be explicit; the
returned effective scope includes a private-to-the-schedule namespace. Examine the
exact source, destination, scope and consequences before confirming. Preview does
not list objects, test permissions or start any backup.

Send the returned `operation_id`, `confirmation`, and `policy_hash` to `POST /api/v1/backups/schedules`
or `krill_create_backup_schedule`. For CLI, give `backups schedules create` the complete
preview JSON on stdin. It sends no policy fields again and verifies the receipt
against the preview. The confirmation expires after five minutes and is bound to
the caller, target and reviewed policy hash, not proof of human presence. Do not share confirmation data.

For pause, resume or delete, get the saved revision with `backups schedules show KIND ID`
(`GET /api/v1/backups/schedules/{kind}/{resourceID}` or `krill_get_backup_schedule`).
These IDs identify schedules, not sources. Preview `{"action":"enabled","kind":"database","id":9,"enabled":false,"expected_revision":"REV"}`
or `{"action":"delete","kind":"database","id":9,"expected_revision":"REV"}`.
Apply through `PUT .../{kind}/{resourceID}/enabled` or `POST .../{kind}/{resourceID}/delete`
(or `krill_set_backup_schedule_enabled` / `krill_delete_backup_schedule`, which also
take `kind` and `id`). Delete repeats the schedule ID as `confirm_id`. In CLI feed
the complete matching preview to `backups schedules pause`, `resume`, or `delete ID`.
A manual or scheduled run or restore in progress refuses a mutation. Delete
never removes S3 objects.

A 403 is an authorization refusal, 404 is a missing or foreign target, and 409
distinguishes stale intent, storage conflict and busy. Re-read and review, do
not substitute a fresh revision automatically. A saved policy with `scheduler:
pending` has committed, but installing it has not been confirmed; Krill retries
only scheduler reload. The receipt records the original outcome; it is not a
live scheduler health check. For an interrupted or ambiguous apply, read its exact
`operation_id` using `GET .../schedules/operations/{operationID}`,
`krill_backup_schedule_operation` or `backups schedules operation ID`. Do not
automatically resubmit a mutation. A missing receipt is not approval to retry.

Manual runs still use existing `backups run KIND ID --wait` / `krill_backup_now`
and require the existing write grant. Before running, read the retention count:
it applies after successful manual runs even when paused or off. Krill skips
automatic cleanup of legacy scopes without provable ownership; monitor storage
growth. Use a dedicated S3 space with versioning and prefix-isolated permissions
for version-aware cleanup. No credentials or object access are granted here.
