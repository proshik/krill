# Krill link

The Krill link connects two Krill installations. A **client** — an installation that cannot
reach some foreign APIs directly — keeps one persistent outbound TLS connection to a **relay**
abroad, and both sides carry streams over it. Telegram's Bot API and LLM APIs are the usual
examples: the relay reaches them, the client does not.

Apps on the client reach the hosts the relay allows **through the link, without a change to
their code or environment**: an app calls `https://api.telegram.org` (long polling included) or
`https://api.openai.com` by its usual name, and the connection leaves from the relay. TLS stays
end to end — the relay sees the host, the port and the sizes, never the content or a bot token.
Receiving webhooks through the relay (ingress) arrives in a later release.

## How it works

```
client                                         relay
Krill ── one TCP connection, TLS 1.3 ─────────▶ Traefik :443  HostSNI(link host), passthrough
          (mutual certificates,                    │  PROXY v2 + the gateway's certificate
           multiplexed streams)                    ▼
                                                Krill link listener (KRILL_LINK_LISTEN_ADDR)
```

- The relay has its own private **link CA**. It issues the relay's server certificate for the
  **link host** and a client certificate to every client it pairs. Only that CA is trusted; no
  public certificate is involved.
- The client opens no port. It dials the relay, verifies it against the CA fingerprint from the
  pairing code, and reconnects on its own (after 1 s, doubling up to 60 s) when the connection
  drops.
- The relay checks a client's certificate against its list of paired clients on every
  connection, so removing a client cuts it off at once. A client has one session at a time: a
  second installation with the same identity (a copy restored from a [state
  backup](krill-backups.md)) is refused and shown as a duplicate.
