# Provisioning

[Matrix key and mode definitions](../agent-api-coverage.md) · [REST, MCP and CLI guide](../../guides/agent-api/provision.md)

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| Create image app | `POST E/apps` | `POST /environments/{project}/{env}/apps` | `krill_create_app` | `create-app` | provision | S | Covered: no deploy; initial env is a separate draft. |
| Add domain with TLS, exposure and paths | `POST A/domains` | `POST /apps/{ref}/domains` | `krill_add_domain` | `add-domain` | provision | S | Covered: repeat is not an edit; confirm public exposure and HTTPS first. |
| Create logical Postgres DB on existing server | `POST E/databases` | `POST /environments/{project}/{env}/databases` | `krill_create_database` | `create-database` | provision | S | Covered: not server creation; no password returned. |
| Link DB field to env | `POST A/db-links` | `POST /apps/{ref}/db-links` | `krill_link_database` | `link-database` | provision | S | Covered: same-env Postgres or org non-Postgres server; no bucket links or values. |

`requireProvision` precedes lookup. `apiProvisioner` serializes natural keys. An identical
repeat returns the same ID with `created:false`; a mismatch is a conflict, not an update.
A domain repeat can reconcile routing labels. None of the commands submits a deployment.

The CLI uses `connect(false)` with explicit targets. `appPath` preserves exact app references.
`environmentPath` uses canonical URL escaping because `envRefParam` reads chi parameters
without decoding `RawPath`. Refuse dot segments and outer whitespace instead of routing a
write to a different name. The global `--server` still selects Krill; `--db-server` selects
a database server. Only a changed `--tls` flag sets `DomainInput.TLS`. `--path` takes one
prefix per occurrence, not CSV. Reject flag-shaped string values before a missing value can
swallow `--tls` or `--path`. Reject slash-only aliases and mixed catch-all and restricted
paths: server normalization would turn them into a catch-all. `init` remains local configuration.
