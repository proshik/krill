# Link and alternate runtimes

[Matrix key and mode definitions](../agent-api-coverage.md) · [REST, MCP and CLI guide](../../guides/agent-api/link.md)

Use the explicit ingress allowlists, not the whole stock Link group. App egress is organization-scoped; the operator checks on instance operations must also hold in an open MCP session.

**Fixed ingress is not stock.** The panel needs its configured host and trusted gateway. Only
listed mounts remain; seeing a page is not proof that its ordinary controls work. After bearer
authentication, unavailable writes get 423 and unavailable GET routes are hidden. MCP omits
unavailable tools and locks calls. Fixed REST Deploy needs the selected settled image service,
a different preloaded native tag, supported placement/mounts and no pre-deploy command. It does
not apply env drafts. **Return-only** exposes just operation lookup and return if reachable,
not login, status or Deploy. See the [runbook](../agent-api.md#link-ingress-lifecycle-krl-057).

| Action | Panel | REST | MCP | CLI | Access | Modes | Boundary |
|---|---|---|---|---|---|---|---|
| Role, peers, certificates, code metadata, client, destinations, grants | `GET O/link` | `GET /link` | `krill_link_status` | — | operator | S | Gap [KRL-102] (link): no CLI; codes are not recoverable. |
| Session version, latency, uptime, service rows, effective destinations and grant candidates | `GET O/link` | `GET /link/inventory` | `krill_link_inventory` | `link inventory` | operator | S | Covered: local session IDs, policy only, no dial addresses, service paths or counters. |
| Change role and relay host | `POST O/link/role` | `PUT /link/role` | `krill_link_set_role` | — | operator | S | Gap [KRL-102] (link): CLI missing; may interrupt connections. |
| Issue pairing code | `POST O/link/codes` | `POST /link/pairing-codes` | `krill_link_pairing_code` | — | operator | S | Gap [KRL-102] (link): protected CLI transfer. Never auto-retry or send the secret through a model. |
| Pair client | `POST O/link/pair` | `POST /link/pair` | `krill_link_pair` | — | operator | S | Gap [KRL-102] (link): protected CLI transfer; API fixes link_host:443. |
| Remove peer | `POST O/link/peers/{peerID}/remove` | `POST /link/peers/{name}/remove` | `krill_link_remove_peer` | — | operator | S | Gap [KRL-102] (link): no CLI; name rather than UI peer ID. |
| Forget relay | `POST O/link/forget` | `POST /link/unpair` | `krill_link_unpair` | — | operator | S | Gap [KRL-102] (link): no CLI; client side only. |
| Replace destinations | `POST O/link/destinations`, `POST O/link/destinations/remove` | `PUT /link/destinations` | `krill_link_set_destinations` | — | operator | S | Gap [KRL-102] (link): no CLI; whole set, empty clears. |
| Replace org grants | `POST O/link/grants` | `PUT /link/org-grants` | `krill_link_set_org_grants` | — | operator | S | Gap [KRL-102] (link): no CLI; whole set, empty clears. |
| Inspect app egress | `GET A/` | `GET /apps/{ref}/link` | `krill_app_link` | — | read | S | Gap [KRL-102] (link): no CLI; granted client org only. |
| Save app egress | `POST A/link` | `PUT /apps/{ref}/egress` | `krill_app_set_egress` | — | write | S | Gap [KRL-102] (link): no CLI; granted client org, may affect traffic immediately. |
| Inspect relay traffic | `GET O/link` | `GET /link/traffic` | `krill_link_traffic` | `link traffic` | operator | S | Covered: peer required; compare same counter set, do not attribute overflow. |
| Ingress status and admission | — | `GET /link/ingress` | `krill_link_ingress_status` | `link ingress status` | operator | SF | Exception: no panel lifecycle; not a DNS, TLS or webhook probe. |
| Reserve relay host | — | `POST /link/ingress/reserve` | `krill_link_ingress_reserve` | `link ingress reserve` | operator | S | Exception: no panel lifecycle; expected peer ID required. |
| Release relay host | — | `POST /link/ingress/release` | `krill_link_ingress_release` | `link ingress release` | operator | S | Exception: no panel lifecycle; no IP filter editing. |
| Prepare client | — | `POST /link/ingress/prepare` | `krill_link_ingress_prepare` | `link ingress prepare` | operator | S | Exception: no panel lifecycle; request ID and expected head. |
| Read operation or head | — | `GET /link/ingress/operations/{id}` | `krill_link_ingress_operation` | `link ingress operation` | operator | SFR | Exception: no panel lifecycle; current is read-only. |
| Start trial | — | `POST /link/ingress/start` | `krill_link_ingress_start` | `link ingress start` | operator | SF | Exception: no panel lifecycle; replay only in fixed. |
| Confirm trial | — | `POST /link/ingress/confirm` | `krill_link_ingress_confirm` | `link ingress confirm` | operator | SF | Exception: no panel lifecycle; witness and deadline required. |
| Return | — | `POST /link/ingress/return` | `krill_link_ingress_return` | `link ingress return` | operator | SFR | Exception: no panel lifecycle; no automatic next attempt. Release does not prove readiness. |

## Session inventory (KRL-100)

`Service.LinkInventory` runs `requireLinkOperator` before Link or the rollback check.
Only stock registers this read. `linkRead` sets `no-store`; MCP uses the carrying request's
identity and returns JSON text. The CLI uses the same REST operation, not a sequence of
status and traffic reads. A failed snapshot gives `unavailable`, not an empty inventory.
Log only the failure category, not the database diagnostic.
See [snapshot boundaries](../networking.md#session-inventory-krl-100).

[KRL-102]: ../../../tasks/KRL-102-cli-link-controls.md
