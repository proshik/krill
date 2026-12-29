# Application domains

Read the exact host with `GET /api/v1/apps/{ref}/domain-settings?host=HOST`,
`krill_domain_settings` or `krill-cli -c NAME --json domain-settings APP HOST`.
Check `host_apps` before a TLS change. `set-domain` changes one flag with the
[revision from the read](../../internals/agent-api.md#existing-app-domains-krl-059).
It does not replace paths or edit credentials.

Check `label_sync` even on exit 0. Verify DNS and the certificate with `domains APP`,
then exercise each affected route. Do not retry a conflict with a fresh revision
without confirming the saved state and the intended change.

[Actions, access and modes](../../internals/agent-api/domains.md) · [API setup](../agent-api.md) · [CLI setup](../krill-cli.md)
