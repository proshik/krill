# Provisioning

Use stock Krill with a `provision` token whose owner is still an org admin or owner.
An `operator` token works in its own org while both that role and instance admin hold.
`write` or `can_write` alone is not enough. Fixed ingress and return-only refuse creation.

## From krill-cli

Check the server and organization with `krill-cli whoami`. No `krill.yaml`, Git or Docker
is required. Use an existing project and environment, not `init` (local configuration only).
The global `--server` selects Krill; `--db-server` selects a database server.

```sh
krill-cli create-database demo/prod store --db-server main --db-name bot_data --username bot_owner
krill-cli create-app demo/prod bot --image registry.example.test/bot --tag v1 --port 8080 --registry images
krill-cli link-database demo/prod/bot DATABASE_URL --database store --scheme postgresql
krill-cli link-database demo/prod/bot CACHE_URL --db-server cache --field url
```

**Confirm public access, exact paths and HTTPS before requesting them.** Adding a domain
can change routing immediately on a deployed app. After approval, for example:

```sh
krill-cli add-domain demo/prod/bot bot.example.test --tls --exposed --path /hook --path /api
```

- `--db-name` defaults to an identifier derived from the display name; `--username` defaults
  to the resulting database name. `--tag` defaults to `latest`; omit `--registry` for a public
  image. Omit optional flags rather than passing empty values.
- To choose the primary host at creation, give `create-app` `--domain HOST` and optionally
  the same `--tls`, `--exposed` and `--path` flags. Without `--domain` omit all three.
  Exposure defaults to false. Give one prefix per `--path` (no comma splitting). No paths or
  `/` alone means **all paths**. The CLI rejects `//` and mixing `/` with narrower prefixes.
  Omit `--tls` to inherit shared HTTPS; `--tls=false` requests HTTP.
- For `add-domain` and `link-database` use an exact `project/environment/app` or app ID.
  Select exactly one of `--database` and `--db-server`. Use `--scheme` only for PostgreSQL.
- Each command prints one JSON object (also with `--json`); errors go to stderr. Check `id`
  and `created`. Exit 6 means authentication or access denied, 3 conflict, 2 usage or other
  client error (including a foreign target or ingress lock), 4 an unconfirmed outcome.
  After a lost response inspect the target first, then repeat **the same command** if needed.
  No automatic retries, upload, build or deployment. Check `krill-cli config APP` before
  deciding separately whether to deploy.

## From REST or MCP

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
