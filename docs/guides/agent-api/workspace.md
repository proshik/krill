# Workspace and access

Check `GET /api/v1/whoami`, `krill_whoami` or `krill-cli -c NAME --json whoami`
before selecting a target. Compare the installation URL, organization ID, token level
and current role. `can_write` alone does not establish provision or operator access.

`GET /api/v1/apps`, `krill_list_apps` and `krill-cli -c NAME apps` list applications,
not empty projects or environments. Removing a local context does not revoke its bearer.
Use Settings → API tokens to revoke it and check that the next request fails.

## Systems and topology

Use `GET /api/v1/environments/ENV_ID/schema` (`krill_environment_schema`,
`krill-cli environment-schema ENV_ID`) for an environment's apps, groups, databases,
buckets, servers and links. Use `GET /api/v1/environments/ENV_ID/systems`
(`krill_list_systems`, `krill-cli systems ENV_ID`) for member IDs, empty groups
and the current grouping revision. MCP takes `environment_id` for both.
Any current org member can read these with a `read` or higher token.

`GET /api/v1/topology` (`krill_topology`, `krill-cli topology`) requires a current
org admin or owner but not instance admin. Filter with `?project_id=ID`, MCP
`project_id`, or CLI `--project-id ID`. The CLI accepts this flag at most once and
reads it as a positive decimal ID (`010` means `10`); an invalid or repeated
filter exits `2` without a request. Omitting it reads the whole organization.
A missing/foreign project is not an empty selection. Graphs expose opaque
placement nodes and no addresses or DSNs. A
`detected` link is inferred; `actual.known: false` means observation was unavailable,
not that no tasks ran. The saved `desired` placement is independent; a server pin
retains its opaque `target` even if it cannot be resolved to a live node.

Mutations require an `operator` whose owner is **both** a current org admin/owner
and instance admin. This policy also applies to existing tokens without reissue;
`write` and `provision` do not gain any grouping mutations. All writes use JSON
with `environment_id` and `expected_revision`; get it from the systems read first.

| POST action under `/api/v1/systems/` | MCP tool | CLI command and positionals | Additional JSON fields |
| --- | --- | --- | --- |
| `create` | `krill_create_system` | `create-system ENV_ID NAME` | `name` |
| `rename` | `krill_rename_system` | `rename-system ENV_ID SYSTEM_ID NAME` | `system_id`, `name` |
| `add` | `krill_add_system_app` | `add-system-app ENV_ID SYSTEM_ID APP_ID` | `system_id`, `application_id` |
| `remove` | `krill_remove_system_app` | `remove-system-app ENV_ID SYSTEM_ID APP_ID` | `system_id`, `application_id` |
| `move` | `krill_move_system_app` | `move-system-app ENV_ID DESTINATION_ID APP_ID SOURCE_ID` | `system_id` (destination), `application_id`, `source_system_id` |
| `delete` | `krill_delete_system` | `delete-system ENV_ID SYSTEM_ID --confirm` | `system_id`, `confirm: true` |

Pass `--expected-revision REV` on every CLI write. `add` never implicitly moves.
Deleting a group leaves apps, links, databases, buckets and deployment state intact.
The CLI prints a write receipt only when the complete response confirms the system
ID, new revision and whether anything changed. If the response cannot confirm the
outcome, it exits `4` without retrying. Read `systems ENV_ID` in the same context
before deciding whether to send another change. Workspace commands do not follow
redirects or print response error bodies, redirect destinations or proxy diagnostics.
A 409 means reread and reconsider the write, not blindly retry. A 403 means
insufficient live permission; after authorization, a 404 means no matching target
in the tenant chain. These operations are stock-only: no fixed or return-only
bypass. None schedules a deploy, starts a service or edits placement.

[Actions, access and modes](../../internals/agent-api/workspace.md) · [API setup](../agent-api.md) · [CLI setup](../krill-cli.md)
