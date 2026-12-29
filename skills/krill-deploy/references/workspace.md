# Workspace and access

Read `krill_whoami` or `krill-cli -c CONTEXT --json whoami`. Match the URL and
organization ID before using `krill_list_apps` or `apps`. If the URL does not
distinguish installations, stop and ask. Do not infer membership of another
organization, empty environments or a right to manage users from that list.
Removing a local CLI context does not revoke a token on the server.

In stock mode, call `krill_environment_schema` or `krill_list_systems` with
`environment_id` (CLI: `environment-schema ENV_ID` or `systems ENV_ID`).
A live org admin/owner can call `krill_topology` (`topology --project-id ID`,
where the filter is optional), without instance admin. `detected` means inferred;
unknown actual placement is not the desired placement or proof of stopped tasks.

Only a live operator (operator token, org admin/owner and instance admin) can call
`krill_create_system`, `krill_rename_system`, `krill_add_system_app`,
`krill_remove_system_app`, `krill_move_system_app` or `krill_delete_system`.
This includes existing operator tokens; write/provision gain no grouping writes.
Read systems immediately before a write and pass its `revision` as `expected_revision`
(CLI: `--expected-revision`). Move requires `source_system_id` and destination
`system_id`; delete requires `confirm: true` (`--confirm`) and removes only the group
and its membership. On conflict reread and verify intent, never silently retry.
These tools do not deploy, change placement, or work through fixed/return-only ingress.

[Context, approval and secret handling](../SKILL.md#four-rules)
