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
| Role, peers, certificates, code metadata, client, destinations, grants | `GET O/link` | `GET /link` | `krill_link_status` | `link status` | operator | S | Covered: existing codes are not recoverable. |
| Session version, latency, uptime, service rows, effective destinations and grant candidates | `GET O/link` | `GET /link/inventory` | `krill_link_inventory` | `link inventory` | operator | S | Covered: local session IDs, policy only, no dial addresses, service paths or counters. |
| Change role and relay host | `POST O/link/role` | `PUT /link/role` | `krill_link_set_role` | `link set-role` | operator | S | Covered: confirm the change; it may interrupt connections. |
| Issue pairing code | `POST O/link/codes` | `POST /link/pairing-codes` | `krill_link_pairing_code` | `link pair` | operator | S | Exception: CLI issues only as part of a confirmed two-context pair; no export or automatic retry. |
| Pair client | `POST O/link/pair` | `POST /link/pair` | `krill_link_pair` | `link pair` | operator | S | Exception: CLI redeems in the same local process over verified HTTPS; API fixes link_host:443. |
| Remove peer | `POST O/link/peers/{peerID}/remove` | `POST /link/peers/{name}/remove` | `krill_link_remove_peer` | `link remove-peer` | operator | S | Covered: confirm the peer by name, not the UI peer ID. |
| Forget relay | `POST O/link/forget` | `POST /link/unpair` | `krill_link_unpair` | `link unpair` | operator | S | Covered: client side only. |
| Replace destinations | `POST O/link/destinations`, `POST O/link/destinations/remove` | `PUT /link/destinations` | `krill_link_set_destinations` | `link set-destinations` | operator | S | Covered: confirm the whole set and removals; explicit clear. |
| Replace org grants | `POST O/link/grants` | `PUT /link/org-grants` | `krill_link_set_org_grants` | `link set-org-grants` | operator | S | Covered: confirm the whole set; explicit clear; additions require the rollback gate. |
| Inspect app egress | `GET A/` | `GET /apps/{ref}/link` | `krill_app_link` | `link app status` | read | S | Covered: granted client organization only. |
| Save app egress | `POST A/link` | `PUT /apps/{ref}/egress` | `krill_app_set_egress` | `link app set-egress` | write | S | Covered: confirm a complete selection; may affect traffic immediately; no deploy. |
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

## CLI controls (KRL-102)

The new commands resolve only explicitly named saved contexts, without current,
project, server or credential overrides. The CLI uses live REST reads before
mutations, never a cached level. A foreground terminal confirmation covers the
named target and complete replacement, including removals. Re-read before sending;
there is no server CAS between preview and write. Link controls require one bounded
JSON object with the mandatory fields and no duplicate keys. Omitted optional
lists and explicit null lists remain valid. An incomplete preview blocks the write;
a malformed mutation acknowledgment leaves the outcome unknown. CLI errors do
not echo remote bodies or redirect targets. If an API is hidden by its runtime,
the CLI stops at the denied preflight rather than probing with a mutation.

`link pair` runs both REST operations in one process. Preflight uses `whoami` for
identity and `GET /link` for the live operator gate and the roles, and checks both
again after confirmation and after issuance before sending the invitation. A
separate direct HTTPS transport rejects redirects and untrusted certificates,
never prints bodies or headers, and does not replay the secret POSTs. Compare the
issued envelope against the confirmed Link host on port 443, SNI, and CA fingerprint;
never rewrite it. The operator, not status, confirms client-side reachability
and that neither API endpoint nor its TLS terminators record bodies. On an
uncertain result show safe observations from both ends, not a claim of success
or rollback. See the [operator procedure](../../guides/agent-api/link.md#stock-link-controls).
