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

## Organization members

Stock only. The owner manually issues a new finite HTTPS `read` PAT with a
membership grant; old tokens, including operator tokens, never get this grant.
`krill-cli members list` or `krill_list_members` returns only membership ID,
role, own-row flag and revision for the current org. A read grant needs live
admin/owner; a manage grant needs live owner and includes listing. Follow
`next_after` until zero if needed.

Do not search by email, guess identities or try to verify the sender yourself.
For `members add` / `krill_add_member`, the person explicitly consents for the
exact organization ID and role in the signed-in `/account/member-join` page.
The owner verifies the sender and scope through a trusted channel outside the
model before passing `request_id`, `role` and `confirm: true`. Keep join references
out of URLs, logs and transcripts. Expired, unknown and foreign references are
indistinguishable. Do not replay a previous consent after removal.

`members set-role MEMBER_ID` / `krill_set_member_role` and `members remove MEMBER_ID`
/ `krill_remove_member` require `expected_revision` and `confirm: true`. Set role
adds `role` (`member` or `admin`); MCP also includes `member_id`. For the CLI
pass those JSON fields on stdin, not as flags. Role changes revoke elevated
tokens for the target in this org, removal revokes all their org tokens, and
no-op revokes none. Restore/re-add is a new membership, never reuse old IDs or
revisions. No self-targeting or owner edits. After a stale or unknown result,
reread the list with the same context and do not automatically retry.
