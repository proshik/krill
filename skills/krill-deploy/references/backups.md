# Backups

Use `krill_list_backups` or `backups --app APP` for tenant schedules. Verify
kind, target, retention and ID. A manual run can prune old objects. Confirm
before calling `krill_backup_now` or `backups run KIND ID --wait`. Compare
`started_at` with `last_run_at`; a later run is not this run's result.

For organization S3 storage, use `krill_list_backup_destinations`,
`krill_get_backup_destination`, or `backups destinations list/show` for safe
metadata and schedule counts. Preview or deletion requires a live `operator` with
organization admin/owner and instance admin rights. The organization owner must
personally use `krill-cli --context NAME backups destinations create` with public
`--name`, `--endpoint`, `--region` and `--bucket` values and a saved HTTPS context.
The CLI previews the target before prompting; stay out of the terminal and never
ask for the pair. Never paste keys in the model or any tool arguments. A successful
`HeadBucket` does not establish object permissions or restore. Confirm the exact
ID and revision for deletion, which refuses any schedule reference and does not
remove objects. After an unknown result, reread the unique name and ID; do not
retry the write automatically. This is not instance state backup storage.

For instance state, use `krill_state_backup_overview` or `state-backup status`
with a live org admin/owner and instance admin on an `operator` token. Inspect
schedule, last success and safe history without reading storage paths or keys.
Use the current revision for `state-backup settings`, `pause` or `resume`;
pausing requires explicit approval to skip the pre-update snapshot. Manual
runs still work while paused. Keep the original UUID for a run and never
substitute a different snapshot for an unknown result.

To change a target or recipient, preview the public intent if needed, then
have the operator personally complete `krill-cli --context NAME state-backup
target` in a trusted, unrecorded terminal with a saved HTTPS context. Never
request key material in chat, collect it in tool arguments, run the interactive
command on the operator's behalf, or route around `protected_input_required`.
Do not replay a settings write when its result is unknown; check the revision
and saved state first. Stored does not prove a successful restore. Never download
backup data into a model.

[Context, approval and secret handling](../SKILL.md#four-rules)

For tenant schedule policy, use a live `operator` in stock Krill. Start with
`krill_get_backup_schedule` or `krill-cli backups schedules show KIND ID` for a
saved schedule. Use `krill_preview_backup_schedule` or `backups schedules preview`
(JSON stdin); review its exact target, effective scope, retained-copy count and
action before confirming. Select an existing destination; never pass S3
credentials to schedule tools. Use the corresponding `krill_create_backup_schedule`,
`krill_set_backup_schedule_enabled` or `krill_delete_backup_schedule` only with
that preview's `operation_id`, `confirmation`, and `policy_hash`. CLI apply reads the complete preview from stdin;
`backups schedules delete ID` also requires the exact confirmed schedule ID.
Neither creating nor removing configuration runs a backup or deletes objects.
For an unknown apply, use `krill_backup_schedule_operation` or
`backups schedules operation ID`, never an automatic resubmission. `pending`
means saved policy with unconfirmed scheduler state. Read retention before
manual runs, including paused/off. Existing legacy schedules do not prune old copies.
New schedules need S3 versioning and permission to delete specific versions for cleanup.
Monitor storage growth if cleanup is unavailable.
