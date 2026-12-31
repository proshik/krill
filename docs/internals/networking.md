# Networking, gateway and domains

How organizations get their own overlay networks, how Traefik routes apps and the Krill UI itself, and how domains, paths, redirects, protection and raw ports work.

## Per-organization networks

every organization now gets its own Docker overlay network, `krill-org-<id>` (`internal/orgnet.Name`), instead of sharing the single `KRILL_NETWORK`. `organizations.network_name` (migration 000042) records it once created; `organizations.network_migrated_at` (migration 000043) records that every one of the organization's services has actually been moved there — `network_name` alone can't carry that, since it is written *before* anything moves. `internal/deploy` (`GetOrganizationNetworkByApp`) and `internal/dbservice` (`GetOrgNetwork`) resolve an app's/instance's org network at deploy time and fall back to `KRILL_NETWORK` when it is still empty. Traefik joins every organization's network plus the base one (`traefik.Reconcile`, replacing the old one-shot `Bootstrap`; idempotent via a spec-fingerprint label so an unchanged spec doesn't force a task recreation on every restart) and is kept in sync as organizations are created (`Server.reconcileGateway`, a `func()`-typed field set by `SetGatewayReconcile` and triggered from `createOrg`, debounced 3s + rate-limited to one reconcile/minute so a burst of org creation can't be used to blip ingress repeatedly). On an existing install, `internal/orgnet.Migrator` runs once in the background **after** the HTTP listener is up (never blocks boot — a full pass can take minutes) and only once Traefik's own reconcile has succeeded (migrating services into networks the gateway never joined would be worse than not migrating): it moves each organization's databases before its apps (an app landing on the new network before its database can't resolve it by name), waits for each batch of databases to actually come up before enqueuing the apps that depend on them (a transient `ServiceStates` error is logged and polled past, not fatal), skips apps that are stopped or were never deployed, and **parks** stopped database instances instead of redeploying them (`orgnet.RunningInstancesFilter` + `dbservice.ParkInstance`: the service is rewritten onto the org network at its current replica count — zero for a stopped one — without starting it or waiting on it; skipping it would not do, because `StartInstance` only scales the existing service and would bring it back up on the shared network), and marks an organization migrated only once every step of its pass has completed — including every app deployment it submitted reaching a terminal status other than `error` (`RedeployApp` returns the deployment id and the migrator polls `ListDeploymentStatuses`; a submitted deploy proves nothing, and one that fails leaves that app on the old network). A partial pass (a failed database listing, a redeploy that errors, an app deployment that fails or is still unfinished when the 30-minute pass deadline expires) leaves the organization unmarked and the *whole* pass is retried on the next boot, not resumed piecemeal. The pass runs in two phases (2026-09-22): first every organization's databases are moved and its app redeploys submitted, then all organizations' deployments are polled together and each organization is marked as soon as its own finish — so one slow organization no longer spends the shared deadline while the ones after it wait unsubmitted; after the deadline one last sweep on a detached context (`finalSweepTimeout`) still records the organizations that did finish, and the mark itself is written on a detached context too. The database phase is still sequential per organization (each batch waits up to 3 minutes for its instances). Moving a service is an ordinary redeploy (`Deployer.EnqueueSystem`, bypassing both the per-app and per-org in-flight caps so the migration itself is never rate-limited by them), so a Dockerfile app is rebuilt (from cache, not `--no-cache`) to move networks — the first start after upgrading an install with several such apps is correspondingly slow. `docker.Engine.NetworkRemove` exists (idempotent, modeled on `NetworkEnsure`) but has no production caller yet — there is no "delete organization" endpoint in the codebase for it to clean up after.

## Panel domain

