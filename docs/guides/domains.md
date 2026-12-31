# Domains, HTTPS and access control

Every app gets one generated domain, `<name>.<KRILL_BASE_DOMAIN>`, and can have as many
custom domains as it needs. All of it is managed on the app's **Domains** tab and applied
through Traefik labels, without restarting the app.

## New apps are internal

A new app is **not** reachable from the internet. Its services on the organization's network
can call it by name, but Traefik routes nothing to it until a domain is marked **Exposed**. The
app page shows a warning while no domain is exposed.

## Add a custom domain with HTTPS

1. On the **Domains** tab, add the host, e.g. `bot.example.com`.
2. Point an `A` / `AAAA` record for it at the server's public IP.
3. Mark the domain **Exposed** and enable **HTTPS**.

Traefik obtains a Let's Encrypt certificate through the HTTP-01 challenge, serves the domain
on `:443` and redirects `http://` to `https://`. Certificates live in the `krill-traefik-acme`
volume, so restarts don't request them again and hit rate limits.

Issuance is asynchronous. If a certificate doesn't appear, check that DNS points at the
server, that ports 80 and 443 are reachable, and the `krill-traefik` service logs. While
testing, set `KRILL_ACME_STAGING=true` to use the staging CA. A domain without HTTPS enabled —
like the local sslip.io one — stays on plain HTTP and never triggers ACME.

## Expose only some paths

An exposed domain with no saved prefixes serves every path not claimed by a more specific
route. To publish only part of an existing domain, choose **specific path prefixes**, put one
prefix per line (`/webhook`) and save the complete list. `/api` includes `/api` and `/api/…`,
not `/apix`. A trailing slash is normalized. Changing to **every path** is a separate action
and requires the exact hostname; neither a blank list nor `/` in the prefixes form selects it.
The exposure form changes only visibility. Editing paths does not change TLS, protection or
exposure. Paths cannot be edited on a redirecting domain.

To detach a secondary domain, type its exact hostname and confirm the removal. The primary
and last domain stay attached. A stale form does not overwrite a newer edit: reload and
review before submitting again. Saving or detaching does not verify live traffic. A label
failure can leave the old rule active, and traffic on a released path can reach a neighboring
fallback. Verify the destination before handing the route to another application.

## Several apps on one host

Apps in the **same environment** can share a domain. For example, a frontend serves
`app.example.com` with empty Public paths, and an API serves the same domain at `/api`.
The API receives the `/api` prefix unchanged; `/`, `/apix` and all other unclaimed paths
reach the frontend. Both apps must expose their domain to receive public traffic.

Keep each app's own primary domain. On the API's **Domains** tab, add the frontend's
host and enter `/api` under **Public paths**. The frontend keeps empty paths as the
fallback. The domain list shows the other apps sharing the host and their paths.

A host can have at most one app with empty paths (the fallback). Paths of different
apps must not overlap: `/api` and `/api/v2` conflict, while `/api` and `/apiary` do not.
An internal domain still reserves its paths. Apps in another environment or organization
cannot claim any part of the host. The panel domain remains exclusive.

HTTPS belongs to the host: adding an app inherits its HTTPS setting, and toggling HTTPS
switches every app on that host. Shared domains ask for confirmation listing the affected
apps. Public paths, basic auth and IP restrictions remain separate for each app; an auth
failure on a path does not fall back to the frontend.

**Rolling back to a release without shared-host support:** first give the apps separate
hosts. Older releases overwrite the segment rules and explicit router priorities on a
deploy or domain edit, so keeping a shared host across a rollback can route requests to
the wrong app.

## Redirect a domain to the primary domain

Moving an app to a new host? Keep the old host and let it point to the new one.

1. Add the new host on the **Domains** tab and press **Make primary** on it. The primary
   host must not be shared with other apps. The app link follows the primary domain.
2. On the old domain, tick **Redirect to the app's primary domain** and save.

Every request to the old host, on HTTP and HTTPS, now gets a permanent redirect to
`<scheme>://<primary host>` with the same path and query, e.g.
`http://old.example.org/a?b=1` → `https://new.example.com/a?b=1`. The scheme follows the
primary domain's HTTPS setting. Traefik answers `301 Moved Permanently` to `GET` and
`308 Permanent Redirect` to every other method, so a `POST` stays a `POST`. Its
`redirectRegex` middleware has no option for `308` on `GET`.

- The target is always the current primary domain of the same app. There is no free-form
  URL. After **Make primary** on another domain, redirects point to the new one.
- With **HTTPS** on, the redirecting domain still gets its own Let's Encrypt certificate.
  HTTP-01 challenges reach Traefik before any app route, so issuing and renewing it still
  works. Plain `http://` goes straight to the target in one hop.
- A redirecting domain takes its whole host. It cannot be enabled on a host other apps
  share, and no other app can join its host.
- Exposure, public paths, basic auth and allowed IPs of the redirecting domain do not
  apply: everyone gets the redirect. The settings are kept and apply again when the
  redirect is turned off. Protection and hidden metrics paths of the **primary** domain
  still apply after the redirect, so `/metrics` is never served through the old host.
