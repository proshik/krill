# Workspace and access

Read `krill_whoami` or `krill-cli -c CONTEXT --json whoami`. Match the URL and
organization ID before using `krill_list_apps` or `apps`. If the URL does not
distinguish installations, stop and ask. Do not infer membership of another
organization, empty environments or a right to manage users from that list.
Removing a local CLI context does not revoke a token on the server.

In stock mode, start discovery with `krill_workspace` or `krill-cli workspace`.
Pass optional `project_id` (`--project-id ID`) to narrow the catalog. Use
`krill_workspace_search` with `q` or `workspace-search QUERY` for literal names;
select a typed numeric ID, not the first name match. Empty projects and environments
are listed. Status counts are stored, not live health. All four levels can read
while still a member of the token's org; this is not the environment Settings page.

`krill_create_project` takes `name` and optional `description` (`create-project
NAME --description-file -` reads from stdin). `krill_create_environment` and
`krill_rename_project` take `project_id`, `name` and `expected_revision` from a
fresh catalog read (`create-environment PROJECT_ID NAME --expected-revision REV`
or `rename-project PROJECT_ID NAME --expected-revision REV`). Only an `operator`
with both live admin roles can write, including old tokens; `write`/`provision`
remain read-only here. Verify the receipt's ID and path. An identical create at
the current parent returns `created:false`; a stale revision or occupied name
returns 409. After a timeout, missing receipt or conflict, reread and verify the
numeric target and intended result; do not retry automatically. Rename changes
display paths, not the slug or ID. No workspace operation deploys, clones or
manages infrastructure. Fixed and return-only do not expose these operations.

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
