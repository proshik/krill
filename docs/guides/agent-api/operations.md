# Instance operations

Check the installation with `whoami`. An organization owner without instance admin
rights cannot use operator actions. Read `GET /api/v1/updates`, `krill_update_status`
or `krill-cli -c NAME --json update status` before deciding whether to request a check.
A cached latest release need not be installable.

For [update or rollback](../../internals/agent-api.md#instance-updates-krl-053), keep
the exact tag and UUID. After a disconnect, read that operation. A successful page
load or a change in the current version does not confirm that request.

[Actions, access and modes](../../internals/agent-api/operations.md) · [API setup](../agent-api.md) · [CLI setup](../krill-cli.md)
