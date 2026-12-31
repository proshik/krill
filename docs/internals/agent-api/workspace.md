# Identity, projects and access

[Matrix key and mode definitions](../agent-api-coverage.md) · [REST, MCP and CLI guide](../../guides/agent-api/workspace.md)

Authentication is per request. `whoami` is scoped to the bearer and reports live rights; a cookie session can switch organizations, a bearer cannot. Treat panel-only invitations, password issuance and token minting as separate security boundaries.

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| Identify caller and installation | — | `GET /whoami` | `krill_whoami` | `whoami` | read | SF | Exception: token identity, not a browser session. |
| Login, logout, password, language | `GET /login`, `POST /login`, `POST /logout`, `GET /account/password`, `POST /account/password`, `GET O/account/password`, `POST O/account/password`, `POST /lang` | — | — | — | — | SF | Exception: cookie session, personal credentials and browser preferences. |
| Navigate and switch orgs | `GET /`, `GET /orgs`, `GET /orgs/switcher`, `GET O/settings` | — | — | — | — | SF | Exception: browser navigation and other memberships are outside one bearer scope. |
| Create org | `POST /orgs` | — | — | — | — | S | Exception: human bootstrap of a new tenant. |
| List members | `GET O/members` | `GET /members` | `krill_list_members` | `members list` | members:read | S | Covered: dedicated grant and live role; bearer results omit profiles and account metadata. |
| Accept a confirmed member | `POST O/members/accept` | `POST /members` | `krill_add_member` | `members add` | members:manage | S | Covered: confirm an existing account's organization- and role-bound request. |
| Change member role | `POST O/members/{mID}/role` | `PUT /members/{memberID}/role` | `krill_set_member_role` | `members set-role` | members:manage | S | Covered: exact member and revision; bearer cannot assign or act on owner. |
| Remove a member | `POST O/members/{mID}/remove` | `POST /members/{memberID}/remove` | `krill_remove_member` | `members remove` | members:manage | S | Covered: exact member and revision; revoke their PATs in this organization. |
| Consent to organization and role | `GET /account/member-join`, `POST /account/member-join` | — | — | — | — | S | Exception: the account holder gives consent through their live cookie session. |
| Bootstrap an account or issue its temporary password | `POST O/members` | — | — | — | — | S | Exception: human account bootstrap, not an agent operation. |
| List and revoke own tokens | `GET O/api-tokens`, `POST O/api-tokens/{tokenID}/delete` | — | — | — | — | S | Gap [KRL-091] (token_controls): removing a CLI context does not revoke. |
| Mint token | `POST O/api-tokens` | — | — | — | — | S | Exception: no bearer minting its successor. |
| Fixed panel dashboard, search and resource navigation | `GET O/`, `GET O/search`, `GET P`, `GET E`, `GET E/statuses` | — | — | — | — | F | Exception: restricted cookie panel is not the stock workspace API. |
| Workspace catalog, stored statuses and counts | `GET O/`, `GET P`, `GET E`, `GET E/statuses` | `GET /workspace` | `krill_workspace` | `workspace` | read | S | Covered: project filter and empty parents, no live placement or settings. |
| Search workspace resource names | `GET O/search` | `GET /workspace/search` | `krill_workspace_search` | `workspace-search` | read | S | Covered: literal names, no panel actions or links. |
| Create project | `POST O/projects` | `POST /projects` | `krill_create_project` | `create-project` | operator | S | Covered: optional description, exact repeat reuses ID. |
| Create environment | `POST P/environments` | `POST /projects/{projectID}/environments` | `krill_create_environment` | `create-environment` | operator | S | Covered: stable parent ID and project revision. |
| Rename project | `POST P/rename` | `POST /projects/{projectID}/rename` | `krill_rename_project` | `rename-project` | operator | S | Covered: expected revision; retains slug, ID and description. |
| Clone environment, inspect missing settings and classify env keys | `POST E/clone`, `GET E/settings`, `POST A/env` | — | — | — | — | S | Gap [KRL-088] (env_clone): literal edits do not set clone policy. |
| Delete project, environment or app | `POST P/delete`, `POST E/delete`, `POST A/delete` | — | — | — | — | S | Exception: cascading teardown can destroy services, data, keys and schedules. |
| Environment schema | `GET E` | `GET /environments/{environmentID}/schema` | `krill_environment_schema` | `environment-schema` | read | S | Covered: tenant dependencies and placement, without addresses or data values. |
| List systems and membership | `GET E` | `GET /environments/{environmentID}/systems` | `krill_list_systems` | `systems` | read | S | Covered: includes empty groups and the grouping revision. |
| Organization topology | `GET O/topology`, `GET O/topology/data` | `GET /topology` | `krill_topology` | `topology` | read | S | Covered: additionally requires live org admin/owner; optional project filter. |
| Create system | `POST E/systems` | `POST /systems/create` | `krill_create_system` | `create-system` | operator | S | Covered: empty group, expected revision. |
| Rename system | `POST E/systems/{systemID}/rename` | `POST /systems/rename` | `krill_rename_system` | `rename-system` | operator | S | Covered: expected revision. |
| Add app to system | `POST E/systems/{systemID}/apps` | `POST /systems/add` | `krill_add_system_app` | `add-system-app` | operator | S | Covered: cannot implicitly move an app in the API. |
| Remove app from system | `POST E/systems/{systemID}/apps/{appID}/remove` | `POST /systems/remove` | `krill_remove_system_app` | `remove-system-app` | operator | S | Covered: removes only membership in the specified group. |
| Move app between systems | `POST E/systems/{systemID}/apps` | `POST /systems/move` | `krill_move_system_app` | `move-system-app` | operator | S | Covered: explicit source and destination. |
| Delete system | `POST E/systems/{systemID}/delete` | `POST /systems/delete` | `krill_delete_system` | `delete-system` | operator | S | Covered: confirmation and revision; does not delete apps or resources. |

