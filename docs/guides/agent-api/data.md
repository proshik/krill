# Databases, buckets and bindings

To inspect a consumer, compare `GET /api/v1/apps/{ref}/config` and `/env` under
that same app, `krill_app_config` and `krill_list_env`, or `krill-cli -c NAME --json
config APP` and `krill-cli -c NAME --json env APP`. Check variable names and sources,
not values. Removing a literal is not an unlink.

A logical database belongs to an environment; its server belongs to the organization.
A binding is not proof of database health, available connections or bucket access.
See [provisioning](provision.md) for creation and [backups](backups.md) for saved schedules.

[Actions, access and modes](../../internals/agent-api/data.md) · [API setup](../agent-api.md) · [CLI setup](../krill-cli.md)