- The primary domain cannot redirect, and a redirecting domain cannot become primary
  until its redirect is off.
- The primary domain does not need to be exposed here. If the new host is served by
  another Krill, add it unexposed; this Krill only uses it as the redirect target.
- **The app must be running.** Traefik has no routes for a service without running tasks,
  so a stopped app's redirect answers 404. To keep only the redirect, deploy something
  small in the app instead of stopping it.

**Rolling back to a release without redirects:** turn the redirects off first. An older
release ignores the setting: at its next deploy or domain edit the domain goes back to its
own exposure and paths, serving the app instead of redirecting, and other apps may claim
its host again.

## Protect a domain

**Access protection** on an exposed domain adds two independent checks:

- **Basic auth** — one or more username/password pairs. Passwords are stored as bcrypt hashes
  and never shown again.
- **Allowed IPs / CIDRs** — one address or range per line, e.g. `203.0.113.4` or
  `10.0.0.0/8`.

When both are set, a request must pass both. Paths decide *what* is public; protection decides
*who* may reach it.

## Serve the Krill UI on a domain

Out of the box the UI answers on `http://<server-ip>:8080`, in plain HTTP — the admin password
travels in clear text on every sign-in. **Settings → Panel domain** (instance admin only) puts
the UI behind the same gateway and Let's Encrypt resolver your apps use, on a domain of its
own. Nothing has to be edited on the server.

**Before you start:** an `A`/`AAAA` record for the domain points at the control-plane server,
ports 80 and 443 are reachable from the internet, and `KRILL_ADVERTISE_ADDR` is set (the
installer writes it). The domain can't also belong to an app.

1. **Enter the domain and save.** The gateway starts routing it within a few seconds and
   requests a certificate. The status is *awaiting confirmation*, and nothing else changes:
   `http://<server-ip>:8080` keeps working exactly as before.
2. **Open the link the page shows** — `https://<domain>/…/panel-domain` — and sign in there.
   Sessions are per address, so this is a second sign-in, this time over HTTPS.
3. **Confirm.** Krill accepts the confirmation only from a request that actually came through
   the domain over HTTPS, and only once the gateway serves a trusted certificate for it (with
   `KRILL_ACME_STAGING=true` the certificate check is skipped). If the certificate is not
   issued yet, wait a minute and press it again. A check from the server itself would prove
   nothing: the host reaches its own address through loopback even when the outside world
   cannot.

From then on:

