# Link and ingress

Use the stock CLI controls below or the [REST/MCP contracts](../../internals/agent-api.md#krill-link-krl-004-stage-1).
Use a protected operator channel for pairing, never a model conversation.

## Stock Link controls

| Command | Effect |
|---|---|
| `krill-cli -c NAME link status` | Read role, certificates, peers and policy; no code or key. |
| `krill-cli -c NAME link set-role relay --link-host link.example.test` | Set the public Link hostname and relay role. Use `off` or `client` without `--link-host`. May interrupt live Link connections. |
| `krill-cli -c NAME link remove-peer PEER` | Revoke a relay peer and disconnect its session. Does not erase the client's pair. |
| `krill-cli -c NAME link unpair` | Clear the local client pair. Does not remove the relay peer. |
| `krill-cli -c NAME link set-destinations --destination api.example.test:443` | Replace the entire relay allowlist for all peers. Repeat `--destination` for each entry. |
| `krill-cli -c NAME link set-org-grants --org 42` | Replace the entire client grant set. Repeat `--org` for each positive organization ID. |
| `krill-cli -c NAME link app status APP` | Read saved/offered egress and `pending` for an app in a granted client organization. |
| `krill-cli -c NAME link app set-egress APP --destination api.example.test:443` | Save the entire selection, no deploy. Repeat `--destination` for each entry. |

These commands require the explicit saved context; `--server`, `KRILL_SERVER`,
`KRILL_TOKEN`, and `KRILL_CLI_CONTEXT` overrides are refused. No current context or
project pin substitutes for an explicit one. Instance operations require
`operator` and both live roles: org admin/owner and instance admin. App reads need
membership; app writes require live write permission in that org. A missing grant
or foreign app returns 404. Use an app ID or exact `project/environment/app`.

A mutation requires a foreground terminal confirmation, never `--yes`. Review
all additions and removals. Pass `--clear` by itself to replace a set with `[]`;
omitting options is not a clear. A server rollback check can refuse grant additions
and any app egress save, including clear. Removing a relay destination, revoking a
grant, or saving egress on an already attached app can affect **new connections**
before a deploy; existing streams may remain. `pending` compares saved versus last
recorded successful deploy, not live routing. After a conflict or lost response,
re-read before acting; never resend blind. Use a window without concurrent edits:
client rechecks cannot eliminate the race between the final read and write.

### Pair two installations

The operator runs the following locally in a trusted foreground terminal, not
from an agent or automation. It is one command, not two commands carrying a code:

```sh
krill-cli link pair --relay-context RELAY --client-context CLIENT --peer-name PEER
```

Both named contexts must have distinct HTTPS origins and their own `operator`
credentials. Verify the two installations in the preview and confirm that the
client can reach **`link_host:443`** from its network and that neither API endpoint
nor any TLS terminator records request or response bodies. Status does not verify
reachability. The command refuses an unverified channel, a pair already present,
nonterminal streams, `--json`, proxies, redirects, and address overrides. The
code stays inside this process and the verified TLS exchange; there is no
standalone CLI code export, input, or recovery.

If either response is lost, check `link status` on **both** installations: compare
the local saved pair and certificate with the relay peer and open-invitation
metadata. An open invitation may remain until its ten-minute expiry. A saved pair
is not proof of which request succeeded. Never reissue or retry automatically,
and never delete a peer or unpair as automatic recovery. Agree any cleanup with
the operator after inspecting both sides.

Fixed and return-only runtimes hide these reads; direct writes there return
423 `ingress_gateway_locked` when the API is available. A denied CLI preflight
never probes with a write or tries another API route. API off hides the ordinary
routes entirely.

## Other diagnostics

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