## Workspace catalog (KRL-087)

The token supplies the org; all four recognized levels read with live membership.
Only `operator` with both live org admin/owner and instance admin may perform the
three workspace writes. Existing and new tokens have identical access without
reissue. No changes to cookie RBAC, token issuance, or the KRL-079 and KRL-089 gates.
The environment Settings page remains panel-only; the KRL-088 row tracks cloning
and classification, not workspace metadata. Fixed and return-only do not mount
these operations; the stock gateway writer fence covers all three writes.

`WorkspaceCatalog` and `WorkspaceSearch` each read a tenant-constrained statement
snapshot. A missing supplied project is distinct from an existing empty project.
Count and search a logical database or bucket only if both its environment and
its database server are in the org. Search by visible name only, not technical
names or descriptions. `database_server` is an org database instance, not a node.

Project metadata revisions include the row version and ID/name, not child state.
API writes take the gateway fence, live grant, org row and then project row as
needed. Panel project creation and rename take the same org row lock in the write
statement. `FOR NO KEY UPDATE` remains compatible with FK checks in environment
and clone writes. A concurrent insert can win the slug constraint; read its row
in a new statement in `READ COMMITTED` before deciding replay versus conflict.
Only IDs select write targets, and parent revision is checked after waiting.
Descriptions are saved but not returned or logged. Write input is capped at 64 KiB;
receipts have a separate 1 MiB bound because they include current path segments.
If a legacy name would exceed it, the transaction refuses the write before commit.
See the [workspace guide](../../guides/agent-api/workspace.md#discover-and-change-the-workspace).

## Systems and topology

Existing and new tokens have the same access, without reissue. All four levels may read
an environment's schema and groups while a live member. The organization topology
requires a live org admin or owner, including for an unfiltered or empty graph, but
not instance admin. Only `Identity.CanOperateLink()` permits grouping writes: an
`operator` with both live administrative roles. `write` and `provision` gain no
new mutations. The carrying MCP request supplies the identity, not the session's
opening request. Stock only: fixed and return-only do not mount these operations.

The one-statement SQL snapshots limit both ends of dependency edges. Environment
and project reads include organization servers only when related to a selected resource
or link; organization-wide reads also include unlinked servers. PostgreSQL detection
without a matching in-scope logical database does not fall back to a server edge.
Only already visible application and resource IDs, the target type and `detected` are
returned for dependencies. `actual.known` is independent of `desired`. See
[cluster internals](../cluster.md#systems) and the [workspace guide](../../guides/agent-api/workspace.md#systems-and-topology).

## Organization members (KRL-090)

Stock membership operations use a separate `members:read` or `members:manage`
grant on a finite `read` PAT; ordinary read access remains. None of the four
ungranted levels gains this access. The live role must be admin or owner for a
read grant and owner for manage. Manage also permits reading. The cookie panel
uses its normal admin/owner policy and separate bootstrap and owner operations.
Both use the membership transaction and its organization advisory lock.

Membership IDs identify a single incarnation. The revision binds the org, ID
and row version. Exact conditional changes never retarget by account identity.
Consent lives for ten minutes and is stored by digest, tied to the exact org,
account and role. An accepted replay can only return its original live member ID
and current role, and cannot recreate the membership. Missing, expired, wrong-role and foreign
references have the same visible error. Requests are bounded; the consent page
shows no organization lookup and does not promise that a reference was stored.

Migration 000075 handles revocation on actual role changes and removals, also
when an earlier binary writes the same database after rollback. The old binary
still lacks the new issuance serialization and transaction rules. The stock
panel and API serialize membership mutations, consent and mint before locking
actor rows, then lock a target's PATs before changing membership. See
[security internals](../security.md#organization-membership-grants).


[KRL-088]: ../../../tasks/KRL-088-environment-clone-api.md
[KRL-091]: ../../../tasks/KRL-091-own-token-controls-api.md
