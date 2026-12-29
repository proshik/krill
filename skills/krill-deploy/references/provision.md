# Provisioning

Before each write, [verify the intended context](../SKILL.md#through-krill-cli-instead-of-mcp).
Unset `KRILL_TOKEN` and `KRILL_SERVER` for CLI calls. Check the instance and organization
with `krill_whoami` or `krill-cli -c CONTEXT --json whoami`.
Use stock Krill only. Require `provision` and a live org admin/owner, or `operator`
with both org admin/owner and instance admin still active. `can_write` alone is
insufficient. Do not work around a fixed-ingress or return-only refusal.

Choose one client. With MCP pass `environment` as `project/environment` for the
first two calls, `app` as an ID or exact `project/environment/app` for the rest.
With `krill-cli` no checkout, `init`, Git or Docker is required. `--server` points
to Krill, not the database. Each step returns JSON.

1. If needed, `krill_create_database` or `krill-cli -c CONTEXT --json create-database demo/prod store --db-server main`.
   This needs a running PostgreSQL server; `--db-name` and `--username` are optional. Never ask for a password.
2. `krill_create_app` or `krill-cli -c CONTEXT --json create-app demo/prod bot --image registry.example.test/bot --tag v1 --port 8080 --registry images`.
   Omit `--registry` for a public image. The default domain is internal without HTTPS.
3. `krill_link_database` or `krill-cli -c CONTEXT --json link-database demo/prod/bot DATABASE_URL --database store --scheme postgresql`.
   For a non-PostgreSQL server use e.g. `--db-server cache --field url` instead of `--database` and `--scheme`.
   Check the variable name and target, not the value. Use a [conditional batch](../SKILL.md#save-runtime-drafts) for user-supplied literals.
4. **Get explicit approval for the host, public access, paths and HTTPS first** (rule 4).
   Then use `krill_add_domain` or `krill-cli -c CONTEXT --json add-domain demo/prod/bot bot.example.test --exposed --tls --path /hook`.
   Routing can change immediately on a deployed app. Repeat `--path` for more prefixes;
   omitting paths or using `/` alone means all paths. Check each expanded prefix. Omit TLS to inherit it on a shared host;
   `--tls=false` explicitly requests HTTP. The same flags work with `create-app --domain HOST`
   for an approved primary domain instead.

At each step verify the ID and `created`. After a timeout, inspect the same target first.
An identical repeat, even via another client, returns the same ID and `created:false`.
On `409 conflict`, report the mismatch or collision. Do not choose a new name or change
settings automatically. Check the saved config. Nothing here deploys; deployment needs a
separate decision.

[Context, approval and secret handling](../SKILL.md#four-rules)
