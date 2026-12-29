# Database and bucket bindings

Use `krill_app_config` and `krill_list_env` (CLI: `config APP`, `env APP`) to
identify the binding and its source without requesting credentials. Confirm
the intended environment and variable with the user. A linked variable is not
a literal: never try to disconnect it by overwriting it with an empty value.
A list of consumers does not prove that a database is healthy or backed up.
For a new connection see [provisioning](provision.md).

[Context, approval and secret handling](../SKILL.md#four-rules)
