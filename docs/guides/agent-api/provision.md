# Provisioning

On stock Krill use REST or MCP with a live provision grant. The CLI has no commands
for these four requests. `init` writes local configuration for an existing app.
For MCP use `krill_create_database` or `krill_create_app` with `environment` set to
`project/environment`, and `krill_add_domain` or `krill_link_database` with `app`.
Supply the body fields alongside that selector. Confirm public exposure and TLS first.

| Route | Level | Notes |
|-------|-------|-------|
| `POST /api/v1/environments/{project}/{env}/databases` | provision | `{"name":"app","server":"main"}` (+ optional `db_name`, `username`) — a logical database and its owner user inside an existing Postgres server, which must be running. The password is never returned. |
| `POST /api/v1/environments/{project}/{env}/apps` | provision | `{"name":"bot","image":"ghcr.io/acme/bot","tag":"v1","port":8080}` (+ optional `registry`, `domain`) — an image app, **not deployed**. `domain` is `{"host","tls","exposed","paths"}`; without it the app gets `<name>.<base domain>`, internal and without HTTPS. |
| `POST /api/v1/apps/{app}/domains` | provision | `{"host":"bot.example.com","tls":true,"exposed":true,"paths":["/webhook"]}` — another domain of the app; routing applies at once to a deployed app. A host other apps already use has one HTTPS setting for all of them: omit `tls` to take it, or pass the same value. |
| `POST /api/v1/apps/{app}/db-links` | provision | `{"var":"DATABASE_URL","database":"app"}` (a logical database of the app's environment) or `{"var":"REDIS_URL","server":"cache"}` (a Redis-compatible server); optional `field` — default `url`; an S3 server needs one of `endpoint`, `access_key`, `secret_key`, `region` (`{"var":"S3_ENDPOINT","server":"files","field":"endpoint"}`) — and, for Postgres, `scheme` (`postgres` or `postgresql`). Applied on the next deploy. |

A database server or registry is named by its name or id; a reference that is one's name and
another's id is refused as ambiguous, and so is an environment path when two projects share a
name. A new database is refused (`409`) when the server already has a database or role of that
name that Krill does not manage — it is never touched.

The four creating routes are **idempotent** on a natural key — the name in the environment, the
host on the app, the variable on the app. Repeating a request that already took effect returns
the existing resource with `"created": false`; one that names an existing resource with other
settings answers `409 conflict` and changes nothing. These requests never delete resources.

Check the returned ID and `created`, then the app's configuration. Deploy separately.
On a shared host, omitting `tls` inherits the setting; `false` explicitly requests HTTP.

[Actions, access and modes](../../internals/agent-api/provision.md) · [API setup](../agent-api.md) · [CLI setup](../krill-cli.md)
