# Provisioning

Use REST or MCP on stock Krill. There is no CLI command for these four creates.
Check the token level and live admin/owner role; `can_write` alone is insufficient.
For a grant inherited through operator, both live roles must hold.

With provision access: `krill_create_database` (if it needs one) → `krill_create_app` → `krill_link_database` for the connection variable → a [conditional batch](../SKILL.md#save-runtime-drafts) for the literals the user supplied → `krill_add_domain` (or the app's own `domain`) → `krill_deploy`. Check the resource ID and `created`. After a timeout verify the target first. An identical repeat on the same natural key returns `created: false` if it already worked. A `conflict` means something with that name already exists **with other settings** — report it, do not pick another name on your own. Exposing a domain to the internet and turning on HTTPS are production changes: ask first (rule 4).

Omit TLS on a shared host to inherit its setting. `false` is an explicit request,
not omission. A deployment is a separate decision; creation alone never queues one.

[Context, approval and secret handling](../SKILL.md#four-rules)
