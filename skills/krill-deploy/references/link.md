# Link sessions, pairing and egress

Stock CLI supports `link status`, `set-role`, `remove-peer`, `unpair`,
`set-destinations`, `set-org-grants`, `link app status` and `link app set-egress`,
alongside inventory, traffic and ingress. The controls require an explicit
saved context; use the existing API reads if no CLI context has been set up.
Do not run `link pair` or request, issue, accept or handle a pairing code through
a model. The human operator runs `link pair --relay-context RELAY --client-context CLIENT --peer-name PEER`
locally in a trusted foreground terminal, with two explicitly named HTTPS
contexts. Only the operator can confirm both installations and the channel.

1. Check `krill_whoami` against the intended installation, then read
   `krill_link_status` for the role, connection state, certificate
   fingerprints and expiry, and error categories. Instance-wide Link calls
   require an **operator** token and live organization and instance admin
   rights; an ordinary provision token cannot act on the Link instance.
2. Confirm instance-wide changes with the user before acting. Use
   `krill_link_set_role` with `role` (`off`, `client`, `relay`) and, for a relay,
   `link_host`. `krill_link_remove_peer` takes the relay peer's `name` and
   closes its session. `krill_link_unpair` forgets only the local client pair.
3. For pairing, hand off to the operator. The client must reach **`link_host:443`**
   from its network; status is not a route probe. The operator must also verify
   that the API endpoints and TLS terminators do not record bodies. The CLI has
   no code output or input, and no redirect, proxy, address override, or repeat.
   After an uncertain result check status on both sides: the client saved pair
   and the relay peer and open invitations. `already_paired` does not identify the
   request that took effect. Let a residual invitation expire (ten minutes).
   Do not retry, issue a replacement, remove a peer, or unpair as automatic recovery.
4. To change an instance list, read its current value first and confirm the
   complete desired set, including any removals. On a relay call
   `krill_link_set_destinations` with `destinations` (an array of `host:port`
   strings); on a client call `krill_link_set_org_grants` with `orgs` (an array
   of numeric organization IDs). `[]` clears the whole list. Both replace
   atomically; invalid input leaves the current set intact. The CLI requires
   `--clear` for an empty set, previews removals and waits for an explicit terminal
   confirmation. It does not provide a compare-and-swap guarantee: use a window
   without concurrent edits. The rollback gate can refuse grant additions but
   does not block revocation alone; an ingress guard may still refuse it. Re-read
   after refusal or loss, never resend blindly. Narrowing affects new connections.
5. In a granted client organization, use `krill_app_link` to read the saved
   and offered destinations. **Get explicit production confirmation before
   saving**, not just before deploying: a save can change routes for an app
   already attached to Link egress. With write access, pass `app` and the
   **complete** `destinations` array (such as `["api.example.test:443"]`) to
   `krill_app_set_egress`; use `[]` to clear it. A 404 also covers a missing grant.
6. `pending` compares the saved list with the last successful deployment that
   recorded Link; it is not a reachability check. Only deploy if requested and,
   for production, separately confirmed. After a deploy finishes, read
   `krill_app_link` again and verify connectivity from app behavior.

For session diagnostics on stock Krill use `krill_link_inventory` with `{}`,
`GET /api/v1/link/inventory` or `krill-cli --json link inventory`. Never ask for
keys, connection addresses or a pairing code. Check `operator` and both live
roles (org admin/owner and instance admin) even in an existing MCP session.
A refusal is not a reason to try `provision` or switch ingress modes.

- Check `requirements`, then `client.state` or the exact relay `peer_id` and
  name. Only a connected session has `session_id` and `since`. Compare the ID
  only on the same installation; restart the comparison after reconnect. Missing
  version, latency, offers or manifest means unknown, not zero.
- On the client compare saved services in the token's granted org with the
  current `offered` list and `allowed` flags. `grant_candidates` gives owner
  membership IDs, **not** the full `org_grants` to preserve. Verify revocation
  on the client. The relay manifest can lag or be truncated; service IDs are
  peer-local, never references to relay apps. Check application behavior separately.

For relay traffic compare `krill_link_traffic` snapshots only for the same peer,
filters and counter set. Neither a byte delta nor an open session proves delivery.
For [ingress](../SKILL.md#manage-installed-link-ingress) use the separate recovery
procedure. The REST commands are POSTs under `/api/v1/link/ingress/` with the
same named fields as the tools; operation lookup is `GET /api/v1/link/ingress/operations/{id}`.
Do not repeat a transition on a new ID after a disconnect.

[Context, approval and secret handling](../SKILL.md#four-rules)
