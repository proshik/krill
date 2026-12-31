# Application domains

Read the exact host with `GET /api/v1/apps/{ref}/domain-settings?host=HOST`,
`krill_domain_settings` or `krill-cli -c NAME --json domain-settings APP HOST`.
Check `host_apps` before a TLS change. `set-domain` changes one flag with the
[revision from the read](../../internals/agent-api.md#existing-app-domains-krl-059).
It does not replace paths or edit credentials.

Check `label_sync` even on exit 0. Verify DNS and the certificate with `domains APP`,
then exercise each affected route. Do not retry a conflict with a fresh revision
without confirming the saved state and the intended change.

## Replace paths or detach an assignment

Read `GET /api/v1/apps/{ref}/domain-paths?host=HOST`, `krill_domain_paths` with
`app` and `host`, or `krill-cli domain-paths APP HOST`. Use the exact saved spelling.
The read needs live organization membership and a recognized token. Both writes need a
stock `operator` token whose owner is still an org admin/owner and instance admin. That
includes existing operators. Neither `write` nor `provision` gains these operations.

Send `PUT /api/v1/apps/{ref}/domain-paths`, `krill_set_domain_paths`, or
`krill-cli set-domain-paths APP` with JSON on stdin (MCP also takes `app`):

```json
{"host":"hooks.example.test","expected_domain_id":17,"expected_revision":"<revision>","mode":"prefixes","paths":["/hook","/api"]}
```

Use `mode: "all_paths"`, explicit `paths: []` and exact `confirm_host` only after the
person approves the proposed catch-all. Blank or root prefixes never mean catch-all.
The operation leaves exposure, HTTPS, protection, redirect and other assignments alone.
A redirecting domain cannot take a path edit.

For a secondary assignment only, use `POST /api/v1/apps/{ref}/domain-detach`,
`krill_detach_domain`, or `krill-cli detach-domain APP HOST --expected-domain-id ID
--expected-revision REV --confirm-host HOST`. REST takes `host`, `expected_domain_id`,
`expected_revision` and `confirm_host` (MCP adds `app`). Show the app, host and impact to the
person and obtain explicit approval before confirming. This is not proof of human presence.

A stale or replaced assignment conflicts; a detached assignment with no replacement is
not found. Never substitute a fresh revision automatically. A lost reply or CLI exit 4
means read before deciding what to do. `label_sync: requested` means a successful
reconciliation attempt, `not_requested` means no existing service to update or no engine,
and `failed` can follow a successful database save. The route is always `unverified`.
Verify the actual backend and redirect before offering a released path to another app;
traffic can still reach the old rule or a neighboring fallback. After a failed detach
sync, an explicitly approved unchanged KRL-059 exposure save on the remaining primary
can reconcile labels without repeating the removal.

[Actions, access and modes](../../internals/agent-api/domains.md) · [API setup](../agent-api.md) · [CLI setup](../krill-cli.md)
