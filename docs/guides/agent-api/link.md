# Link and ingress

Link status, role changes, pairing, peer removal, unpairing, destination and grant
replacement and application egress use the [stock REST/MCP operations](../../internals/agent-api.md#krill-link-krl-004-stage-1),
not CLI commands. Transfer a pairing code only through a protected operator channel,
never in a model conversation. Do not repeat issuance after a lost response.

For an operator on a relay, `krill-cli -c NAME --json link traffic PEER` reads
[traffic counters](../../internals/agent-api.md#link-traffic-krl-055), not delivery
receipts. Compare the same counter set. `link ingress status` is a separate
[admission check](../../internals/agent-api.md#link-ingress-diagnostics-krl-056),
not proof of public DNS or connectivity.

## Inspect sessions and services

Use `GET /api/v1/link/inventory`, `krill_link_inventory` with `{}`, or
`krill-cli -c NAME --json link inventory`. Stock only. Every request, even in an open MCP
session, needs an `operator` token whose owner is still an organization admin or owner and
an instance admin. `write` and `provision` get 403 (CLI exit 6). Disabled API and installed
ingress do not expose the route (404, exit 2); fixed ingress does not advertise the tool and
locks calls. An unavailable snapshot (503) is not a disconnected session.

1. Check `role` and `requirements`. `client` and `relay` describe configuration prerequisites
   (`met`, `advertise_unset`, `ui_loopback`, `link_loopback`, `port_taken`, `invalid_listener`).
   Check `listener_failed` and `relay_certificates_failed` if present. Client `egress` can also
   be `unwired`; `rollback` checks compatibility for additions (`met`, `older`, `unknown`),
   not whether the sidecar is running. `off` has no client or relay data.
2. Read `client.state` or find the `relay.peers[]` entry by `name` **and** `peer_id`.
   Only `connected` has a `session`. Compare `since` (UTC) and optional `remote_version`
   with Settings → Link. `latency_ns` is the latest successful round trip, omitted before
   the first measurement. A measured zero is not a disconnect. Repeat on the same install:
   a new `session_id` means a new connection. IDs differ across ends. `unknown` means a
   peer transition prevented observation; do not treat it as offline.
3. Compare each service's `destinations[].destination` with `offered` (TLS `host:port`).
   `allowed` is membership in that list, not reachability. On the client the list is the
   current egress session's last offer. `null` for the list and decision means unknown,
   not an empty list or a rejection. Client `services` are saved selections in the token's
   granted organization only. `grant_candidates` lists numeric IDs of organizations the
   owner belongs to; `org_grants` is the complete set already granted. Do not replace that
   set with the candidates. After revocation re-read on the client; existing streams may live on.
4. On the relay `offered` is local policy; `services` under each peer is its latest manifest
   (`null` if unavailable). It can be stale or truncated. `service_id` belongs to that peer,
   not the relay. Neither missing rows nor `session.egress` prove anything about delivery.
   Use traffic separately; never assign cumulative counters to one session. Verify the
   intended operation with application evidence.

[Actions, access and modes](../../internals/agent-api/link.md) · [API setup](../agent-api.md) · [CLI setup](../krill-cli.md)
