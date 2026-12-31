# Workspace and access

Check `GET /api/v1/whoami`, `krill_whoami` or `krill-cli -c NAME --json whoami`
before selecting a target. Compare the installation URL, organization ID, token level
and current role. `can_write` alone does not establish provision or operator access.

`GET /api/v1/apps`, `krill_list_apps` and `krill-cli -c NAME apps` list applications,
not empty projects or environments. Removing a local context does not revoke its bearer.
Use Settings → API tokens to revoke it and check that the next request fails.

## Discover and change the workspace

These operations work on stock Krill only. Any of the four token levels can read
with live `member`, `admin` or `owner` membership in the token's organization.
Writes require an `operator` token whose owner is **both** a current org admin or
owner and an instance admin. This applies to existing tokens without reissue;
`write` and `provision` do not gain any workspace writes.

| REST under `/api/v1` | MCP | CLI |
| --- | --- | --- |
| `GET /workspace` | `krill_workspace` | `workspace` |
| `GET /workspace/search?q=NAME` | `krill_workspace_search` | `workspace-search QUERY` |
| `POST /projects` | `krill_create_project` | `create-project NAME [--description-file FILE]` |
| `POST /projects/PROJECT_ID/environments` | `krill_create_environment` | `create-environment PROJECT_ID NAME --expected-revision REV` |
| `POST /projects/PROJECT_ID/rename` | `krill_rename_project` | `rename-project PROJECT_ID NAME --expected-revision REV` |

Reads can be filtered by `project_id` (CLI `--project-id ID`, once, positive
base-10 integer). A missing or foreign project is 404; empty projects and
empty environments are represented. `status_source: stored` means app counts
reflect saved statuses, not current Swarm health. Search uses `q` in REST and MCP,
case-insensitively by literal name; escape normally for the transport, not as a
SQL pattern. An empty query returns no matches. Up to 32 matches per kind are
returned: project, environment, app, system, logical database, bucket, and org
database server. Under a project filter, database servers must host a visible
logical database or bucket in that project. Those resource matches include the
backing `server_id`. Results have typed IDs and paths of name segments, not panel
URLs. Environment settings, clone internals and node metadata are not returned.

Send a flat JSON object with `name`, plus optional `description` for project
creation. For the other two writes send `name` and `expected_revision` from the
project in `workspace`; MCP adds `project_id`, while REST takes it from the path.
With the CLI use `--description-file -` to read the description from stdin. Do
not put secrets in names or descriptions. Creating an empty environment does not
clone, create applications or deploy anything.

Creation uses the panel's slug rules. Repeating a create with the same payload
and current parent returns the same ID with `created:false`; a different payload
or occupied name returns 409. Rename changes display name only and returns
`changed`, retaining ID, slug and description. Path segments can change; pin
writes to a numeric project ID and its current revision. A stale revision yields
409, even when the old name is available again. Read the catalog and verify
identity and intent before making another change. A lost or ambiguous write
receipt makes the CLI exit `4`; it never retries or follows a redirect. The
restricted runtimes do not expose these reads or writes. Return to stock before
attempting them; never fall back to another org or to panel automation.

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

## Organization members

Use a separate, finite PAT issued in **Settings → API tokens** over HTTPS.
Only a current organization owner can opt in, using `read` and 30 or 90 days.
A listing grant needs a live admin or owner; a management grant needs a live
owner and also lists. The PAT keeps ordinary read access. No existing token
is upgraded. These operations are not available through fixed ingress or return-only.

| REST under `/api/v1` | MCP | CLI |
|---|---|---|
| `GET /members` | `krill_list_members` | `krill-cli members list` |
| `POST /members` | `krill_add_member` | `krill-cli members add` |
| `PUT /members/{memberID}/role` | `krill_set_member_role` | `krill-cli members set-role MEMBER_ID` |
| `POST /members/{memberID}/remove` | `krill_remove_member` | `krill-cli members remove MEMBER_ID` |

List rows contain `member_id`, `role`, `self`, `revision`, never email, global
account IDs or password state. `next_after: 0` ends the list; otherwise pass
`?after=N`, `{"after":N}`, or `--after N` for the next page. Preserve integer IDs
exactly; do not round them through a floating-point conversion.

For an existing account, tell the person the exact organization ID and intended
role through a trusted channel. They sign in, finish any required password
change, and explicitly consent at `/account/member-join`. Verify the sender,
organization and role outside the model before using their reference; it does
not authenticate the sender. A usable reference expires after ten minutes. Do not
put it in a URL, command arguments, logs or a transcript. Send JSON on stdin
for CLI writes. The add body is `{"request_id":"<reference>","role":"member","confirm":true}`.
An identical accepted request can be replayed only against its original live
membership, within that window. An accepted replay reports its current role with
`changed: false`. On first acceptance, an existing membership with a different
role is a conflict, not an implicit update.

For role changes send `{"role":"admin","expected_revision":"<revision>","confirm":true}`.
Remove omits `role`. MCP includes numeric `member_id` on both target operations.
The REST and CLI targets come from the path and argument respectively. A real
role change revokes elevated and membership PATs for the target in this org;
ordinary read PATs are kept. Removal revokes all their PATs in this org, invalidates
pending join references, and cannot affect another org or sign them out globally.
No-op revokes nothing. Agents cannot act on themselves or on owners, assign
owners, issue temporary passwords or search existing accounts.

Successful writes return `member_id`, `role`, `revision`, `changed`, `removed`.
After conflict reread and check the exact target, not just its account. A
CLI exit 4 means the result is unknown: reread using the same context and
verify before deciding what to do; never automatically resend. This includes any
uncorrelated write response, even a `401` from before routing. A new membership
for the same person is a different ID.