the UI is a host process, so the swarm provider (labels) cannot route to it; instead Traefik's **HTTP provider** polls Krill at `GET /_krill/gateway/config` (`panel.ProviderPath`) for the UI's routes (`panel.DynamicConfig`: `krill-panel-https` on websecure with `tls.certResolver=le`, `krill-panel-http` redirect-only on web, service → `http://KRILL_ADVERTISE_ADDR:<listen port>` from `panel.Upstream`; routers carry priority 1 000 000 so a tenant app claiming the same host can't tie; with an IP allowlist a higher-priority `krill-panel-machine` router keeps `/webhooks/`, `/api/`, `/mcp` unfiltered). Chosen over a file provider (a bind mount ties Traefik to a host path and breaks on Colima) and over running Krill as a Swarm service (changes the install model) — same dynamic-config shape Dokploy/Coolify write to files. Singleton table `panel_gateway` (migration 000045) holds a random `secret` (`secret.Enc`, created by `panel.EnsureSecret` at startup, replaced if undecryptable) from which **two** HMAC tokens derive (`panel.DeriveTokens`): the *provider* token goes into Traefik's args (`--providers.http.headers.X-Krill-Gateway-Provider=…`; args depend only on config + secret, so the spec fingerprint is stable and `traefik.Reconcile`/`TraefikSpec` take a `PanelProvider` — zero value = provider omitted when `panel.Upstream` fails, e.g. no advertise addr or loopback listen), and the *forwarded* token is stamped by a `headers.customRequestHeaders` middleware on every proxied request (`X-Krill-Gateway`). They must differ — the forwarded token rides on every request through the domain, and `gatewayConfig` 404s any request carrying it. A valid forwarded token is how the server recognizes a gateway request (`Server.viaGateway`/`secureViaGateway` + Traefik's own `X-Forwarded-Proto`, which Traefik strips from untrusted clients): it makes `X-Forwarded-For` trusted for the login limiter (`trustForwardedFor`, per request — `KRILL_TRUST_PROXY` stays for external proxies) and cookies `Secure` (`cookieSecure(r)`; `setFlash`/`setFlashPw`/`setFlashToken` now take `r`), so direct `http://ip:8080` keeps plain cookies and remains the way back. The login page warns when `KRILL_COOKIE_SECURE=true` meets plain HTTP. State `off → pending → active`: saving a host routes it immediately but changes nothing for the direct address; `confirmPanelDomain` accepts only a request on the domain over HTTPS (`onPanelDomain`) **and** a trusted cert (`panel.CheckCertificate` dials `ADVERTISE:443` with SNI — checks the cert only, not reachability; skipped with `KRILL_ACME_STAGING`). **Direct port close** (`closePanelDirectPort`, requires active + on-domain + lockdown already on) rebuilds the control-plane ruleset with `controlPlaneServicePorts(listen, closeDirect=true)` → UI port moves from the public set to `iifname "docker_gwbridge"` (`firewall.BuildManagerRuleset(ips, public, gateway)`), applied via `lockdownControlPlane` with the dead-man switch; `direct_port_close_pending` until `confirmPanelDirectPort` arrives through the domain. `lockdownControlPlane` now drops idle keep-alive conns after Apply (`SetIdleConnCloser` → `srv.SetKeepAlivesEnabled(false/true)`) so a pre-apply connection can't carry the confirmation. The page compares the stored flag with Krill's OWN table only (`directPortDrift` → `firewall.GatewayOnly`); when `inet krill` is missing altogether (msk: the port closed by a hand-made table) it says so (`panel.direct_drift_no_table`) and offers **Record as open** — its own route, `recordPanelDirectPortOpen` (`/panel-domain/direct-port/record`, so a form left open across a rollback reaches no handler that could apply a ruleset), which under `fwMu` requires `firewall.TableAbsent` (a positive `nft list tables` without `inet krill`; Status cannot tell that from an nft error) and only clears the flags (2026-11-25). Coupling with the Firewall page: a lockdown honors `direct_port_closed` and is refused off-domain when it is set; the firewall confirm also finalizes a pending panel close; **Open cluster** resets the flags; the page clears a close whose switch fired. Guards: the domain can't be changed/removed while direct access is closed or closing; apps can't take the panel host (`hostReservedByPanel` in `createApp`/`addDomain`) nor the panel an app's host; an operator on the domain can't save an allowlist excluding their own IP. **HSTS** (migration 000046, `panel_gateway.hsts_max_age`, CHECK: non-zero only while `active`; reset by `SetPanelDomainPending`/`DisablePanelDomain`): the global `panelHSTS` middleware sets `Strict-Transport-Security: max-age=N` only when `secureViaGateway(r)` AND state active AND `RequestHost(r)==host` — `max-age=0` while off, to unwind an earlier policy; never `includeSubDomains`/`preload` (the panel shares a parent domain with unrelated hosts); max-age is limited to `panel.HSTSPresets` (0/5m/1d/1w/30d/1y), set via `setPanelHSTS` (refused unless active). `TestPanelCookiesSecureOnlyViaGateway` pins the per-request Secure decision for both session and flash cookies (direct, direct claiming https, gateway https, gateway http, forged token). `Server.baseURL` prefers `KRILL_PUBLIC_URL`, then `https://<active panel host>`. No basic-auth option (it would eat the `Authorization: Bearer` of API/MCP). Rollback runbook (SSH: `nft delete table inet krill` + `UPDATE panel_gateway …`) lives in `docs/guides/domains.md`. Handlers: `internal/server/panel_handlers.go`, instance-admin routes under `/orgs/{id}/panel-domain`.

## Domains/TLS

*(Phase 5)*

the `domains` table (host UNIQUE, tls, is_primary) is the routing source of truth; `applications.domain` is the denormalized primary. `traefik.AppLabels(serviceName, []traefik.Domain, port, network)` emits per-domain routers — non-TLS on `web`, TLS on `websecure` with `tls.certresolver=le` plus a `web`→HTTPS redirect router (no global redirect). Domain CRUD re-applies labels via `engine.ServiceUpdateLabels` (service-level labels only → no container restart). Traefik bootstrap adds `:443` + the `le` HTTP-01 resolver + the persistent `krill-traefik-acme` volume at `/letsencrypt`. Real ACME issuance is verified manually (needs public DNS); locally TLS stays off and sslip.io domains serve plain HTTP.

## Gateway route exposure

per-domain `domains.exposed` + `domains.paths`. `traefik.AppLabels` skips non-exposed domains — **zero exposed → `traefik.enable=false` (overlay-only, internal)**; exposed + paths → `Host(...) && (PathPrefix(...) || …)` rule (anything else 404); `validPaths` guards against rule injection. **New apps are internal by default** (auto primary domain `exposed=false`, with a "not exposed" warning banner); existing domains were backfilled `exposed=true`. UI: Domains tab has a per-domain Exposed toggle + paths editor. The "who" axis (basic-auth / IP-allowlist) is done — see [Route protection](#route-protection-basic-auth--ip-allowlist) below.

## Route protection (basic-auth / IP-allowlist)

per-domain `domains.basic_auth_users` (htpasswd `user:bcrypthash`, newline-separated) + `domains.allowed_ips` (CIDR/IP, newline-separated; migration 000020). `traefik.AppLabels` attaches middlewares to the serving router (non-TLS `base`, TLS `base+"s"`; the redirect router is left unprotected) in order `ipallowlist.sourcerange` then `basicauth.users` — chained = AND. Admin-gated handlers (`addDomainBasicAuthUser`/`deleteDomainBasicAuthUser`/`setDomainAllowedIPs`) validate username-regex + `net.ParseCIDR`/`ParseIP` (canonicalized), bcrypt via `auth.HashPassword`; passwords/hashes are never logged or shown — logins only. UI: "Access protection" section on the Domains tab (exposed domains only). IDOR/admin-gate tests + a 4-lens adversarial review are green.

## Shared hosts by path

*(2026-10-02)*

implemented on `feat/shared-host-paths`; live
Let's Encrypt acceptance remains in ROADMAP. Apps of one environment can share a host,
with one catch-all and disjoint segment paths. `internal/hostshare.Store` checks and writes
under a per-host PostgreSQL advisory lock; `Add` inherits the host's TLS, `UpdatePaths`
checks its own row without self-conflicts, and `SetTLS` requires the original domain ID
still to exist before changing all rows. `CreateApplication` reserves an exclusive primary
host and inserts app + domain atomically; `SetPanelDomain` uses the same host lock, and
app writes recheck the panel reservation inside it. All domain mutations must preserve
this lock protocol now that `domains_host_key` is gone. Domain claims are row-locked to
prevent deletion during a checked update. The Domains tab lists sibling apps and confirms
host-wide HTTPS; topology ingress labels include paths. See `docs/guides/domains.md`.

## Domain redirect to the primary domain

*(2026-11-16)*

branch `domain-redirect-to-primary`;
live Let's Encrypt acceptance remains in ROADMAP. `domains.redirect_to_primary` (migration
000060, CHECK `NOT (is_primary AND redirect_to_primary)`) makes a non-primary domain answer
every request with a `redirectregex` middleware (`^https?://[^/]+(.*)$` →
`<primary scheme>://<primary host>${1}`, `permanent=true`: Traefik v3.6 sends 301 to GET and
308 to every other method — it has no 308-on-GET option). `traefik.AppLabels` computes the
target from the `Primary` row on every label write, so a primary change moves redirects with
the next label sync; redirect routers are Host-only at catch-all priority (no paths, hidden
metrics paths, basic-auth or allowlist), routed regardless of `exposed`, TLS gets its own
`le` certificate on websecure plus a web router redirecting straight to the target (ACME's
`acme-http@internal` router has priority `math.MaxInt`, so HTTP-01 is never redirected). A
redirect without a primary in the list is not routed. Every label writer converts rows with
`deploy.TraefikDomains` — add new routing fields there. `hostshare.Store.SetRedirect`/
`MakePrimary` run under the per-host lock: a redirect takes its whole host (`Claim.Redirect`
in `Check`, `flash.err.host_redirects`), is refused on the primary (conditional UPDATE + the
CHECK), and **Make primary** (the first way to change `is_primary` after creation) is refused
for a redirecting domain and for a host other apps share, rewrites `is_primary` for every row
of the app and `applications.domain`; it takes an application advisory lock
(`krill.domain-primary:<appID>`) BEFORE the host lock — two primary changes on different
hosts would otherwise deadlock on each other's target row (`TestStoreConcurrentMakePrimary`),
and then locks the `applications` row before any `domains` row (`LockApplicationRow`) — an app
delete takes them in that order via ON DELETE CASCADE (`TestStoreMakePrimaryVersusApplicationDelete`).
Since the primary can now move, `deleteDomain` deletes with `DeleteNonPrimaryDomain`
(`AND NOT is_primary`, 0 rows ⇒ refused), and `CountExposedDomainsByApplication` ignores
redirecting rows. Traefik drops routers of a service without running
tasks (`allowEmptyServices=false`), so a stopped app's redirect 404s — documented, not changed.

### Conditional domain settings

The [domain settings API](agent-api.md#existing-app-domains-krl-059) and the
four UI edits share `hostshare.Store.editDomain`. Like `Store.Add`, they take
the application advisory lock, host lock and parent application row before
any domain rows. Otherwise an insert's foreign-key check can wait on a primary
move while holding a claim needed by a conditional edit. Only the advisory
key folds case; lookup and mutation keep the exact stored host and row ID.
The original domain must still belong to the app. Before the revision check,
the API locks the union of the app and host domain rows in ID order: even an
in-flight protection edit on the old primary must settle first. The revision
binds the app and exact domain ID to the ordered row IDs and PostgreSQL
`xmin` values of the app's domains and the claims on this host. A move of the
primary, replacement under the same name,
new TLS recipient, path or protection edit invalidates a prior read. This is a
short-lived concurrency check, not a durable version across database restores.

Reservations are checked under the host lock. API changes also refuse
`via_relay` on the app or host. In the installed stock service the API holds
`gatewayWriterLock` across the transaction and post-commit label sync, excluding
both ingress start paths. In fixed mode neither adapter admits domain edits.
`host_tls` reconciles every app on the host even if one sync fails. All four
operations reconcile on a repeat with the current revision too, without a new
SQL update. Each sync rereads routing under `AppRouting` and skips Swarm's
`ServiceUpdate` when labels already match; it does not restart containers,
wait for Traefik discovery or verify traffic.

### Conditional paths and secondary detach (KRL-074)

`EditAssignment` coordinates with the existing app advisory and folded host locks, then
locks the target app and tenant-chain rows without waiting (environment clone can already
hold a source app row before reserving a host). Lock the union of app and host domain rows
in ID order. Confirm the current grant after waits, lock it before the effect, and compare
the exact stored host, domain ID and app/host revision. Mixed-case sibling claims are refused;
selection and SQL writes do not fold names. Panel/Link/ingress reservations and any
`via_relay` claim are checked under the host lock. Full replacement runs the shared segment
rules; a second catch-all always conflicts. Detach checks that the target is secondary and
that the app still has its recorded primary. Never publish from the stale request snapshot.

The stock gateway fence covers both commit and post-commit reconciliation. Re-read the app
and domains under `AppRouting`, update only that service's labels, and leave all other claims
alone. A DB commit can succeed before labels are accepted; the result is never a live router
probe. The old route or a different catch-all can serve a released path. Check real traffic
before reassigning it. No automatic rollback, DNS change, deploy, or label replay.

## Raw TCP/UDP published ports

`app_ports` table (migration 000025: `host_port`/`container_port`/`protocol`, `UNIQUE(host_port, protocol)`) → `deploy.App.Ports` → `spec.Ports` (host publish mode; the `internal/docker` layer already supported TCP/UDP via `PortSpec.UDP`). Admin-gated `addAppPort`/`deleteAppPort` validate range 1..65535 + protocol ∈ {tcp,udp} and conflict-check the host port against both `app_ports` AND managed-DB `external_port` (for TCP); tenant chain-check + IDOR. UI: "Published ports" on the Advanced tab. Applied on the next deploy. Deferred: ingress (swarm LB) mode, port ranges, auto-pick, firewall/UFW.

## Krill link

*(2026-11-27, KRL-001: the core; 2026-11-28, KRL-002: egress; ingress KRL-005)*

Two installations linked: a **client** holds one outbound TLS 1.3 connection with mutual
authentication to a **relay**, and both sides multiplex streams over it with
`github.com/hashicorp/yamux`. One role per install (`link_settings.role`: `off` | `client` |
`relay`), set by the instance operator in Settings → Link (`RequireInstanceAdmin`,
`/orgs/{id}/link`) or through the [agent API](agent-api.md#krill-link-krl-004-stage-1) with
an `operator` token backed by live organization and instance admin rights. Package
`internal/link`; the operator page in
`internal/server/link_handlers.go` + `templates/link.templ`; user guide `docs/guides/link.md`.

**Data (migration 000066, additive).** `link_settings` (singleton; gateway/listener certs for
both roles; relay: `link_host`, CA, server cert; client: relay address, SNI, CA fingerprint,
client key and cert), `link_peers` (relay; `name` and `cert_sha256` UNIQUE,
`prev_cert_sha256` for renewal), `link_pairing_codes` (`secret_sha256` UNIQUE, `expires_at`,
`used_at`, `key_sha256`, `issued_cert`) and `link_ingress_hosts` (empty until KRL-005, created
now so the host reservation survives a rollback from stage 2). Every private key goes through
`secret.Enc` in `link.Store`; a pairing secret is stored only as its SHA-256; nothing in these
tables is a live bearer credential, so `statebackup.DumpArgs()` is unchanged (a state restore on
another host clones the client's identity: the relay then refuses the second session as a
duplicate). Code expiry uses the database clock (`now()` in `CreateLinkPairingCode` and
`LockLinkPairingCode`), never the host's. API issuance uses the inserted row's expiry and
is non-idempotent: a repeated request issues a fresh code. API redemption uses
`PairIfUnpaired`, which checks for a saved pair under the same `Service.opMu` as
redemption. It refuses `already_paired` before contacting the relay. Both entry
paths require a stored client role; `SavePaired` rechecks that role under the
settings row lock and cannot change it. The UI's explicit re-pair path is unchanged.
Cancellation closes the temporary yamux session, so it cannot hold `opMu` waiting
for a reply. A retry while the request is live reuses the original key.

**Transport.** The client pins the relay by the SHA-256 of the link CA from the pairing code
(`pinnedTLS`/`verifyPinned`: the server sends `[server, CA]`, the leaf must chain to that CA for
the SNI); system roots play no part. The relay asks for a client certificate
(`VerifyClientCertIfGiven` against its CA) and, after the handshake, looks the certificate's
fingerprint up in `link_peers` on every connection — so removing a peer revokes it at once. The
first stream decides: without a certificate only one `pair` stream is accepted; with one, a
`control` stream whose header is `hello {proto, krill_version}`. The relay answers a JSON line
`hello` or `error{category}`, so the client shows `unauthorized`/`duplicate`/`incompatible`
rather than a bare TLS alert. Every stream starts with a header (1-byte type, 2-byte length,
JSON; `MaxHeader` 4 KB, `HeaderTimeout` 5 s); an unknown or not-yet-supported type is closed
without reading further (yamux v0.1.2 has no public RST) and logged at WARN; at most
`MaxStreamsPerPeer` (1024) per peer, counted with yamux's own `NumStreams` — a stream closed on
one side stays in the session until the other side closes it or `StreamCloseTimeout` (30 s)
resets it, so a peer over the limit loses its whole session (both sides). **Before admission a
connection may send at most 64 KiB** (`budgetConn`): the relay's TLS accepts pairing without a
certificate, and yamux buffers up to 256 KiB per stream that is not read yet, so without the
budget an unauthenticated peer could make the relay buffer that much per stream. yamux keepalive 15 s with `ConnectionWriteTimeout` 30 s,
so an unanswered ping closes the session 45 s after the last answered one. The client
reconnects with backoff 1–60 s, jittered over [d/2, d) (`nextDelay`, `jitter`); every `Wake`
(pairing, Forget) bumps a generation, and an attempt that read the settings before it is
dropped instead of becoming the session. Certificates are renewed over the live session at two
thirds of their lifetime, counted from issue (`needsRenewal`; `NotBefore` is backdated an hour
for clock skew): `renew{csr}` → `cert`; the certificate the session holds stays valid as
`prev_cert_sha256` until the first connect with the new one (`MarkLinkPeerConnected` clears
it). **A session renews once and then reconnects with the new certificate**: a second renewal
while it still ran on the first would retire the stored one in favour of one whose answer might
be lost, and a session left running could outlive both. A session whose answer was lost may ask
again (the relay keeps the session's certificate as previous). The relay records the connect
(`MarkLinkPeerConnected`) before it answers `hello`, and refuses the session when it cannot. The
relay's server certificate is reissued under the same CA 90 days before it expires
(`renewServerIfDueReport`, at start and daily, and whenever the relay is turned on): under the
host lock it re-reads the settings and only replaces the certificate (`SetLinkServerCert`) while
they still name this relay and host, so it never undoes a role change.

**Admission and revocation are serialized per peer ID** (`registry`): a session is registered
under the peer's lock after re-reading the peer by ID (and its fingerprint) and checking that
the relay configuration that accepted the connection is still the running one; `RemovePeer`
deletes the row and closes the live session under the same lock; `unload` (role off, shutdown)
stops serving first and then closes every registered session, so nothing admitted in between
survives; every new stream checks its session is still the registered one. The relay keeps the
latest refused session per peer (`Refusal`: duplicate or incompatible, with the address) for the
page. A pairing checks the running relay and commits under `Relay.gate`, which `unload` takes
before it stops serving, so no code is redeemed after the relay was turned off. `revoke` closes
the peer's session whatever the delete reports (an answer lost after the commit). Operator
changes — role, pairing, Forget — are serialized (`Service.opMu`), so a pairing that answers
late cannot undo a role change or a Forget; a stored role change is applied on a context
detached from the request (`applyAfterWrite`), and `SetOff` stops everything without reading the
settings back. At start a stored role whose listener port turned public is not listened on. One live session per peer: a second attempt pings the first (5 s) and
is refused as `duplicate` while the first answers (shown on the page with its source address —
usually a clone restored from a state backup); a first session that does not answer is closed
and replaced, so a client whose old TCP connection died silently does not wait 45 s.

**Pairing.** `krl1_<base64url(JSON{addr, sni, ca_sha256, secret})>`, created by the relay
operator for a peer name, shown once through the HttpOnly `krill_flash_link_code` cookie, valid
10 minutes and single-use. The client generates its key, dials pinned to the CA without a
certificate and sends `{secret, csr}` on a `pair` stream. `Store.Redeem` is one transaction: the
code row is locked (`FOR UPDATE`), then a conditional UPDATE (`used_at IS NULL AND expires_at >
now()`) records the CSR key's SHA-256 and the issued certificate (CN = peer name, one year) and
the peer is created. A retry with the **same key** before expiry gets the same certificate (the
answer can be lost after the commit; `Client.Pair` retries once on a transport failure and keeps
the key of an attempt that was never stored, by the code's hash, for a later submit of the same
code; dropped only on a final refusal, not on a rate limit or a relay error — the key lives in
memory, so a restart in between still means removing the peer and pairing again), any other key
is refused. Expiry is checked by a separate query after the row lock is held
(`LinkPairingCodeLive`, `clock_timestamp()`): the lock can be granted after the code expired,
`now()` is the start of the transaction, and an expression in the locking query is evaluated
before the wait.
Categories and types the other side sends (pairing and session refusals, renewal answers,
unknown control messages) are matched against the known ones before they are shown or logged. Pairing attempts are limited to 10/min per source address — the address
from the PROXY header, which is trustworthy only because of the next paragraph.

### Session inventory (KRL-100)

The [stock operator read](../guides/agent-api/link.md#inspect-sessions-and-services) uses
`Service.SessionInventory`, not separate calls to `Peers` and `PeerServices`. A short read lock
on `opMu` keeps role, pairing and list edits out of one read-only repeatable-read transaction.
If an edit is in progress, the role disagrees with the running service or the snapshot fails,
return unavailable rather than a partial database result. Capture listener and relay failures
under the same role lock. Run the rollback binary check separately, outside that lock.
Local observations are per connection, not a simultaneous snapshot of the network.
No new dial, ping, manifest publication or counter read.

- `sessionMetrics` belongs to one yamux session. Publish it with `Client.cur` under `Client.mu`
  or after the relay hello succeeds. An old ping goroutine can only update its own cell. A nil
  RTT means no successful ping yet. The ID is random and local; it is neither a credential nor
  shared across the two ends. Omit unrecognized peer-supplied version strings.
- Client offers come from that same live session, **not** the cache `RelayDestinations` keeps
  across disconnects. Client services require a current grant and the token's organization.
  Grant candidates are membership IDs only, not the panel's directory of organizations.
- Read an existing relay registry slot without waiting for a database-backed admission or
  revocation. Contention gives `unknown`; a closed mux is disconnected even before release.
  Read only that session's bounded manifest. It may lag a grant change or omit services to fit
  one control line. Never expose `Path`, join service IDs against local apps, or attach the
  process-wide counters used by the panel. An allowlist match is not evidence of delivery.

### The link listener accepts only PROXY v2 + mTLS with the gateway's certificate

`KRILL_LINK_LISTEN_ADDR` (default `:8445`) is listened on while the role is not `off`
(`link.GatewayListener`); a port the lockdown keeps public (22, 80, 443, the UI port) is refused
for either role (`ListenRequirement`). At most `maxPending` (256) connections are not yet
admitted: a slot is held from accept through the inner TLS until the relay admits, pairs or
refuses the client. Any container on the host can reach it and forge a PROXY header, so
each connection must send a PROXY v2 header (`ReadProxyHeader`: PROXY command, TCP over IPv4/6,
body ≤ 512 bytes; fuzzed) and then complete TLS presenting exactly the gateway's client
certificate (`RequireAnyClientCert` + fingerprint pin); it is closed before its inner stream is
read otherwise, and the header is believed only together with that handshake. The gateway's
client certificate and the listener's certificate are self-signed, created with the role
(`EnsureLocalMaterial`, replaced when they cannot be decrypted) and pinned on the other side:
Traefik gets the listener's certificate as its `rootCAs` for `serverName`
`krill-link-listener`. On a client the listener serves the egress sidecar's connections (below).

### The relay's endpoint is a TCP route merged into `/_krill/gateway/config`

`gatewayConfig` merges `panel.DynamicConfig` (`{}` while the panel domain is off) with
`link.Service.GatewayTCP`: router `krill-link` `HostSNI(<link host>)` on `websecure` with
`tls.passthrough`, service → `KRILL_ADVERTISE_ADDR:<link port>` with `tls: true` through
serversTransport `krill-link-gateway` (`proxyProtocol.version=2`, `tls.serverName`,
`rootCAs`, inline `certificates` of the gateway — the provider's answer is behind its token).
No middlewares: TLS is end to end between the client and Krill. The panel's HTTP routers keep
working beside it (TCP routers are tried first on an entrypoint). The relay role needs what
the panel domain needs (`link.Upstream` → `panel.Upstream`: an advertise address, a non-loopback
UI listener) and a non-loopback link listener, not the panel domain itself.
`TestRelayGatewayOnRealTraefik` (`-tags=integration`) runs the pinned Traefik with the HTTP
provider and pairs a client through it.

### The link host and ingress hosts are reserved under the host lock, in both directions

`hostshare.Reserved` (no lock, for handler pre-checks with a reason: `flash.err.host_reserved_panel`
/ `_link`) and `reservedErr` (under `krill.domain-host:<host>`, called by `Add`,
`ReservePrimaryHost`, `CreateApplication*`, `MakePrimary`, and so by environment cloning; the
host lock key is lower-cased, and the link's own comparisons ignore case as DNS does) check
the panel domain, `link_settings.link_host` while the role is relay, and `link_ingress_hosts`; it
replaced `panelAvailable`. `SetPanelDomain` checks the link hosts; the link host is written by
`Store.ReserveLinkHost` under the same lock, refused while a domain row or the panel holds it. A
release without the link does not know the reservation, so after a rollback a domain can sit on
the link host: **before every publication** `GatewayTCP` re-checks under the host lock
(`LinkHostHolders`: the panel, domain rows and `link_ingress_hosts`) and publishes nothing while
anything else holds it, building the route from the settings re-read under that lock; the Link
page lists the holders (panel, ingress host, or `project/env/app` with a link to its domains tab)
until the operator removes one. `gatewayConfig` also drops the route when the panel row it read
before that check names the same host, so one answer never routes a host both ways. The link
host's key material is chosen inside the same transaction under the settings row lock
(`writeRelay`), so two first enablements cannot each create a CA.

### The link port is gateway-only under lockdown, and Krill never re-applies the firewall

`controlPlaneServicePorts(listen, closeDirect, linkPort)` adds the link port to the `Gateway`
set (`iifname "docker_gwbridge"`) while the role is not `off`, never to the public one. Krill does
not apply the firewall on a role change (the dead-man switch needs the operator's confirmation):
the Link page compares the live ruleset's marker with the one it needs now
(`linkFirewallStale`) and asks to re-apply with a link to the Firewall page, whose drift check
shows the same. Since the gateway-only rule can now carry the link port alone, the panel
domain's direct-port drift asks whether **the UI port itself** is gateway-only
(`portGatewayOnly`), not whether any port is (`firewall.GatewayOnly`, now without a production
caller).

### Ingress storage and gateway prerequisite (KRL-005)

Migration 000069 adds `domains.via_relay` with a false default. `SetViaRelay`
updates the whole host under the host lock, refuses enabling on a row that does
not serve exposed HTTPS, and returns the apps that would need new labels. New
shared rows inherit the flag. `ReplaceIngressHosts` locks the old and new hosts
in canonical order and binds the validated reservations to existing peer IDs in
one transaction. It shares the advisory host locks with application, panel and
link-host claims.

These are storage and gateway building blocks, not an active ingress route.
ALPN offers are not credentials. The client gateway must keep TLS-ALPN handling
separate from the HTTP app path and bind an allowed SNI to that same HTTP host
before Link can forward connections to the shared HTTPS listener. The local
pinned-gateway integration checks the no-challenge path; real issuance and
renewal remain outside this test. Traefik v3.6.1 falls back to its default TLS
options when live routers for a shared host disagree. Per-host TLS options
alone are therefore insufficient while app labels can update separately.

**Opt-in one-host runtime slice (not installed startup wiring).** With explicit
`link.Config` assembly, the relay publishes reserved SNI routes to the existing
PROXY v2 + gateway-mTLS listener. It checks the live peer ID and source ranges
and forwards the unchanged TLS hello over that authenticated peer's yamux
session. The client accepts the ingress stream type only when assembled for it,
rechecks the hello, and forwards to the configured local `:443` only after
`ConfirmIngress`. It requires an exposed `via_relay` TLS host with a live org
grant; client-side IP allowlists and `acme-tls/1` are refused in this slice.

The candidate uses only the HTTP publisher. `IngressPublisher.Protect` adds
the local guard before every HTTP router middleware. The guard binds requests
on the ingress SNI to the same HTTP authority and signs a fresh probe on the
actual HTTPS listener. The witness checks the exact local host-mode Swarm task
and candidate container settings on either side of that probe. Admission is
bound to the paired session, task and generated rules revision; each new
stream rechecks it before forwarding bytes. A background check closes tracked
connections on reservation, grant, or proof loss without waiting for another
request. An invalidated admission does not reopen itself. Direct HTTPS is not
part of that tracking. This is an observed, bounded polling check, not a fence
against independent gateway writers. Gateway installation, ordinary route
parity, cutover, rollback and public certificate handling are not enabled by it.

**App/panel graph parity in the isolated candidate.** `appDomainRoutes` is the
common domain policy for legacy `AppLabels` and `ClientHTTPGraph`. The candidate
renders HTTP routes for both `web` (`:80`) and `websecure` (`:443`), with no
Swarm-provider service references. It combines those app routes with the
existing `panel.DynamicConfig` before applying the guard. Legacy retains its
`le` labels; the owned graph selects `le-alpn` only for serving HTTPS routes
marked `ViaRelay`. Raw TCP/UDP ports remain part of the app's Swarm spec.
`ClientHTTPGraph` keeps the same service, network and port scope checks for
plain fixture bindings. A candidate application uses authenticated helper
bindings instead: each exact server name gets its own HTTPS load balancer and
`serversTransport`, grouped into one weighted app service. Traefik checks the
helper CA and exact name and presents its gateway client certificate. The graph
contains gateway-local certificate/key **paths**, not the gateway private key.
A service cannot mix plain and TLS bindings. Legacy output is unchanged.

**Authenticated client candidate publisher (explicit assembly only).**
`SetClientIngressPublisher` opts the existing provider endpoint into the HTTP-only
candidate. The provider token is required and forwarded requests are refused.
Each poll compiles the panel and app domain policies from one read-only PostgreSQL
snapshot. It returns `500`, not an empty graph, if it cannot complete that read or
bind every routed app. Healthy equal graphs have the same protected bytes and
generation. A changed graph gets a new generation; failure or freshness expiry
retires the old one, even if Traefik still serves it. Link must use the snapshot
publisher's `Observe`, which accepts only the currently ready generation proved
on the live gateway task. Recovery after a failed poll cannot revive an old pin.

**Opt-in replica owner.** `SetClientIngressPublisher` wires the candidate's
`IngressReplicaOwner` to the deployer before it starts. Only this explicit
assembly runs the owner's reconciliation loop. The owner reads persisted client
role, org grants and the full set of eligible HTTPS routes on one host. It
requires a complete, rechecked Swarm replica inventory; partial reads stop
renewals and withdraw readiness, but do not justify removing a helper. The
provider uses the owner's fresh endpoint snapshots only, without Docker calls
or worker I/O under a DB transaction. Positively empty apps are omitted; an
unready app with routes fails the whole snapshot. A path-only host with a live
helper also gets a low-priority HTTPS witness router on `/`: it matches the
nonce header shape, still requires the guard's signature check, and has no app
backend. Ordinary requests on `/` still need an ordinary route. A retained graph
cannot extend a helper lease.

`docker.IngressWorker` matches the manager's exact service, running task and org
overlay to the container, incarnation and IP on `verifiedNodeClient`. The applied
port and revision must agree between controller-owned **task template** labels and
container inspect; the saved editor port, mutable service labels and cached IPs
are not inputs. `StartIngressHelper` selects the canonical org network, verifies
the task and caller's live authorization, and creates an unprivileged standalone
container on that worker from an explicitly supplied local image ID. It shares
only `container:<full-ID>` networking and has a read-only root, no caps, mounts,
Docker socket or published ports. The `krill` internal helper mode starts denied
without loading normal configuration. The boot generates its own TLS key and
sends only a CSR over the exact Docker attach; the authority's issuer key is held
encrypted. The helper listens on the attested private IPv4 overlay address on
`8443` and dials only the applied loopback port, after mTLS has verified the exact
gateway leaf. The data path carries HTTP/1.1 over this authenticated hop; the
frontend gateway can still use HTTP/2.

The attached owner explicitly renews or withdraws the session. Each grant is
bound to a one-use helper challenge, boot and epoch, with a local monotonic bound
from challenge creation (`CLOCK_BOOTTIME` on Linux). An expired or revoked epoch
closes the listener, pending work and both legs of idle and active connections.
Authenticated revoke ACKs after that work has quiesced; only then does normal
cleanup remove the exact owned helper ID, after rechecking the daemon and
incarnation. Loss of the channel is not the deadline mechanism; an unreachable
worker without an ACK is not reported as cleaned up.

Under `AppRouting`, apply and rollback stamp the candidate task template with
its actual port and a revision signed by the running owner. Stop and replacement
invalidate snapshot admission and cancel pending grants before changing the
service; a poll begun before the fence cannot restore an old generation.
The owner verifies worker bindings and DB authorization again before issuing a
grant. Unknown bindings do not get a manager-local or locator fallback. A new
replica gets a fresh helper identity. Revocation and exact-ID cleanup are
separate from admission: if ACK cannot be obtained, the owner can retry with a
verified stop and removal of the same incarnation. An unreachable worker is not
reported as stopped.

The owner is currently single-host, with replicated Swarm services only. New
revisions are keyed by the installation's `KRILL_SECRET_KEY`, with separate
signing context for the host, Swarm cluster and manager IDs. A restarted owner
with the same inputs can verify the task template without a redeploy. A rotated
key, changed identity or old process-local signature does not pass. A valid
revision does not replace the live authorization and exact task/container
checks required to start a helper.

**Prepare a revision without switching the gateway.** The optional
`KRILL_LINK_INGRESS_PREPARE_HOST` is only for the installed Linux systemd unit
on the sole active Swarm manager; worker membership is allowed. Startup verifies the local daemon and that the
gateway is unowned, then checks PostgreSQL for a paired client, a Link grant and
one eligible exposed HTTPS app in a migrated org network. The selected app and
host must still match at apply. Existing manual panel deploys can then record
an applied port and signed revision on that app's task template. Preparation
leaves the stored `via_relay` flag, gateway provider and Link admission alone.
No app rolls out for preparation at startup, and webhook, API and system jobs
do not get preparation labels. A replacement by one of those jobs may remove
prior labels. The helper owner and publisher do not run in preparation mode.

**Same-service trial core.** The controller in
`ingress_trial.go` snapshots the settled legacy spec and exact local ACME volume
on the sole Swarm manager. A distinct recovery process must hold the current
epoch's lock and durably arm the private, authenticated-encrypted journal before
any candidate write. The actor authenticates that journal and verifies the
manager and storage before taking the lock, including after restart. The
controller and recovery process serialize transitions and use the service's ID
and version for writes; the lock is not held while
waiting for convergence. The opt-in trial keeps the host-mode ports and volume,
uses StopFirst with pause on failure, and replaces the Swarm provider/socket with
the guarded HTTP provider. Both stock reconciler call sites share the legacy
writer fence in `docker.ServiceDeploy`; a marker of any value blocks that write.
It does not fence older binaries or arbitrary Docker API writers.

Confirmation requires direct route checks and a signed generation probe on the
actual replacement task. Return uses a versioned, still-fenced StopFirst rollout
of the original spec with pause on failure; only after the restored local task
is settled and binds both ports does a final spec update remove the fence and
restore the original update policy. Direct route readiness is a separate check.
Seeing the original spec after an ambiguous apply is not enough:
return still bumps the version to prevent a delayed write from landing. ACME
files are neither copied nor rewritten by the controller.

**Installed maintenance trial.** The root operator uses `krill ingress
start|status|confirm|return` outside the Krill systemd cgroup. `status` does
not need PostgreSQL or the panel to inspect the legacy service. A trial needs
one local Swarm manager, a paired client with no applications or managed
databases, no live Swarm routing labels, and a pending, unrestricted panel
domain with an existing trusted direct certificate. It is never triggered by
installation or by a change of role.

`start` reserves managed updates and rejects pending update/revert actors. An
authenticated durable intent selects a restricted version of `krill.service`
after the full process has stopped. It serves the old provider graph and a
separate guarded graph on the existing listener, plus the read-only login
page and static assets. The two graphs use the same secret provider header;
proxied provider requests and all writers are denied. There is no Link
listener, deployer, reconciler or updater in this process. Preflight in that
mode rechecks the complete supported graph, the trusted direct HTTP/HTTPS
panel and the live Swarm inventory. Concurrent external root/Docker/DB
writers are not supported.

The enabled `krill-ingress-recovery.service` uses the installed binary, sealed
journal and separate durable key without PostgreSQL or the publisher. It
arms before apply. A successful `start` means a timed **pending** trial proved
its actual serving task and signed generation on `:443` and kept the original
trusted leaf; it does not admit ingress. Expiry restores the legacy service
but leaves the ordinary writers held. `return` checks the restored task,
releases the hold and resumes stock Krill. An unknown journal or spec mismatch
is a refusal, not a fallback to writers. The panel-only trial cannot be
confirmed.

### Installed fixed application ingress

This mode is limited to one paired Linux systemd client with one verified
active local Swarm manager (workers may coexist). Select one deployed manager
replica with one exposed and unrestricted HTTPS app domain and no published
ports. Before gateway apply, the provider must render the selected route and
every supported legacy route. Neighboring apps keep the same route rules and
`le` resolver: the supported legacy binding is one replica with an exact live
label match and a service VIP on its gateway-attached organization overlay.
Unknown routing labels, unsupported graphs, or another service publishing
`:80`/`:443` fail preflight. Unrouted services such as managed PostgreSQL are
not rolled out. The HTTPS panel keeps its trusted route and uses the normal
login, cookie sessions, CSRF checks and organization roles. The installed
router only exposes selected panel pages (organization, project, environment,
application and account) and safe writes such as saving an environment draft.
It does not start the ordinary gateway reconciler or deploy worker. Changes to
the panel domain, app routing and other gateway-affecting controls are locked
before their handlers run. The panel's existing domain must be configured;
the installed runtime does not open a new direct panel entry point. The
stock token-guarded egress provider and Link egress service stay running for
existing outbound selections. They reconnect after the Krill process switch;
open outbound connections do not survive the process restart. No worker
listener is added. The selected app's HTTPS `GET /` must return 200. By
default it needs a system-trusted app leaf already in the local Traefik ACME
volume; its guarded router then does not request a certificate. The explicit
ACME options below allow issuance on an empty store. Only the limited Deploy
variants described below are supported.
Do not change other app settings, the route, cluster or binary, and do not use
external Docker or database writers.

Install the current host release with `install.sh` to install and enable
`krill-ingress-recovery.service`; a UI binary update does not install that
unit. Before preparing a client, build a local native helper image from the
verified installed binary on that manager. Do not assume a release OCI image
contains the same bytes as the standalone binary.

```sh
helper=$(mktemp -d)
mkdir -p "$helper/usr/local/bin"
install -m 0755 /usr/local/bin/krill "$helper/usr/local/bin/krill"
image_id=$(tar -C "$helper" -cf - usr | sudo docker image import -)
printf '%s\n' "$image_id"
```

Use that `sha256:` image ID as `KRILL_LINK_INGRESS_HELPER_IMAGE`. The prepared
helper is checked against the installed binary before startup.

1. On the client set `KRILL_LINK_INGRESS_PREPARE_HOST` and
   `KRILL_LINK_INGRESS_HELPER_IMAGE`, restart ordinary Krill, then use the
   existing manual Deploy in the panel for that app. Wait for it to settle.
   Preparation alone does not select an ingress route or open admission.
2. On the relay enable `KRILL_LINK_INGRESS_RELAY` and restart ordinary Krill.
   As local root with that installation's environment loaded, run
   `krill ingress reserve HOST PEER`. The command **replaces the complete relay
   ingress reservation list** with that one host and already paired peer.
   A reservation alone does not accept traffic.
3. As local root outside `krill.service` on the client, load the installed
   environment and run `krill ingress start`, `krill ingress status`, then
   `krill ingress confirm`. `start` sets the saved route via the host-lock
   store and proves the exact gateway task, generation and trusted app leaf
   while admission is still closed. The default mode pins the original leaf.
   Confirmation records ownership durably; Link opens admission only after a
   fresh proof against the paired session.
4. With the client environment loaded, run `krill ingress return` before
   changing app settings or disabling opt-in. The journal first closes admission;
   restoration needs the client unit stopped and no running owned helper on
   the verified manager. Unknown quiescence leaves the guard in place. The
   legacy gateway then returns on the same service/volume and `via_relay` is
   cleared. With a pinned leaf, Krill verifies the original direct HTTPS
   response on that restored gateway task before releasing ownership. Complete
   `return` before the pinned certificate expires: an expired original leaf or a
   different leaf cannot pass the check, even if the replacement is trusted.
   Correct temporary failures and retry `return` while the original leaf is still
   valid. A failed check leaves the hold in place; there is no certificate bypass.
   Stock Krill resumes only after release; the relay reservation is not removed.
   If the org grant is already gone, remove `KRILL_LINK_INGRESS_PREPARE_HOST`
   from `/etc/krill/krill.env` before `return`; do not stop the maintenance
   process yourself. Otherwise the stock process will fail its preparation
   check and may not reach the regular panel. After `return`, check the stock
   panel directly as well as legacy gateway status, DNS and direct TLS.

**Remote lifecycle (KRL-057).** The [operator API](agent-api.md#link-ingress-lifecycle-krl-057)
is an alternative to the local reservation and trial commands, not to installing
recovery or preparing the app. Enable the agent API on each installation and
keep a separate trusted management path and root recovery access. Do not rely
on the gateway being switched to reach the control plane. The relay's
`ChangeIngressHost` serializes with full list replacements and domain claims
under the list and canonical host locks. It locks Link settings, checks the
paired name and immutable peer ID under key share and locks the reservation
before inserting or deleting one row. The transaction locks the current token,
user and membership and rechecks expiry after the wait. A new reservation has
no source IP filter. A matching reserve leaves its allowlist untouched; a
different owner is never displaced.

Use the installed units without overrides. The only accepted drop-in is the
updater's root-owned `/etc/systemd/system/krill.service.d/10-krill-update.conf`
containing exactly `[Unit]` and `StartLimitIntervalSec=0` on separate lines,
including the final newline. Modified, additional, writable or symlinked
overrides and any recovery unit drop-in fail preflight.

On the client, `prepare` records a short-lived fingerprint of the already
prepared replica, domain, stock gateway, helper identity, pairing and prior
epoch. It neither creates trial keys nor starts the 75-second trial clock.
`start` and `return` run in separately named transient systemd services outside
`krill.service`. The installed executable takes only an internal verb and a
server-generated dispatch ID. The worker claims the current unexpired submission
once, within 30 seconds and for the original service invocation, under the same
update and operator locks as local administration. It rechecks the token, live
roles, installed units, executable and action prerequisites. Both stock gateway
reconcilers and both start paths share a writer lock. Start rechecks the baseline
under that lock before persisting Prepared and holds it through the switch;
a queued reconciler rereads ownership after acquiring it. If the writer lock
wait expires before a hold, the same buffered trigger retries after the normal
cooldown, reading all organization networks again. A durable hold is not a
reason to retry. A process lock cannot
cancel a request already inside Docker. Before deploying the local stock gateway,
Krill syncs `/var/lib/krill/ingress.stock-pending` and its parent directories.
An unacknowledged write blocks both start paths. The next stock reconciliation
bypasses the matching-label shortcut: only an acknowledged deployment clears
this marker. Its newer Swarm version or replacement service ID prevents a late
write against the old version. Do not remove the marker manually.

On a stock installed client configured for preparation, both UI and API grant
revocations check the operator lock without waiting and refuse a held journal.
They do this under the Link settings row lock. After checking the helper image,
start takes that row lock to drain an earlier edit and verifies the granted
organization and app again before Prepared. No DB transaction spans service
stop. Selection rechecks the pairing, application owner and grant under the
host and settings locks before writing `via_relay`; clearing it for local
recovery never needs a grant.

The API worker arms independent recovery before stopping stock. Only the live
fixed controller can confirm an API trial, against the same epoch, witnessed
task and generation. After the final gateway checks, both confirmation and the
return veto take short transactions locking the token, user and membership,
check expiry against the database clock and hold those locks through the file
writes. No network probe or systemd dispatch runs in that transaction.

The root-private `operations` file beside the trial journal is sealed separately
with the installation key and database host, port and name. Changing the
management port, DB credentials or spelling out the default local Docker socket
**after release** preserves history. Live epochs and prepared fingerprints still
bind the exact configuration. Earlier receipts can be read with their original
binding or, after release, with the authenticated journal and verified database
provider; the next save uses the stable binding. For v2 the journal records the
old port and advertised host, not the listen interface. If changing a custom
interface too, first prepare on the original interface to migrate the file.
Local emergency return does
not require a readable receipt. Before replacing an API trial, local start must
save its proven release in history. Keep both files if this fails.

Receipts contain bounded results and actor IDs, never bearer values. Return
persists its veto (file sync, rename and directory sync) under the transition
lock **before** saving Draining.
Admission and startup consult that veto even if an older trial record survives.
Unknown ownership, unreadable records or an unresolved return do not authorize
traffic. Management restart has its own bounded budget, independent of the
restore request. If the worker dies, systemd runs `ingress-resume` as the
transient unit's `ExecStopPost`. Preflight requires a finite effective
`TimeoutStopSec` of at most four minutes for `krill.service` (normally 90 s).
The hook has 270 s inside a 300 s systemd stop budget. It waits for the pending
job without holding the operator lock, then locks and rechecks the current
actor, dispatch, epoch and configuration. It can start `krill.service`, never
cancel its stop, replay the transition or release the hold.
Startup reads the journal: stock after release, otherwise only operation reads
and explicit return on the original authenticated listener for a held return,
a start interrupted before route selection or a pending trial restored by the
watchdog. The same limited API is available when an otherwise valid confirmed
API epoch cannot restore its exact application task outside handoff or rotation.
Krill records proof loss before serving it and never adopts the replacement.
Expiry alone never releases ownership. The watchdog restores without
PostgreSQL or the receipt file; only API trials request management restart.
The restricted listener has no Link client, publisher, helper, login or normal
writes. If the listener, database or credentials are unavailable, use the local
return procedure. Do not delete either file. After release, check stock readiness
separately:
a disabled panel legitimately returns an empty authenticated provider object;
this is never sufficient for a candidate gateway.

**Gateway client certificate rotation.** `krill ingress status` prints
`gateway_client_not_after` and the canonical `gateway_client_sha256`.
This credential authenticates Traefik to the helper; it is neither the helper's
renewable server leaf nor the domain certificate. Before expiry, a root operator
runs `krill ingress rotate-gateway-client` on the installed client. The live
controller serializes with Deploy and return. The helper accepts at most the two
exact client certificates for at most 30 seconds while the same gateway proves
the new key over backend mTLS. The journal commits the new pin before changing
the signed active selection. Old handshakes settle before revocation; existing
admitted connections finish. The gateway, app, domain certificate and Link
session are not replaced by a successful rotation. The fixed guard clears a
pending credential when its verified backend TLS handshake succeeds, not when
the response ends. Its named request cleanup releases the drain count on return
without deferring a local function value in Yaegi.

After an interruption, inspect `krill ingress status` and the service journal.
A restart discards any overlap: before commit recovery uses only the previous
canonical pin, and after commit only the new pin. This recovery can interrupt
Link while Krill is restarting; it is not the normal live cutover. Unknown
ownership stays closed. Do not edit the credential files or journal in place.
A gateway activated with an older guard cannot prove the live transition; use
the installed version's documented return and activation procedure to adopt a
rotation-capable build in a planned maintenance window.

To obtain a certificate at `ingress start`, choose one of these explicit options:

- **Production Let's Encrypt:** Set `KRILL_LINK_INGRESS_ACME_LETS_ENCRYPT=true`
  in the installed client's environment and load it for `ingress start`.
  The app's public DNS must point to the relay, reachable on TCP `:443`.
  The client candidate uses the fixed production directory, the stock contact
  (`KRILL_ACME_EMAIL`, or the admin email) and system TLS roots. Its `le-alpn`
  account and certificates are stored in `/letsencrypt/acme-alpn-public.json`.
  Private ACME settings and `KRILL_ACME_STAGING=true` are refused. There is no
  endpoint or short-duration override in this mode.
- **Private ACME:** Set `KRILL_LINK_INGRESS_ACME_DIRECTORY` to an HTTPS
  directory on a private IPv4 literal and `KRILL_LINK_INGRESS_ACME_CA_FILE` to
  an absolute path to a PEM CA bundle. The client candidate uses the sealed
  roots and its separate `le-alpn` store `/letsencrypt/acme-alpn.json`.
  Only this option supports `KRILL_LINK_INGRESS_ACME_TEST_HOURS` for a private
  test CA.

Both policies are sealed into the installed intent and use the existing volume.
Neither activates on install, ordinary startup, update or role change. The
relay does not run a TLS-ALPN resolver: Traefik v3.6.1 must pass the TLS
handshake through to the client.

A pending app publisher renders the guarded TLS route without `certResolver`
until the existing validation witness accepts the exact settled gateway task.
Swarm does not need a trusted leaf to finish its rollout, so Traefik can serve
TLS while the resolver is withheld; a listening `:443` alone is not readiness
for an order. The first accepted snapshot with `le-alpn` arms issuance. The
Link validation fence and normal admission checks remain unchanged.

Link admits a short, separately capped validation stream for the exact reserved
SNI and the single ALPN `acme-tls/1`. Both ends inspect ClientHello independently;
adding `h2` or any other ALPN is refused. The relay requires the live paired peer
and a reservation and bypasses its source ranges only for this stream. The client
requires the live role and org grant and the journal-owned host-mode gateway
with the expected resolver; a pending trial also requires its armed recovery
actor and an unexpired deadline. The client Traefik terminates TLS-ALPN-01 before
its HTTP routers, so this stream cannot reach the app. Ordinary relay HTTPS is
closed until `confirm`. Both ACME options verify the leaf's hostname and
validity against their selected roots, plus the signed route generation and
exact gateway task. In public mode the served leaf must also match the exact
host's current certificate in the dedicated `le-alpn` store; a trusted stock
`le` leaf alone is not readiness. Neither policy pins the first leaf
fingerprint, so a verified renewal does not require re-confirmation.

On `return`, the original spec and its independent `le`/`acme.json` are restored.
Neither `le-alpn` account nor leaf is copied to `le`. `direct_tls=unverified`
means stock direct TLS was not trusted at the return probe, as expected if the
legacy store never had a usable app leaf; it does not mean that a fallback was
accepted. Before manually replacing or rolling back Krill, complete
`krill ingress return` with the current binary and verify the intended DNS and stock
route certificate. Replacing the binary first can remove the safe return path.

After a clean stop from a settled confirmed journal, a compatible Krill restart
re-verifies its sealed app incarnation, creates a new helper epoch and waits for
the **same confirmed gateway task** to prove the newly published snapshot.
Admission stays closed while Traefik still serves its previous snapshot. A new
Swarm gateway task cannot inherit the old task's confirmation, even with an
identical service spec. An older journal without a confirmed task cannot admit.

Before opening, Krill durably records that admission is running. It clears that
marker only on a coordinated clean stop with no unresolved proof loss or
transition, after all admission checks have stopped. After a crash or an
unconfirmed stop, the remaining marker closes relay admission and new fixed
Deploys even if the gateway recovered or a proof-loss write itself failed. The
ownership hold remains: run `krill ingress return` and start a new trial.

Once admitted, Krill stops forwarding when the current snapshot cannot be
proven. If the snapshot is unavailable or changes during the probe, Krill checks
whether the last admitted generation still serves on the same task. That proof
alone cannot open admission; it only distinguishes a provider polling gap from
loss of the signed route or trusted TLS evidence. A recorded proof loss cannot
be cleared by a later good probe. This does not change the fenced handoff,
ordinary helper lease recovery or certificate renewal on the confirmed task.
The app candidate polls the provider every 500 ms, within the 2-second readiness
lifetime; the ordinary gateway's 5-second interval would leave gaps in
admission. The pending watchdog does not restore a confirmed journal.

The [installed-ingress API allowlist](agent-api.md#agent-api-in-installed-fixed-ingress-krl-052)
includes status, logs, safe config and draft env edits, plus the operator-only
[Link ingress report](agent-api.md#link-ingress-diagnostics-krl-056), operation
reads, start replay, confirmation and return. The report
projects the authenticated journal and existing live observations separately.
`confirmed` in the journal means ownership, not current admission. An `open`
report needs the same paired session across both reads, a still-ready publisher
snapshot, and an ordinary witness for the same task and generation started
**after** the current active target was published. A continuous lease renewal
for the same target preserves that publication; closing a target, expiring its
lease, or publishing a different target invalidates it. Serial volume start
and restore cannot reuse an earlier witness or a drain witness. Confirmation
and the existing Link checks maintain the witness time; diagnostics do not run
them, write the journal or renew the publisher. The diagnostic journal read
is bounded and accepts only regular files. If a check is in progress, the report
can say `unknown` rather than waiting behind a live probe. Return can stop the
API before stock gateway verification and may leave it down if verification
fails; use the local status and return procedure on the client in that case.
This is not a public DNS, TLS, or delivery probe, and does not replace the local
`krill ingress status`
command. The latter opens the journal in a different process and can refuse
its witness after the live controller has recorded running admission; the
refusal alone does not prove that the live controller stopped forwarding.
Special Deploy stays
REST-only: `POST /api/v1/apps/<id>/deploy` with `{"tag":"<local-tag>"}` on the
selected image app. It uses the existing token, write role and ownership
checks and requires a fresh gateway proof. The overlapping-replica Deploy
requires a settled StartFirst replica pinned to the verified manager, one org
network, and no live mounts (including
implicit image volumes), published ports, Swarm configs or Swarm secrets. The
stock placement label is accepted only if it names that manager alone; both
replacement specs add the verified node-ID constraint without changing the
sealed predecessor. Fixed ingress Deploy refuses a configured pre-deploy
command instead of skipping it.
Deploy preserves
literal environment entries from the running task's verified Swarm template
in the replacement app tasks only; saved but unapplied edits are not used.
Swarm environment templates are refused because a standby can expand them
differently. Krill does not put the values in the ingress journal, gateway graph,
logs or API replies. A refused request does not enqueue work, and the new image
must already be loaded on the manager. This is not a continuity guarantee for
StopFirst.

The unchanged guarded gateway route selects one signed, short-lived helper
binding from a protected local file. Readiness proves an HTTPS `GET /` across
mTLS to the exact helper and backend, not just the presence of the signed file.
The probe forwards the verified HTTPS host and scheme and negotiates a reserved
backend ALPN under the same gateway mTLS pin. A full application connection
quota does not consume that probe quota. After an expired lease on a settled
route, the controller re-verifies the exact task and grant under the operator
lock, retires the old helper and proves a fresh candidate before selecting it.
For an unchanged helper the same CSR is reissued halfway through its
24-hour leaf lifetime, only after fresh task attestation on the same attach.
The accepted lease installs the replacement for new TLS handshakes without
restarting the listener. There is no additional listener or raw HTTP backend. Requests select an authenticated helper once; the guard counts
in-flight requests across route handler rebuilds. A signed drain proof from
the live gateway task must see both the new selection and zero old requests
before Krill retires the old helper. The temporary standby serves while the
canonical service rolls to the same image, then the guard repeats the handoff
and drains and removes the standby. Failure before promotion leaves the old
selection and image untouched. The sealed journal records the deployment ID,
immutable image and requested tag, keyed spec fingerprints, and the exact
standby and canonical task identities at the handoff barriers. The canonical
update uses the recorded source service version. A matching already-applied
spec is observed, not updated again, and a missing standby counts as removed
only after the removal phase and a check for remaining tasks and helpers.

The fixed graph reserves `noop@internal` for its one `via_relay` domain and
using a preinstalled leaf suppresses only `le-alpn`. With sealed ACME policy
(private CA or explicit production Let's Encrypt opt-in), Deploy also accepts
an app-owned plain local named volume mounted writable at `/data`, with `/data`
the image's sole declared volume. A preinstalled leaf does not enable this path.
The serial service keeps the exact organization overlay and, if attached, that
application's Link egress overlay. Docker must resolve both by their canonical
IDs and names; extra attachments, aliases or driver options on the app service
are refused. The sealed specs carry the attachments through stop, replacement
and rollback, and the running task and container must agree before admission.
The Link sidecar's own network attachments and aliases are not changed.
Confirmation, handoff and recovery continue to verify the selected name against
the same sealed trust policy (system roots for Let's Encrypt), without pinning
an ACME leaf across renewal. The serial path
never creates a standby service. It removes the active target under the renewal
lock. A signed planned-drain proof of the same gateway task and generation
preserves existing Link streams while refusing new connections and requests;
revocation, session loss, changed identity or missing proof still closes them.
The signed drain check gets a fresh, bounded observation even after the normal
backend probe times out. The old writer stays running without accepting new
requests while the operator-locked worker waits beyond the usual Deploy
mutation budget if needed. It requires `drain-closed`, including
zero accepted requests, before scaling the service to zero. A terminal Swarm task list and no local
container able to access the volume are both required before starting the new
image on the same manager. The journal seals the zero-replica and restart specs
and checks the volume's filesystem identity, live mount and sole writer before
using a new helper. Unready replacements never get admission. They stop at the
same zero-writer barrier before the previous immutable image is restarted on
that volume. An unverified outcome stays closed; neither ordinary nor reverse
rollout rewinds SQLite. Image/schema compatibility must be established
separately. This mode deliberately interrupts Pacer; an HTTP drain does not
prove durability of the application's already-acknowledged asynchronous jobs.

On a client process restart, the installed unit resumes the same deployment
under the operator lock. Enqueue and recovery also use the same PostgreSQL
transaction advisory lock at `READ COMMITTED`: a restart reads the deployment
in a new SQL statement after the lock, not before the preceding transaction
finishes. Enqueue reads the app scope on that same transaction connection.
It stops and removes only detached helpers whose
image, isolation and exact task/container binding it can verify, then brings
up new leased helpers. After standby promotion it re-proves the standby over
the guarded gateway before continuing the canonical rollout. If cleanup was
already recorded, it re-proves the canonical task instead. The requested app tag
and deployment result are committed together before the journal is cleared;
history points to the verified immutable image. When the predecessor's signed
revision names a confirmed release and its runtime matches the replacement
Swarm task, the deployment carries that release and its verified fingerprints
forward. Saved editor drafts are never used as evidence of what ran. Sections
not proven by the handoff, such as placement after the serial manager pin,
remain unknown.
The pre-crash requests and availability during the restart are not guaranteed.

A legacy name-only handoff, unexpected inventory, changed task incarnation,
lost grant, or a create intent with no provable standby remains held. A missing
standby at the create barrier cannot distinguish a not-yet-sent create from a
request still in flight, so it is not retried blindly. `return` and new Deploy
remain locked while the outcome is unresolved.

The gateway's dedicated pinned client mTLS key is a protected local file
inside the read-only plugin mount. Gateway `:80`/`:443`, service ID and the
existing ACME volume are kept. Initial public issuance and the named-volume
Deploy/rollback passed on an isolated Pacer stand; public renewal is unverified.
Multi-node operation, recovery from unverified state, and a general-purpose
control plane while the gateway is owned remain outside this fixed mode.

### Egress (KRL-002)

**Data (migration 000067, additive).** `link_egress_served (application_id, host, port,
deploy_floor)` — the names the sidecar answers for (below); `link_destinations (host, port)` — the relay's one list,
the hard boundary for every peer; `link_org_grants (org_id)` — the client operator's grants;
`app_link_destinations (application_id, host, port)` — an app's saved selection (no FK to the
relay's list: it lives on another installation; a destination the relay dropped stays selected and
is refused). Hosts go through `panel.NormalizeHost` (`link.ParseDestination`), ports
`strconv.Atoi` 1..65535. Queries in `queries/link_egress.sql`.

**Instance list writes (KRL-004).** API replacements validate and canonicalize a complete
set and apply only its difference inside one transaction. `Store.editLinkLists` takes
`LockLinkSettings` for replacements and individual UI edits, including when the list is
empty. Grant replacement also locks the requested organization rows with `FOR KEY SHARE`;
an unknown organization or a rollback-gate refusal on any addition aborts the whole
replacement. Revoking grants does not require the gate. The settings lock also
checks the persisted role rather than trusting the running role alone. An app
save takes `AppRouting` before the settings and app row locks; the role, grant,
app ownership and saved selection are checked in the transaction. Grant writes
never wait for `AppRouting`. Reconciliation runs after commit and after releasing
the app lock.

Successful edits wake the relay list worker (`listsChanged`) or client egress
reconciler (`egressChanged`). An ambiguous COMMIT on a relay edit also wakes the
worker without treating the mutation as successful or retrying it. The worker
and hello read the list after acquiring the settings lock to wait out in-flight
transactions. Under `ctlMu`, `lists` only sends a confirmed set different from
the last successful hello or lists write. Known rollbacks and ordinary no-ops
do not schedule publication.

**Protocol.** Both `hello`s carry `egress: true`; only then does the client send `manifest`
(services: app id, `project/env/app`, destinations — for display only) and the relay send
`lists` (its destinations, also in its `hello`, only to a client that said egress). The relay
writes its `hello` and every `lists` under the session's write lock, reading the list there:
nothing precedes the `hello`, and a later push never sends an older list. One service-owned
worker coalesces list changes. A later list read that fails is retried with bounded backoff
(250 ms to 5 s); each read is bounded (2 s) and cancelled with the session. The list is bounded
(`MaxDestinations` = 50, checked under the settings row lock) so it always fits one control line
(16 KiB). On a client one app holds at most 256 egress streams and all apps together the
session's limit minus 64. In mixed ingress/egress mode that egress budget also leaves
room for the relay's ingress budget (256 at the stock session limit). Ordinary
ingress leaves eight of those slots for TLS-ALPN-01 validation; the relay keeps a
separate global validation bound. A spliced
connection is closed when its session ends (a stream of an ended session reads as EOF, and the
destination may keep its half open). A KRL-001 relay closes the session on an
unknown control message, so neither side sends the new ones to a peer that did not announce
them. An `egress` stream's header is `{host, port, service}`; `service` labels the counters and
pages, it is never a permission.

**Relay checks** (`Relay.serveEgress`), in order, each refusal a WARN with peer, service and
`host:port`, before anything is dialed: `{host, port}` is exactly normalized and on
`link_destinations` (read per stream, so a removal applies to the next stream). Its 5 s
admission context is cancelled by service shutdown, session shutdown or stream FIN/reset.
The admission reader buffers a bounded prefix, joins before the handler reads again, and
replays those bytes. The relay counts the handler until it returns, even if yamux has
already removed the stream. Then the stream's
ClientHello (`ReadClientHello`, fuzzed: TLS records, multi-record hello, ≤ 64 KiB, nothing read
past it) names exactly `host` — no SNI is refused, and so is Encrypted Client Hello (`ErrECH`),
whose visible name is only the front end's — so a compromised client cannot reach another
virtual host behind an allowed name's shared TLS front end; then the relay resolves and dials
through `netguard.DialContext(false)` (10 s): a name resolving to a private, loopback or
link-local address is refused (DNS rebinding towards the relay's own services). The buffered
ClientHello is written on and both directions are spliced (`splice`, half-close per direction).
The guarantee stops at the TLS name: an HTTPS front end routing by the HTTP `Host` can still be
asked for another of its sites (the guide says so). A failed read of the list ends a session's
`hello` (the client reconnects) but never a working session on a later `lists`. Rejected
pre-admission streams share a refusal counter; admitted detail is bounded per peer and globally.

**Client path.** The listener hands the whole PROXY header to the role (`dispatch`): on a client
the connection is the sidecar's, carrying an app's TLS stream. `Egress.serveConn`: identify the
app (`identify`: the PROXY **destination** is the sidecar's task address on the app's own egress
network, the **source** must be a task of `krill-<appID>` on that network; addresses come from
`docker.PrefixNetworks`, cached; a miss refreshes once, at most every 250 ms, then refuses);
read the ClientHello's SNI itself; then `decideEgress` — session up ∧ organization granted ∧
`(SNI, PROXY port)` in the app's **saved** selection ∧ on the relay's last list. The grant and
selection are read from the database for every connection (`LinkEgressDecision`), so revoking a
grant or a destination closes new connections at once, without a redeploy. A refusal resets the
connection (linger 0) and logs a WARN with app id, `host:port` and the reason, never app data.

**Per-app networks and the sidecar.** An app whose *applied* selection is not empty gets its own
overlay `krill-egress-<appID>` (MTU as `orgnet`, through `NetworkEnsure`) as a second network
(`buildSpec`: `Networks = [org network, egress network]`); Traefik still routes it over the org
network through `traefik.docker.network` — never add a `traefik.swarm.*` label beside it, Traefik
v3.6.1 skips a service carrying both kinds (`TestEgressAppAnswersThroughTraefik` proves the label
wins over a provider default Traefik cannot reach). The applied selection is the saved one while
the role is `client` and the organization is granted (`ListAppLinkEgress`), otherwise empty: a
revoke or role off marks the apps "settings not applied". `buildSpec` explicitly attaches an
app's egress network with a nonempty selection and preserves an existing attachment on an
empty-selection deploy (`KeepNetworkPrefix`). Before applying a nonempty selection,
`EgressHook.Prepare` creates the network and waits for the sidecar to serve the required aliases;
a failure fails the deploy. Even an empty-selection update of an existing service registers a
Prepare guard, without creating a network. Each guard belongs to a deployment ID. It stays
through a replicated/global replacement until the app's service ID changes, its `ForceUpdate`
advances, or that exact attempt finishes or is cancelled.
`krill-link-egress` is the pinned Traefik on `node.role==manager`, **DNSRR** (an alias resolves to
the task's own address, so Krill sees the app's task address; a VIP would replace it with the
network's balancer), no docker socket, no swarm provider, **two replicas**. With no task at all
Docker's embedded DNS stops answering for the aliases and forwards the name upstream: the app gets
the real address and its traffic leaves directly — measured on Docker 29.5.2 for DNSRR (at once)
and VIP (after ~10 s) alike, with a name that really resolves (`api.telegram.org`; the design
note's check used `example.com`, which resolved to nothing there, and read as fail closed). So
Krill never scales the sidecar down itself, runs two tasks so one failing leaves the names
answered, and every reconcile redeploys it when fewer tasks run than it should (ERROR in the
log). A manual scale to zero or both tasks down can let traffic leave directly until tasks and
DNS aliases actually recover. The periodic check interval is one minute, not a recovery bound:
reconciles are sequential, and `waitService` can wait up to three minutes for Swarm and still
fail.

The sidecar aliases are the union of the app's **eligible saved ∪ applied ∪ current-spec ∪
preparing** selection and the safety-held names. Applied is the newest successful deployment
that recorded a link section (`ListLatestLinkApplied`; `applied_config.egress` stores `host:port`
beside the digests). A core-release deploy after rollback records no link section and does not
count as an empty selection. `buildSpec` writes the current selection in the app service's
`krill.link.egress` label. An app already attached can begin intercepting a newly saved name
after reconciliation, before Deploy or Apply settings.

`link_egress_served` records names before the sidecar answers for them. The deployment floor
advances on re-selection (in the save transaction) or on Prepare of a deploy that applies the
name. Merely observing an old applied or held name does not advance an existing floor. A name
is eligible to retire only when no selection or Prepare needs it, all attached app tasks run
the current service ID and `ForceUpdate`, and a later successful link-recording deploy omitted
it. Reconcile rechecks the floor under `AppRouting` before changing the sidecar. If a save
or Prepare is in progress, reconcile keeps the alias rather than waiting on that lock.
An attachment with no matching service record still counts as live. Before retirement,
detach or cleanup, `NetworkHasOtherEndpoints` also checks for visible local and overlay
endpoints not represented in the manager snapshot. Orphans retain the current Swarm aliases
without inserting a served row for a deleted application.

When the last destinations retire, the successful no-name deploy first converges while still
attached and refused. Reconcile then conditionally detaches from the same Swarm service
generation. Live tasks and an unsettled Swarm update that can roll back to the old attachment
keep the sidecar and its aliases in place; only an unused network is removed. A fingerprint
recorded before the link section counts as having applied no selection (`withLinkDefault`),
so a first selection after the update shows as not applied. One entrypoint per distinct port; with none the `entryPoints` key is left out (an empty one stops Traefik). Its static
configuration — the HTTP provider `http://<advertise>:<ui port>/_krill/link/egress-config` and its
token, an HMAC of the panel secret under its own label (`EgressToken`) — is a Swarm secret named by
its content and passed as `--configFile`, never in argv or labels; the spec carries a fingerprint
label, so unchanged inputs do not recreate the task. The dynamic configuration routes, per port,
`HostSNI` of the saved destinations of granted organizations (only while the role is `client`)
with passthrough to `<advertise>:<link port>` through a transport with PROXY v2 and the
installation's gateway client certificate inline (on a client the main gateway never gets that
certificate); anything else has no route. A configuration read/decryption error responds with
HTTP 500 so the HTTP provider keeps its last known configuration; an empty 200 signals no
routes or confirmed missing material.

**Lifecycle** (`Egress.reconcile`, at start in any role, on every kick — role, grant, selection,
a finished deploy — and every minute): a network stays while any service other than the sidecar
attaches it or has a task on it, or while its app is being prepared; the sidecar leaves an unused
network and then it is removed; with none left the sidecar service is removed. Removing the
sidecar earlier would make the names resolve to the real addresses (fail open).

**Pages.** The relay lists its destinations and, under each peer, the services of its manifest
with bytes up/down; the client lists the relay's list as sent, the organizations with grant
controls and its services. The app's settings tab has a link card only while the link is open to
its organization (otherwise no card and the POST is 404), with the line that a host is
intercepted on every port. Counters are in memory since the process started.

**Relay traffic snapshots (KRL-055).** The [operator read](agent-api.md#link-traffic-krl-055)
samples the same `traffic` table as the Link page, keyed by relay peer ID,
peer-local service ID and canonical destination. It reads only the selected
peer's detail, plus separate overflow buckets. The table still uses the
256-detail-key-per-peer and 4096-cell global caps. The global catch-all is
outside the table and is shared by untracked keys from every peer. There is no
manifest join or lookup of the remote service ID in the relay's application
table. A counter-set ID belongs to the table, not a session, so reconnecting
does not reset it; replacing the relay process does. No Link wire, TLS, routing,
or egress configuration changes are needed to read it.

**Rollback gate.** Granting an organization and saving an app's selection are refused, with
the reason, while `selfupdate.Updater.RollbackBinary` reports `krill.prev` older than
`link.CoreRelease` (`v0.17.0`, the first tag with the core) or unknown (path unresolved, updater
not wired, `--version` fails, times out or prints no `krill vX.Y.Z`); absent is allowed. The gate
does not revoke an existing grant.

**Limits.** TLS only, exact names, no wildcard, UDP or MTProto; interception is per host, not
per port; the pre-deploy one-off container is not identified as the app and does not use the
link. Krill's own notifications through the link are KRL-003.

### A redeploy keeps every `krill-egress-*` attachment

*(the link core release, v0.17.0 — the rollback target of the egress release)*

That release's `Deployer.buildSpec` sets `docker.ServiceSpec.KeepNetworkPrefix =
deploy.EgressNetworkPrefix` (`json:",omitempty"`); the egress release also sets it for
empty-selection deploys until two-phase detach is safe (see Egress above). `ServiceDeploy`
resolves the running service's attachments to names
(`attachmentNames`, network IDs as Swarm stores them) and carries over those with the prefix,
aliases included (`keepAttachments`), unless the spec attaches that network itself. No such
network exists before KRL-002; afterwards this is what keeps a rollback from the egress release
fail closed — without the attachment and its aliases, the app's DNS returns the real address and
its traffic leaves directly. Hence KRL-002 ships in a later release than this core, and
`docs/install.md` Rollback says what going further back does.

**Logs** carry the peer name, the category and sizes, never keys, certificates, pairing codes or
stream bytes (TLS failures are logged as a category, not the peer's error text).

## Pitfalls

### Traefik is pinned to `v3.6.1`

**Traefik is pinned to `v3.6.1`** (`internal/traefik/bootstrap.go`, const `TraefikVersion`). Versions ≤3.6.0 hardcode Docker API 1.24, which Docker Engine 29.x rejects ("client version 1.24 is too old"), breaking the Swarm provider and all routing. v3.6.1 auto-negotiates the API version. Traefik is configured via CLI args only (no `traefik.yml`); the only mount is the docker socket (read-only).

### A host-mode published port deadlocks a StartFirst update

*(2026-09-13)*

The replacement task binds the same port on the same node, so Swarm leaves it `Pending` ("no suitable node (host-mode port conflict)") and — StartFirst — never stops the old task: the update neither finishes nor fails, the old spec keeps running, and nothing is logged. It hit Traefik (`:80`/`:443` in host mode, pinned to the manager): every gateway spec change after the first create (a new organization, the startup reconcile after an upgrade) silently left Traefik on its old networks. `buildSwarmSpec` now uses StopFirst for any service with a host-mode port (Traefik, raw TCP/UDP app ports, DB proxies — a brief gap instead of a hang), and `traefik.Reconcile` waits for the new task to run and for Swarm to mark the update `completed` (baseline-relative, 3 min — `completed` lands after the 5s update monitor, inside which Swarm can still roll back) and returns an error otherwise, so `gatewayReady` — and with it the org-network migration — means the gateway really joined the networks. Reconcile also refuses to trust a matching spec-hash label while the service's `UpdateState` is still `updating`/`paused`: the label is written with the spec, so an install stuck before the fix carries the current hash and would otherwise never be redeployed.

### Gateway timeouts are explicit and long responses are safe

*(2026-11-21)*

`traefik.gatewayTimeoutArgs` pins Traefik v3.6's own defaults (measured on the pinned image): entrypoint `readTimeout=60s` (reading the whole REQUEST, body included — slow uploads fail), `writeTimeout=0s` (no cap on a response), `idleTimeout=180s` (keep-alive idle BETWEEN requests only), and towards apps `dialTimeout=30s`, `responseHeaderTimeout=0s`, `idleConnTimeout=90s`. `TestGatewayTimeoutsAndAccessLogOnRealTraefik` (`-tags=integration`, ~90s) proves a response silent for 75s is delivered whole over HTTP/1.1 and HTTP/2; a 200s silence was also checked by hand. `KRILL_GATEWAY_ACCESS_LOG` (`off`/`filtered`/`all`, `traefik.SetAccessLog` before the first Reconcile) adds JSON access-log args: `filtered` = status 400-599 OR retried OR duration ≥ 10s (Traefik ORs filters), headers dropped, query strings logged. Any change to these args changes the spec fingerprint, so the first start after an upgrade redeploys the gateway once (stop-first: a few seconds without ingress).

### Shared hosts need explicit priorities

Metrics deny rules can make a catch-all's
rule longer than a path rule. App path routers use 200, catch-all 100 (both below the
panel's 1,000,000), including HTTP-to-HTTPS redirects. `/api` matches `Path(/api)` or
`PathPrefix(/api/)`, never the raw string prefix that also matches `/apiary`. Normalize
legacy trailing slashes and `/` on reads, not only when saving a domain.

### Hidden metrics paths use ``PathRegexp(`(?i)^<path>(?:[/;].*)?$`)``, not `Path`/`PathPrefix`

Case-insensitive backends (ASP.NET) and servlet containers stripping `;` parameters would otherwise serve `/METRICS` or `/metrics;x` through the domain. `internal/traefik`'s `TestHiddenMetricsPathsOnRealTraefik` (`-tags=integration`) runs the pinned Traefik and fails on the old rule.

### An overlay network's `com.docker.network.driver.mtu` is the underlay MTU, not the containers'

*(2026-11-06)*

Containers on the network get the option minus 50 (VXLAN); no option means 1500, hence Docker's 1450. `KRILL_OVERLAY_MTU` is the container-side value and `overlayCreateOptions` adds the 50 — verified by `TestOverlayNetworkMTU` (`-tags=integration`), which reads `eth0`'s MTU inside a container. An existing network's MTU cannot change; it applies only at creation. The nftables ruleset is persisted only on confirm (`/etc/krill/firewall.nft` + `krill-firewall.service`) and carries an empty `krill_rs_<hash>` chain as its identity, which the Firewall page compares live against the ruleset the cluster needs now.

### The firewall dead-man switch has one snapshot per node

*(2026-09-22)*

`firewall.Apply` snapshots the table to `/run/krill-fw-prev.nft` and arms the `krill-fw-revert` timer that restores it. A second Apply before Confirm used to overwrite the snapshot with the unconfirmed ruleset and only then fail on `systemd-run` (the unit name was taken), so the revert put back the change it was guarding. This was hit live by pressing **Close direct access** twice. Now one shell script (`armScript`) refuses while the timer or its service is active (`*firewall.RevertArmedError` carries the revert time), and only then snapshots and arms. The script runs under an `flock` on a fixed fd, so two overlapping Applies can't both pass the check. Every firewall-changing handler also holds `Server.fwMu` (`lockFirewall`, which refuses with "busy" instead of waiting), because they read the stored state, change the host and record the result as separate steps. The snapshot starts with the same `table inet krill { }` + `delete table inet krill` prologue as `buildRuleset`, since a bare `nft list table` restored with `nft -f` appends to the live table instead of replacing it. A ruleset `nft -f` rejects changed nothing, so Apply disarms the switch it just armed. Only `firewall.Open` (**Open cluster**) stops the timer without waiting. **`Confirm` (2026-11-07)** disarms only a timer that is still waiting (`disarmIfArmedScript`; otherwise `ErrRevertFired` and nothing is persisted — the revert may be restoring the previous table right then). `systemctl is-active` on the timer alone can't tell a waiting timer from one whose revert service already runs, and stopping the timer doesn't stop that service, so Confirm and the revert share one protocol: both take an `flock` on `<snapshot>.lock`, Confirm (under it) refuses while the service is active and otherwise leaves a `<snapshot>.confirmed` marker before stopping the timer, and the revert (`revertShell`, under the same lock) exits without touching nft when the marker exists, and otherwise leaves a `<snapshot>.reverted` marker before restoring, which makes Confirm answer "expired" — on real systemd a Confirm that waited for the lock while the revert ran then saw the service inactive and the timer still active, and confirmed a reverted change; `armScript` deletes both markers before arming, and arms the timer with `AccuracySec=1s` (systemd's default of one minute let it fire up to a minute after the revert time the page shows). `TestConfirmProtocolOnRealSystemd` (`-tags=realsystemd`, a privileged systemd container, see the test) checks this on systemd 252 and 257. Once disarmed, Confirm never returns an error for a failed persist (logged; the page's drift note shows it), because callers treat a Confirm error as "not confirmed" while the ruleset would be in force with no revert left. Removing a node opens its firewall (its persisted ruleset would otherwise reload at every boot with nothing in Krill able to open it), under `fwMu` through the Open and the row delete — a lockdown running meanwhile would otherwise apply its ruleset after Open stopped the revert. Swarm ports are bound to the WireGuard interface only with a complete address list (`swarmAddrSet`): a missing address makes binding MORE likely, so any doubt leaves it unbound.
