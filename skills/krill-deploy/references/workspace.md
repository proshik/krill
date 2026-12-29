# Workspace and access

Read `krill_whoami` or `krill-cli -c CONTEXT --json whoami`. Match the URL and
organization ID before using `krill_list_apps` or `apps`. If the URL does not
distinguish installations, stop and ask. Do not infer membership of another
organization, empty environments or a right to manage users from that list.
Removing a local CLI context does not revoke a token on the server.

[Context, approval and secret handling](../SKILL.md#four-rules)