- Plain `http://<domain>` redirects to HTTPS, and cookies set on the domain carry `Secure`
  (cookies set on `:8080` don't; both are covered by a regression test).
  **Leave `KRILL_COOKIE_SECURE` off** — requests on `:8080` still get ordinary cookies, so
  signing in there keeps working as a way back.
- Behind the gateway every request comes from Traefik's address. The login rate limiter takes
  the client address Traefik recorded instead — but only for requests that carry a token only
  the gateway adds. A request sent straight to `:8080` can't claim a different address.
  `KRILL_TRUST_PROXY` isn't needed for this.
- Webhook URLs shown on apps use `https://<domain>`, unless `KRILL_PUBLIC_URL` says otherwise.

**Allowed IPs** limit the UI on the domain to your addresses, one IP or CIDR per line.
Webhooks, the REST API and MCP (`/webhooks/`, `/api/`, `/mcp`) stay reachable from anywhere:
GitHub, CI and agents don't come from your addresses, and those endpoints check their own
secrets. Krill refuses to save a list that leaves out the address you are working from. There
is no basic-auth option for the panel. It would take over the `Authorization` header, which
the API and MCP need for their bearer tokens, and the panel already has its own sign-in with a
rate limit.

### HSTS

Without HSTS, a browser that has never seen the panel sends its first request to
`http://<domain>` in clear text and only then gets redirected. **HSTS** (on the same page, once
the domain is confirmed) tells browsers to go straight to HTTPS for that domain. They remember
this for the period you pick, from 5 minutes to 1 year.

- **Off by default.** While off, responses carry `Strict-Transport-Security: max-age=0`, which
  makes a browser forget a policy an earlier setting taught it on its next visit.
- **Start short.** A browser that learned the policy refuses plain HTTP on the domain until it
  expires, and you can't reach a browser that has stopped visiting. Raise the period once the
  domain has proven stable.
- **Only this domain.** The header never carries `includeSubDomains` or `preload`, so hosts
  next to the panel, such as other apps under the same parent domain, are unaffected.
- It is sent only on responses that went through the gateway over HTTPS for the panel's own
  host, never on `http://<server-ip>:8080`. It can't be turned on before the domain is
  confirmed, and changing or removing the domain resets it to off.

### Close direct access

With the domain confirmed and the [cluster firewall](../architecture.md#nodes)
lockdown on, **Close direct access** stops the control plane from accepting `:8080` from the
internet. Only the gateway can reach it after that: its traffic to the host arrives on
`docker_gwbridge`, and the ruleset still lets that in. Start it from the panel opened
through the domain. It works like the lockdown: the change reverts on its own within two
minutes unless you press **Keep direct access closed** on the same page, through the domain.
The confirmation arriving is the proof that the gateway can still reach Krill.
Until you confirm or the change reverts, any other change to the control-plane firewall,
including a second **Close direct access**, is refused, and the message says when the
automatic revert fires. Applying on top would replace the saved state the revert restores.
**Open cluster** on the Firewall page is the only thing that does not wait.
If the ruleset on the host ever disagrees with what Krill has recorded (the port closed on
the host while Krill says it is open, or the reverse), the page says so and offers
**Reopen direct access**, which rewrites the ruleset from the recorded state.

Krill reads only its own table, `inet krill`. If Krill has recorded direct access as closed
but that table is not on the host at all (removed by hand, or never restored after a reboot),
the page says the table is missing instead, and offers **Record as open**. That button only
corrects Krill's record: it applies nothing on the host, and it is refused if `inet krill` is
back by the time you press it or if `nft` cannot list the tables. A firewall Krill does not
manage (UFW, a hand-written nftables table) may still close `:8080` after that, so check the
direct address from outside before relying on it, for example before removing the panel
domain. To have Krill close the port itself, turn the lockdown on again on the Firewall page
and close direct access.

While direct access is closed, the domain can't be changed or removed. Reopen direct access
first. **Open cluster** on the Firewall page reopens it too, and a lockdown started afterwards
leaves `:8080` open until you close it again.

### If the panel is unreachable

- **Direct access still open:** sign in at `http://<server-ip>:8080` and change or remove the
  domain.
- **Direct access closed, the domain is broken** (DNS moved, certificate failing): over SSH,
  remove the lockdown and turn the domain off, then sign in on `:8080`:

  ```sh
  nft delete table inet krill
  docker exec krill-postgres psql -U krill -c "UPDATE panel_gateway SET host='', state='off', direct_port_closed=false, direct_port_close_pending=false"
  ```

  The gateway drops the domain's route on its next poll, within five seconds. (With an
  external state database, run the same `UPDATE` there.)
- **Nothing answers on the domain at all:** check `docker service logs krill-traefik`. A
  message like `Cannot fetch configuration data` means the gateway can't reach Krill at
  `KRILL_ADVERTISE_ADDR:8080`.

## Timeouts, long responses and the access log

The gateway's timeouts are set explicitly (they are Traefik v3.6's own defaults, pinned so an
upgrade can't change them):

| What | Limit | What it means for an app |
|------|-------|--------------------------|
| Reading a request, body included | 60 s | An upload that takes longer than a minute fails. It does **not** limit the response. |
| Sending a response | none | Downloads, server-sent events and streamed responses may run for as long as they like, and may stay silent for minutes; the gateway delivers them whole. |
| Idle keep-alive connection | 180 s | Closes a connection with no request in flight. It does not apply while a response is being sent, nor to an upgraded WebSocket. |
| Waiting for the app's first byte | none | A slow handler is not cut off by the gateway. |
| Connecting to the app | 30 s | |

So a WebSocket or a long stream survives through the gateway. What usually ends one is
something else on the way: the app's own server timeouts (Go's `http.Server.WriteTimeout`, for
one, also cuts a streamed response), or a proxy or VPN on the client side. A WebSocket that
must stay up for hours should still send pings — ten seconds to a minute apart — because
intermediaries outside Krill close quiet connections.

When a response goes missing somewhere between the app and the client, turn on the gateway's
access log with `KRILL_GATEWAY_ACCESS_LOG` in `/etc/krill/krill.env` and restart Krill
(`systemctl restart krill`):

- `filtered` logs requests that ended with a 4xx/5xx status, were retried, or took 10 s or
  more — streams, long downloads and WebSockets, logged when they end.
- `all` logs every request; expect a line per request.

Each request is one JSON line in `docker service logs krill-traefik` (and in your Loki when the
[observability agent](observability.md) ships logs). The gateway's container keeps at most
5 × 20 MB of its own log, whatever Docker's default logging is, so an access log left on can't
fill the disk — but older lines rotate out; ship them with the observability agent to keep
them.

`DownstreamStatus` and `DownstreamContentSize` are the status and HTTP response body bytes the
gateway handed on towards the client, `OriginStatus` and `OriginContentSize` what the app
answered, `Duration` is in nanoseconds. If the gateway handed on every byte the app wrote, look
for the loss further along — between the gateway and the client — though a write the gateway
accepted can still fail on the client's connection, so equal counts are a strong hint, not
proof. For a WebSocket the line records the upgrade and how long the connection lasted; the
frames bypass these counters. Request headers (cookies, `Authorization`) are not logged; the
client address and the path **including its query string** are, so an app that takes secrets in
the URL will have them in the log.

## Raw TCP and UDP ports

For services that don't speak HTTP — an SSH port for Gitea, mail, DNS, a game server — publish
a host port straight into the container in the app's **Settings** tab, **Published ports**. These ports bypass
Traefik and the organization network isolation, and they apply on the next deploy.
