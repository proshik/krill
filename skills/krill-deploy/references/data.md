# Database and bucket bindings

Use `krill_app_config` and `krill_list_env` (CLI: `config APP`, `env APP`) to
identify the binding and its source without requesting credentials. Confirm
the intended environment and variable with the user. A linked variable is not
a literal: never try to disconnect it by overwriting it with an empty value.
A list of consumers does not prove that a database is healthy or backed up.
For a new connection see [provisioning](provision.md).

## Logical database procedure (stock only)

- Check `krill_whoami`, org and target. All existing and new levels with current membership
  can use `krill_list_databases` (`environment: project/environment`), `krill_get_database`
  (also numeric `database_id`) and `krill_list_db_links` (`app`: ID or exact path).
  CLI: `databases PROJECT/ENV`, `database PROJECT/ENV ID`, `db-links APP`. Include
  unlinked databases; distinguish a logical database ID from a direct server ID.
- Only a live operator (org admin/owner and instance admin) can call `krill_database_stats`
  with `environment` and `database_id` or `database-stats PROJECT/ENV ID`. Report server
  budget separately from DB and held advisory lock counts. Unavailable is unknown, not zero.
- Unlink also needs a live operator, not write or provision. Get explicit user approval
  for the exact observed binding. Pass `app` plus `link_id`, `var`, `field`, `scheme`
  (even if empty), `kind` (`database` or `server`), `target_id` and `confirm:true` to
  `krill_unlink_database`. CLI: `unlink-database APP` with the same JSON on stdin minus
  `app`. Do not send credentials, resolved values or descriptive fields. Not for buckets.
- Verify the receipt (`app_id`, `link_id`), re-list links and inspect config pending.
  No DB deletion, env text edit or deploy. Running tasks retain the previous variable
  until settings are applied. Verify after a separately authorized deploy. On 404, 409
  or lost response, inspect again and obtain fresh approval, never retry or rebind by name.
  On 403 check current privileges. On ingress refusal stop; do not bypass restrictions.

[Context, approval and secret handling](../SKILL.md#four-rules)
