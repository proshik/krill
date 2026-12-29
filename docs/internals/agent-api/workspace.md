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
| Environment canvas, system membership, dependencies and topology | `GET E`, `GET O/topology`, `GET O/topology/data`, `POST E/systems`, `POST E/systems/{systemID}/rename`, `POST E/systems/{systemID}/delete`, `POST E/systems/{systemID}/apps`, `POST E/systems/{systemID}/apps/{appID}/remove` | — | — | — | — | S | Gap [KRL-089] (systems): config shows modeled links of one app only. |

[KRL-087]: ../../../tasks/KRL-087-workspace-catalog-api.md
[KRL-088]: ../../../tasks/KRL-088-environment-clone-api.md
[KRL-089]: ../../../tasks/KRL-089-systems-topology-api.md
[KRL-090]: ../../../tasks/KRL-090-org-members-api.md
[KRL-091]: ../../../tasks/KRL-091-own-token-controls-api.md
