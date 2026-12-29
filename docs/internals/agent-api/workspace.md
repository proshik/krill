# Identity, projects and access

[Matrix key and mode definitions](../agent-api-coverage.md) · [REST, MCP and CLI guide](../../guides/agent-api/workspace.md)

Authentication is per request. `whoami` is scoped to the bearer and reports live rights; a cookie session can switch organizations, a bearer cannot. Treat panel-only invitations, password issuance and token minting as separate security boundaries.

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| Identify caller and installation | — | `GET /whoami` | `krill_whoami` | `whoami` | read | SF | Exception: token identity, not a browser session. |
| Login, logout, password, language | `GET /login`, `POST /login`, `POST /logout`, `GET /account/password`, `POST /account/password`, `GET O/account/password`, `POST O/account/password`, `POST /lang` | — | — | — | — | SF | Exception: cookie session, personal credentials and browser preferences. |
| Navigate and switch orgs | `GET /`, `GET /orgs`, `GET /orgs/switcher`, `GET O/settings` | — | — | — | — | SF | Exception: browser navigation and other memberships are outside one bearer scope. |
| Create org | `POST /orgs` | — | — | — | — | S | Exception: human bootstrap of a new tenant. |
| List members, invite existing users, change roles, remove | `GET O/members`, `POST O/members`, `POST O/members/{mID}/role`, `POST O/members/{mID}/remove` | — | — | — | — | S | Gap [KRL-090] (members): org membership, not global account management. |
| Issue temporary password or transfer ownership | `POST O/members`, `POST O/members/{mID}/role` | — | — | — | — | S | Exception: human account bootstrap and privilege transfer. |
| List and revoke own tokens | `GET O/api-tokens`, `POST O/api-tokens/{tokenID}/delete` | — | — | — | — | S | Gap [KRL-091] (token_controls): removing a CLI context does not revoke. |
| Mint token | `POST O/api-tokens` | — | — | — | — | S | Exception: no bearer minting its successor. |
| Dashboard, search, project and environment catalog, counts | `GET O/`, `GET O/search`, `GET P`, `GET E`, `GET E/statuses` | — | — | — | — | SF | Gap [KRL-087] (workspace): app paths omit empty environments. |
| Project creation and rename, environment creation and settings | `POST O/projects`, `POST P/rename`, `POST P/environments`, `GET E/settings` | — | — | — | — | S | Gap [KRL-087] (workspace): workspace management. |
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

[KRL-087]: ../../../tasks/KRL-087-workspace-catalog-api.md
[KRL-088]: ../../../tasks/KRL-088-environment-clone-api.md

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
[KRL-090]: ../../../tasks/KRL-090-org-members-api.md
[KRL-091]: ../../../tasks/KRL-091-own-token-controls-api.md