- A client's certificate lasts a year and is renewed over the live connection when two thirds
  of that has passed; the client then reconnects at once with the new one (a second's break). The relay reissues its own server
  certificate under the same CA 90 days before it expires, with nothing to do on the clients.
  The link CA lasts ten years.

## Requirements

A **relay** needs what the [panel domain](domains.md#serve-the-krill-ui-on-a-domain) needs —
`KRILL_ADVERTISE_ADDR` set and Krill listening on a non-loopback address — because its gateway
forwards the link to Krill the same way. The panel domain itself can stay off. It also listens on
`KRILL_LINK_LISTEN_ADDR` (default `:8445`, see [configuration](../configuration.md#gateway)); only
the gateway connects there.

A **client** needs nothing open.

Both sides must run a Krill release with the link. They update independently; a relay refuses a
client whose link protocol version it does not speak, with a clear message on both pages.

`KRILL_LINK_LISTEN_ADDR` must not use a port the firewall lockdown keeps open to everyone (22,
80, 443 or the UI port): the role is refused with that reason, because the listener would then
be reachable from the world rather than from the gateway only.

## Set up the relay

1. Pick a **link host**: a name no app and no panel domain uses, for example
   `link.relay.example.com`. A DNS record pointing at the relay is recommended so the connection
   looks ordinary, but it is not required — clients dial the address in the pairing code.
2. On the relay, open **Settings → Link**, enter the link host under **Make this Krill a
   relay** and confirm. Krill creates the link CA and a certificate for the host, and the
   gateway starts routing it within a few seconds.
3. If the firewall is locked down (Settings → Firewall), **re-apply it**: the lockdown predates
   the link and keeps its port closed to the gateway. The Link page says so until you do. Krill
   never changes the firewall by itself.

The link host is reserved like the panel domain: no app can take it, and it cannot be set while
an app domain or the panel domain uses it.

## Pair a client

On stock Krill with Agent API enabled, an operator can also pair from a trusted
local terminal with [`krill-cli link pair`](agent-api/link.md#pair-two-installations).
Use two explicit saved HTTPS contexts, with a live operator on each installation.
The CLI confirms both installations and uses exactly `link_host:443`; the operator
must verify reachability from the client and no body recording at either API
endpoint or TLS terminator. It does not show or accept a code. Do not run it from
an agent, redirected stream or automation. If a response is lost, inspect both
installations before considering any cleanup; do not repeat issuance. The panel
procedure below is separate and can use a dial address override the CLI does not offer.

1. On the relay, under **New pairing code**, enter a short name for the client (`msk`) and,
   unless the client reaches the relay at `<link host>:443`, the `host:port` it dials (for
   example `203.0.113.10:443`). Create the code and copy it — it is shown once, works once and
   expires in 10 minutes.
2. On the client, open **Settings → Link**, choose **Make this Krill a client**, paste the code
   under **Pair with a relay** and submit. The client creates its key, connects to the relay
   and receives its certificate.
3. Both pages now show the session: connected since, latency, the other side's Krill version
   and the certificate's expiry.

Treat a pairing code like a password while it is valid: whoever redeems it first becomes that
client. Pairing attempts are limited to 10 per minute per address.

## States and errors

The client's page shows its state and the last error by category:

| Category | Meaning |
|---|---|
| `dns` | the relay's address does not resolve |
| `tcp` | the relay cannot be reached, or the connection dropped |
| `tls` | the relay did not prove the pinned CA, or TLS failed (a DPI box in between, an expired certificate) |
| `unauthorized` | the relay does not know this client: it was removed there, or paired again elsewhere |
| `incompatible` | the two releases speak different link protocol versions: update one side |
| `duplicate` | another installation holds this client's session |

If the relay's link host is also held by a domain — possible after a rollback to a release
without the link — the relay does not publish the link route and its page lists both records.
Remove the domain or pick another link host.

On the relay, each client's row shows its session or when it was last seen, its certificate's
expiry and the latest refused session: a second one from another address (a clone restored
from a backup) or a protocol version the relay does not speak.

On stock Krill, an `operator` token with both live admin roles can also read
[`krill-cli link inventory`](agent-api/link.md#inspect-sessions-and-services) on each side.
Compare the connection time and remote version with Settings → Link. The report omits
connection addresses, keys, service paths and counters. It shows only the token organization's
granted services on the client. A session or a policy match does not prove delivery.

## Send an app's traffic through the link (egress)

Both installations must run a release with egress: a relay on the link core release has no
destination list, and a client connected to it says on its Link page that the relay needs an
update (the session shows **connected** either way — that is the link itself; egress is
announced separately).

Three people decide, in this order:

1. **The relay operator** keeps the relay's **destinations** (Settings → Link → Destinations):
   exact host names and ports, the same for every client — for example `api.telegram.org:443`
   and `api.openai.com:443`. This list is the hard boundary: the relay refuses any other
   destination whatever a client asks.
2. **The client operator** grants the link to an organization (Settings → Link →
   Organizations).
3. **An admin of that organization** picks, on the app's **Settings** tab, which of the
   relay's destinations the app sends through the link, saves, and deploys (or **Apply
   settings**). Until then the app shows its settings as not applied.

The first deploy with a selection attaches the app's egress network. If the app is already
attached, saving a newly selected host can start intercepting its connections after the
sidecar reconciles, even before **Deploy** or **Apply settings**. The "settings not applied"
indicator does not tell you when interception begins. Save during the intended cutover window.

While intercepted, the app resolves those hosts to Krill's egress sidecar:

```
app ─ api.telegram.org:443 ─▶ krill-link-egress (on the app's own network)
                               │ SNI, unopened, PROXY v2 + mTLS
                               ▼
                             Krill (client): which app? granted? chosen? on the relay's list?
                               │ egress stream over the link
                               ▼
                             Krill (relay): on its list? SNI = host? resolve, no private address
                               │
                               ▼
                             api.telegram.org:443
```

Example: a Telegram bot with long polling and an app calling an LLM API.

1. Relay: add `api.telegram.org` port `443` and `api.openai.com` port `443` to the
   destinations.
2. Client: grant the bot's organization.
3. Bot app → Settings → **Egress through the link**: tick `api.telegram.org:443`, save,
   deploy. The bot's `getUpdates` and `sendMessage` now leave from the relay; nothing in the
   bot changes. The LLM app: tick `api.openai.com:443` the same way.

Both Link pages show each service with its destinations, whether the relay allows them, and
the bytes carried since Krill started. The relay lists a client's services under its card.

### What stays true when something fails

- **The link is down, a destination was removed from the relay's list or from the app, or the
  organization was revoked:** the app's new connections to those hosts are refused at once. They
  are never sent directly.
- **The sidecar must keep running.** It runs two tasks, and Krill checks every minute and
  redeploys it when fewer run (it logs an error); the new tasks then take up to a few minutes to
  start. Check it with `docker service ls` (`krill-link-egress` at 2/2) and, from the app's
  container, that the host resolves to an address of the egress network rather than the public
  one. Do not scale `krill-link-egress` down or remove it by
  hand: with no sidecar task, Docker's DNS answers the hosts with their real addresses, and the
  apps' connections leave directly until the sidecar is back.
- **A destination removed from the app's selection** stays intercepted (and refused) until a
  successful deploy without it has finished and old tasks have drained. When you remove the
  last destination, the new tasks remain on the egress network during that deploy. Krill then
  detaches the network in a separate Swarm update and keeps its aliases until the old
  attachments are gone. A restart or failed deploy is not proof that a name can be removed.
- **Turning the link off or revoking an organization** marks its apps' settings as not applied
  and refuses new link connections. Their next successful deploy applies an empty selection;
  the same detach and drain sequence applies before connections go directly.

### Limits

- TLS only, exact host names: no wildcard, no IP, no UDP, no Telegram MTProto. A connection
  using Encrypted Client Hello is refused (the name the server acts on would be hidden from the
  checks). The relay's list holds at most 50 destinations.
- The relay checks the TLS server name, not what runs inside TLS: an HTTPS front end that picks
  its backend by the HTTP `Host` header can still be asked for another of its sites. Allow a
  host only if you trust every site behind its front end, or if that front end checks the HTTP
  name against the TLS one.
- The relay's service table comes from the client's manifest, which fits one control line: with
  very many apps or long names the last ones are left out of the relay's view (their traffic is
  not affected).
- Interception is per **host**, not per port: an app that picks `api.example.org:8443` also sends
  its connections to `api.example.org:443` to the link, where they are refused, never sent
  directly. The app's card says so.
- The **pre-deploy command** runs in a one-off container on the organization network and does
  not use the link.
- Each app with egress gets its own network (`krill-egress-<app id>`) and the sidecar sits on all
  of them; an app without egress keeps resolving real addresses. A change of an app's hosts
  restarts the sidecar's task (StartFirst), which can break open connections for a moment; long
  polling and SDKs reconnect.
- Granting an organization and saving an app's destinations are refused while the [rollback
  binary](#rollback) is older than the link core release (`v0.17.0`) or cannot be read: a
  rollback onto a release without the link core would send the apps' traffic directly. The
  pages say why and link to Settings → Updates.
- A client needs what a relay needs for its listener: `KRILL_ADVERTISE_ADDR` set and Krill
  listening on a non-loopback address, because the sidecar reaches Krill that way. The Link
  page says when that is missing. If the firewall was locked down before the client role was
  turned on, **re-apply it** (Settings → Firewall), as on a relay: until then the sidecar cannot
  reach the link listener and every egress connection is refused. The Link page says so.

## Remove a client, forget the relay

- **Remove client** on the relay ends its session and invalidates its certificate. Pairing it
  again needs a new code.
- **Forget relay** on the client erases its key and certificate. Ask the relay operator to
  remove the client too.
- **Turn the link off** on either side closes the listener and the sessions but keeps the
  pairing and the CA, so turning it back on needs no new codes.

## Rollback

A relay rolled back to a release without the link stops routing the link host; clients keep
retrying and reconnect once the relay is back on a release with it.

The link core's deployer (`v0.17.0`) keeps every app's attachments to `krill-egress-*`
networks on a redeploy and its listener refuses egress streams, so rolling back one release from
the egress release fails closed: the apps' connections to their link hosts are refused until
Krill is updated again. Going further back does not: see [Rollback](../install.md#rollback).
One case fails open even one release back: on the core release, **Stop** removes an app that runs
in global placement mode and **Deploy** creates it again, and that release's deployer has no
attachment to carry over — the recreated app is not on its egress network. Do not stop and start
global-mode apps with egress while rolled back; update again first.
That is why egress stays off while `krill.prev` (the binary **Roll back** and the automatic
revert put back) is older than the core release.
