# Instance operations

Check both the organization role and instance administrator privilege. A successful
`krill_update_status` or `update status` is not permission to install or roll back.
Follow the [update procedure](../SKILL.md#update-or-roll-back-krill-itself).

If recovery is needed, report the target installation, last known phase and original
UUID to the host operator. Stop remote writes. The operator must verify local service
and rollback state using the installed version’s recovery procedure. Never remove a
pending marker or swap binaries to make the status look healthy.

[Context, approval and secret handling](../SKILL.md#four-rules)
