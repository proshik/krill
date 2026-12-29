# Provisioning

[Matrix key and mode definitions](../agent-api-coverage.md) · [REST, MCP and CLI guide](../../guides/agent-api/provision.md)

The stock environment routes create resources; app-scoped creation uses the shared wildcard. `requireProvision` precedes lookup. `apiProvisioner` serializes natural keys; the CLI’s local `init` is not a remote create.

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| Create image app | `POST E/apps` | `POST /environments/{project}/{env}/apps` | `krill_create_app` | — | provision | S | Gap [KRL-101] (provision): CLI missing. No deploy; initial env is a separate draft. |
| Add domain with TLS, exposure and paths | `POST A/domains` | `POST /apps/{ref}/domains` | `krill_add_domain` | — | provision | S | Gap [KRL-101] (provision): no CLI. Repeat is not an edit. |
| Create logical Postgres DB on existing server | `POST E/databases` | `POST /environments/{project}/{env}/databases` | `krill_create_database` | — | provision | S | Gap [KRL-101] (provision): CLI missing; not server creation. |
| Link DB field to env | `POST A/db-links` | `POST /apps/{ref}/db-links` | `krill_link_database` | — | provision | S | Gap [KRL-101] (provision): CLI missing; same-env Postgres or org non-Postgres server, not bucket links. |

[KRL-101]: ../../../tasks/KRL-101-cli-provision.md
