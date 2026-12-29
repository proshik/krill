# Backups

Use `krill_list_backups` or `backups --app APP` for tenant schedules. Verify
kind, target, retention and ID. A manual run can prune old objects. Confirm
before calling `krill_backup_now` or `backups run KIND ID --wait`. Compare
`started_at` with `last_run_at`; a later run is not this run's result.

For instance state, use `krill_state_backup_overview` or `state-backup status`
with live operator rights. Keep the original UUID for a run. A stored object
does not prove a successful restore. Never download backup data into a model.

[Context, approval and secret handling](../SKILL.md#four-rules)
