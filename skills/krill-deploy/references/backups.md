# Backups

Use `krill_list_backups` or `backups --app APP` for tenant schedules. Verify
kind, target, retention and ID. A manual run can prune old objects. Confirm
before calling `krill_backup_now` or `backups run KIND ID --wait`. Compare
`started_at` with `last_run_at`; a later run is not this run's result.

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
