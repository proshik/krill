# Workspace and access

Check `GET /api/v1/whoami`, `krill_whoami` or `krill-cli -c NAME --json whoami`
before selecting a target. Compare the installation URL, organization ID, token level
and current role. `can_write` alone does not establish provision or operator access.

`GET /api/v1/apps`, `krill_list_apps` and `krill-cli -c NAME apps` list applications,
not empty projects or environments. Removing a local context does not revoke its bearer.
Use Settings → API tokens to revoke it and check that the next request fails.

[Actions, access and modes](../../internals/agent-api/workspace.md) · [API setup](../agent-api.md) · [CLI setup](../krill-cli.md)
