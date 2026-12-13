---
id: KRL-005
title: Входящий трафик Krill Link — доступ к домену приложения через ретранслятор со сквозной передачей TLS до клиента
kind: feature
status: backlog
priority: 2
component: krill
depends_on: [KRL-002, KRL-004]
touches:
  - CHANGELOG.md
  - cmd/krill/main.go
  - cmd/krill/ingress.go
  - cmd/krill/ingress_cli_integration_test.go
  - cmd/krill/ingress_maintenance.go
  - cmd/krill/ingress_maintenance_test.go
  - cmd/krill/ingress_prepare.go
  - cmd/krill/ingress_app.go
  - cmd/krill/ingress_handoff.go
  - internal/api/actions.go
  - internal/api/service.go
  - internal/config/config.go
  - docs/configuration.md
  - docs/install.md
  - test/acceptance/accept/runbook.go
  - install.sh
  - internal/selfupdate/ingress_fence.go
  - internal/selfupdate/updater.go
  - internal/selfupdate/updater_test.go
  - internal/traefik/ingress_status.go
  - internal/traefik/ingress_installed.go
  - internal/database/migrations/000069_domain_via_relay.up.sql
  - internal/database/migrations/000069_domain_via_relay.down.sql
  - internal/database/queries/domains.sql
  - internal/database/queries/link_ingress.sql
  - internal/database/gen/domains.sql.go
  - internal/database/gen/link_ingress.sql.go
  - internal/database/gen/models.go
  - internal/database/gen/querier.go
  - internal/hostshare/ingress.go
  - internal/hostshare/ingress_test.go
  - internal/hostshare/store.go
  - internal/hostshare/via_relay.go
  - internal/hostshare/via_relay_test.go
  - internal/link/**
  # Per-task ingress helper: verified task provenance and exact-ID worker attach.
  - internal/docker/ingress_worker.go
  - internal/docker/ingress_worker_test.go
  # Authenticated snapshot checkpoint: reuse the provider route and witness;
  # compile persisted domain policies without trusting HTTP labels or raw locators.
  - internal/server/panel_handlers.go
  - internal/server/client_ingress_provider.go
  - internal/server/client_ingress_provider_integration_test.go
  - internal/server/client_ingress_lifecycle_integration_test.go
  - internal/server/client_ingress_helper_delivery_integration_test.go
  - internal/server/client_ingress_release_gate_integration_test.go
  - internal/deploy/store.go
  # Candidate replica lifecycle: stamp only at apply and fence under AppRouting.
  - internal/deploy/deployer.go
  - internal/deploy/stop.go
  - internal/deploy/ingress_test.go
  # Exact same-service trial writes, legacy writer fence, and independent pending return.
  - internal/docker/client.go
  - internal/docker/ingress_gateway_test.go
  - internal/traefik/ingress_trial.go
  - internal/traefik/ingress_trial_test.go
  - internal/traefik/ingress_trial_integration_test.go # Real same-service :443 and independent journal reader/writer process.
  - internal/traefik/ingress_trial_reboot_integration_test.go # Host reboot fixture only, reusing the trial controller and recovery actor.
  - internal/traefik/ingress_snapshot_test.go
  - internal/traefik/ingress.go
  - internal/traefik/ingress_snapshot.go
  - internal/traefik/labels.go
  - internal/traefik/app_graph.go
  - internal/traefik/app_graph_test.go
  - internal/traefik/ingressguard/**
  # HTTP/2 and local TLS-ALPN gate: reuse the paired Link test and offline CA.
  # The runner stages the CA only inside DinD; its URLs must keep the TLS scheme.
  # The runner also stages the disposable upstream TLS proof in the same DinD.
  - internal/traefik/testdata/ingressgate/run-link-path.sh
  # Multi-node worker proof: test orchestration and fixture processes only.
  - internal/link/ingress_worker_tls_integration_test.go
  - internal/link/ingress_worker_tls_process_integration_test.go
  - internal/link/ingress_upstream_tls_integration_test.go
  - internal/traefik/testdata/ingressgate/server/main.go
  - internal/traefik/bootstrap.go
  - internal/traefik/bootstrap_test.go
  - internal/traefik/ingress_acme_integration_test.go
  - internal/traefik/ingress_gate_integration_test.go
  - internal/traefik/ingress_publisher_isolation_integration_test.go
  - internal/traefik/testdata/ingressgate/plugins-broken/src/krillgate/guard.go
  - internal/traefik/testdata/ingressgate/plugins-local/src/krillgate/.traefik.yml
  - internal/traefik/testdata/ingressgate/plugins-local/src/krillgate/guard.go
  - docs/internals/networking.md
harness: any
reviews: {spec: 0, code: 2}
created: "2026-11-27"
---

## Goal

A webhook (Telegram, Stripe, GitHub, anything over HTTPS) reaches an app on the
client install: the host's DNS points at the relay, the relay passes the TLS
connection through the link without decrypting it, and the client's Traefik
terminates TLS with its own certificate. The relay never sees plaintext or a
webhook's `secret_token` (owner decision: passthrough, certificate on the client).

## Accepted experimental release scope (v0.19.0)

Release one opt-in HTTPS app per paired Linux/systemd client, with TLS passed
through the relay and terminated by the client's Traefik. The installer must
supply the recovery unit; the operator explicitly prepares the app, reserves
its host on the relay, and runs `start` and `confirm`. An accepted serial Deploy
may briefly interrupt the selected app. Use `return` before changing the active
installation. The wider acceptance below remains open: this release does not
add the general-purpose UI/API, shared-host or allowlist controls, or promise
compatibility with arbitrary browsers, sites or stateful images.

- [x] Browser self-update replaced the binary, migrated the existing PostgreSQL
      schema, and confirmed startup; it did not install the recovery unit.
- [x] Re-running the installer verified the download, preserved the existing
      configuration and database, and installed the enabled recovery unit.
- [x] The installed client and isolated relay refused HTTPS before `confirm`,
      served a complete verified app POST after it, and restored direct HTTPS
      and closed relay admission on `return` without replacing the service.
- [x] The tested Pacer upgrade and failed candidate used the same named `/data`
      volume with no overlapping writers; the prior image recovered without
      restoring a data snapshot. This is not a schema rollback guarantee.

A browser that offers ECH was refused in the tested direct-browser path.
Public certificate renewal, the broader acceptance below, and production
activation are not covered by these results.

## Acceptance

Original scope; not the experimental release gate.

- [x] WHEN the migration runs THEN it adds `domains.via_relay BOOLEAN NOT NULL DEFAULT
      false`, additive only (`link_ingress_hosts` already exists from KRL-001).
- [ ] WHEN the relay operator adds an ingress host for a peer THEN it is validated like
      a domain and written through `hostshare` under the host lock, refused when the
      relay's panel domain, an app domain or the link host holds it (the reserved-host
      check of KRL-001 already reads this table, so it binds in both directions); an
      optional IP allowlist is CIDR/IP, canonicalized, entered by hand (the guide
      points to Telegram's documented webhook subnets,
      https://core.telegram.org/bots/webhooks, instead of copying them). The
      relay sends each peer the hosts it owns in `control`.
- [ ] WHEN an ingress host exists THEN the relay's `/_krill/gateway/config` routes
      `HostSNI(host)` on `websecure` with passthrough and **no middleware** to the
      authenticated gateway listener (PROXY v2 + gateway client cert, KRL-001); Krill
      reads the SNI and the ALPN list from the ClientHello, finds the peer (none or no
      session → close) and applies the host's allowlist itself to the PROXY v2 source
      address — except a connection whose ALPN is exactly `[acme-tls/1]` (RFC 8737's
      validator), which passes so Let's Encrypt can validate and renew while the
      allowlist is on. Traefik's TCP `ipAllowList` is not used: it would also drop the
      validator, and Traefik v3.6.1 refuses an ``ALPN(`acme-tls/1`)`` rule. Then Krill
      opens an `ingress` stream `{host, src}`; the client IP goes to the relay's log.
- [ ] WHEN the client receives an `ingress` stream THEN it accepts it only for its own
      host with `via_relay`, dials its gateway at `KRILL_ADVERTISE_ADDR:443` and joins
      the streams.
- [ ] WHEN `traefik.TraefikSpec` is built for the role `client` THEN it carries a second
      resolver `le-alpn` (`tlschallenge`, its own storage file in the
      `krill-traefik-acme` volume); for any other role it does not — a relay with a
      TLS-ALPN resolver answers `acme-tls/1` itself and breaks the passthrough. A role
      change into or out of `client` redeploys the gateway once (StopFirst), and the
      Link page warns before it. `traefik.AppLabels` uses `le-alpn` instead of `le`
      for a `via_relay` host; the flag travels through `deploy.TraefikDomains`.
- [ ] WHEN an org admin of a granted organization turns on "receive through relay"
      THEN it applies to the whole host, like TLS (`hostshare.SetTLS`): a new
      `hostshare.SetViaRelay` sets `domains.via_relay` on every row of the host under
      the host lock; the card warns when other apps share the host; it is accepted
      only for an exposed TLS host the relay sent to this peer; the card shows the
      state (relay accepts / host not allowed by relay / no session).
- [ ] WHEN a `via_relay` host has its own `domains.allowed_ips` THEN it keeps applying
      on the client to both the direct path (`:443` is published in host mode) and the
      tunnel, and `AppLabels` adds the address the client's Traefik sees Krill's
      connections from (pinned by the integration test); the relay's allowlist is an
      extra filter on the relay path only, and the card and the guide say so. The
      domain's allowlist field stays visible.
- [ ] WHEN the agent API is used THEN `krill_link_set_ingress_hosts` /
      `PUT /api/v1/link/ingress-hosts {hosts: [{host, peer, allowed_ips}]}`
      (operator, relay) and `krill_domain_set_via_relay` /
      `PUT /api/v1/apps/{app}/via-relay {host, enabled}` (write, granted
      organization; `via-relay` is added to `refShapedVerbs`) work like the stage 1
      operations.
- [ ] WHEN docs are updated THEN networking.md, the domains and link guides describe
      the path, both allowlists and the direct path, and `docs/install.md` Rollback
      says that a release without the link writes `le` again, so a renewal of such a
      host fails (90-day certificate) until the release is back.

## Checks

- Unit: relay dynamic config (no middleware); the ingress allowlist decision by source
  address and ALPN (`[acme-tls/1]` only passes; `[acme-tls/1, h2]` does not);
  `TraefikSpec` args per role; `AppLabels` resolver choice and the Krill address in
  the allowlist; `SetViaRelay` on a shared host.
- Integration on real `traefik:v3.6.1`: the relay gateway passes an ingress host
  through; `acme-tls/1` with that SNI reaches the backend through the relay (no
  TLS-ALPN resolver there); the client's Traefik with `le-alpn` serves an
  `acme-tls/1` connection itself and never routes it to an HTTP router; the panel and
  app HTTP routes still answer; an end-to-end ingress stream through two in-process
  link endpoints to a local Traefik; the address Traefik sees for Krill's dial is
  recorded and allowed.
- `make generate`, `make test`, `make lint-migrations`.

## Limits / non-goals

- No HTTP-01 and no `:80` through the relay: verified 2026-11-27, the relay's
  built-in ACME router answers 404 to a foreign host's challenge path, and
  `allowACMEByPass` would hand the relay's own challenges to its app routers.
- No TLS termination on the relay; no client IP for the app (PROXY v2 into the
  client's Traefik is deferred).
- Real Let's Encrypt issuance and renewal over TLS-ALPN-01 are checked in KRL-007.

## Context

- Verified 2026-11-27 on `traefik:v3.6.1`: `acme-tls/1` through a passthrough
  `HostSNI` route reaches the backend when the relay has only an HTTP-01 resolver,
  and is answered by the relay itself (`unrecognized name`) once a `tlschallenge`
  resolver is added; ``ALPN(`acme-tls/1`)`` in a TCP rule is rejected ("not
  allowed"); Traefik starts with two resolvers.
- `internal/traefik/labels.go:174,185,229`, `internal/traefik/bootstrap.go`
  (`TraefikSpec`, host-mode `:443`), `internal/hostshare/store.go:158` (`SetTLS`),
  `internal/deploy/store.go` (`TraefikDomains`), `internal/panel/panel.go`.

## Implementation plan and gates

1. Add `via_relay` with a backward-compatible default. Persist shared-host changes
   and peer-owned reservations under `hostshare` locks; cover collisions and rollback.
2. Verify the pinned gateway locally before enabling traffic: ACME validation must
   stay in the resolver, and authorizing an SNI must not admit a different HTTP host
   on the client. Confirm the source address seen at the host-published client port.
   If any boundary is not proven, leave the dependent route and enablement disabled.
3. Wire relay publication and admission and client stream admission to the live role,
   session, ownership and allowlists. Then expose the controls through the Domains
   and Link pages and the stage 1 REST/MCP patterns.
4. Regenerate, verify on real disposable PostgreSQL and Traefik, record gate results
   here and update the contributor and operator documentation. Independent code
   review is the parent session's handoff, not an external call from this worktree.

**Agreed scope.** Keep the client dial target on `:443`; `cmd/krill/main.go`
is in `touches` for role wiring. Both the initial gateway reconcile
(`cmd/krill/main.go:224`) and the background worker (`cmd/krill/main.go:908`)
need the persisted role for the static gateway spec; the role mutation must
trigger the same worker for UI and REST/MCP. Wiring is deferred because the
client gateway gate below failed, not for lack of scope approval. Do not bypass
the existing reconciler by re-deploying Traefik from an HTTP handler.

**Client gateway boundary (blocked).** The relay authorizes the TLS ClientHello's
SNI, but at `:443` the existing client gateway serves ordinary HTTPS routes by
HTTP `Host`. A matching SNI alone does not establish the destination of an HTTP
request on that shared listener. Before using the relay allowlist or adding the
local dial address to application allowlists, prove that the client gateway
binds the authorized SNI to the same HTTP host, including shared-host label
updates and role changes. The stock `AppLabels` rules do not configure that
binding. The candidate of per-host TLS options does not survive mixed shared-host
labels: `TestRealTraefikSharedHostTLSOptionsMustAgree` measured fallback to default
options while both paths were live. The existing label synchronization is per app
(`internal/server/domain_handlers.go:366`), so a partial update is possible. Do not
promote this candidate without a gateway design that stays closed in that state.
A separate internal entrypoint would change the agreed dial target. No relay route,
client ingress stream, application label, or HTTP/API toggle was activated. ALPN
metadata is never authorization.

The current `touches` list covers the preparatory diff and the agreed role
wiring. Before completing the remaining steps, reserve the affected Link,
gateway, deploy, server, REST/MCP, web, and user guide paths. The existing stage 1 contracts remain
unchanged. No live acceptance is claimed here.

### Follow-up: same-port safety audit

**No narrow fail-closed change established with the current publishers.** The
TCP `HostSNI` rule selects a stream target, not the HTTP `Host` on the client.
The client app rules match `Host` and paths and apply source ranges on the
selected router (`internal/traefik/labels.go:96,170,185`); the panel has its own
routers (`internal/panel/panel.go:177`). Neither an SNI TLS option nor a source
range by itself binds the two. Do not treat a source address observed on the
host-published port as a credential: the origin must be exclusive to Link, and
any exception must be tied to the authorized host, not shared by direct routes.

Swarm labels and the HTTP provider load independently
(`internal/traefik/bootstrap.go:164,189`), and a shared-host edit writes separate
Swarm services (`internal/server/domain_handlers.go:199`). A successful label
write does not acknowledge a Traefik configuration. At cold start the provider
can still receive the startup gate's 503 after the gateway starts
(`cmd/krill/main.go:224,704`); later a failed poll retains the previous config
(`internal/server/panel_handlers.go:201`). Neither a DB host lock nor a one-time
gateway readiness check closes these windows. The existing mixed-options result
was not rerun.

### Draft design and decision: single client HTTPS publisher

**Status: NO-GO for this candidate; the first gate disproved its isolation
assumption.** Keep public HTTPS and the client's tunnel destination
`KRILL_ADVERTISE_ADDR:443`. The relay passes through TLS and never sees webhook
plaintext; only the client Traefik terminates app TLS. Only the client may
change HTTPS route ownership. KRL-004 authorization and wire/API behavior stay
intact. The design below is retained as a record of what was tested; it does
not amend Acceptance or authorize implementation, a cutover or an outage.

This is the second draft. It drops two things the first one required and a
shared port cannot give: telling a Link connection from a direct one, and a
source address to trust. What it adds is one small check that runs inside the
gateway on every request.

**Alternatives and decision.**

1. *Candidate:* the client gateway gets one Krill-owned HTTPS configuration,
   and a per-request guard in the gateway confines each request to the SNI of
   its connection for relay-eligible hosts.
2. Per-host TLS options as Swarm labels: rejected. A mixed shared host falls
   back to the default options (the fixture below), and independent HTTP and
   Swarm updates leave startup uncovered.
3. A TCP router per relay host that terminates TLS and goes straight to the
   app: rejected. It drops path sharing, Basic Auth, hidden metrics paths and
   the forwarded headers apps get today.
4. TLS terminated by Krill for tunnel connections: rejected; certificates and
   ACME would leave the gateway.
5. A separate internal entrypoint or a second gateway: a different dial target
   and a second owner of HTTPS. Reopen only if the candidate fails its gate.
   A custom gateway image: rejected; the image stays the pinned official one.

One publisher ends competing updates; it is not itself an access control.

#### Route ownership and backend parity

"Relay-eligible" below means a host with `via_relay`.

| Mode | Public `:443` | `:80` and backends | Raw ports |
| --- | --- | --- | --- |
| `off` | Legacy `websecure`: Swarm applications and the HTTP-provider panel; `le` | Unchanged | Unchanged |
| `relay` | The same, plus the HTTP-provider TCP passthrough for the link host and ingress hosts; `le` only, no tunnel on `:80` | Unchanged | Unchanged |
| `client`, legacy ownership (rollback) | Legacy `websecure`; no ingress | Unchanged | Unchanged |
| `client`, publisher | Only the publisher's routers on a client-only entrypoint `websecure-client`; the guard is first on each; Traefik still terminates TLS | Unchanged: Swarm `web` routers and the panel redirect stay | Unchanged |

- **Ownership record, proposal: derived, not stored.** Krill computes the
  legacy and the candidate spec for the role and compares the gateway service's
  `krill.traefik.spec-hash` label with both (`internal/traefik/bootstrap.go:30,282`).
  Equal to the candidate means the publisher owns HTTPS; anything else is
  legacy. No table or column, and the record cannot disagree with what Swarm
  will start next. A role other than `client` is always legacy.
- **Candidate spec.** `web` on `:80`; one HTTPS entrypoint, `websecure-client`,
  on `:443`; no `websecure`, and the pinned transport timeouts move with the
  name (`internal/traefik/bootstrap.go:113`). Unchanged: the Swarm provider,
  `le` HTTP-01 on `web`, the panel provider, host-mode ports, the ACME volume.
  Added: the guard, declared as a Traefik local plugin and mounted read-only,
  with the hash of its sources in the spec. The legacy `client` spec stays
  byte-identical to the previous release's (no `le-alpn`, no plugin), so an
  upgrade in legacy ownership and a rollback in it redeploy nothing.
- **Swarm HTTPS routers become inert.** `AppLabels` and the panel configuration
  give every router an explicit entrypoint (`internal/traefik/labels.go:167,172,179,226,228`,
  `internal/panel/panel.go:198,215,224`), so a router naming `websecure` has
  none to attach to. Labels are left as they are: no application is redeployed
  for the cutover, and the previous release finds them valid on rollback.
  `ServiceUpdateLabels` replaces the whole label map (`internal/docker/client.go:805`)
  and `AppLabels` is the only writer of `traefik.*` service labels, so a router
  without an explicit entrypoint can only come from a Swarm service Krill did
  not create; daemon-level actions are outside tenant isolation. **UNVERIFIED**
  on v3.6.1 that such a router is served nowhere, that it registers no `le`
  domain (otherwise HTTP-01 would be attempted for relay hosts), and which
  entrypoints a router without explicit ones gets.
- **One model, two renderers, proposal.** `AppLabels` keeps its output; the
  router descriptors it renders become a pure function of `traefik.Domain` and
  the hidden paths, and the publisher renders the same descriptors as dynamic
  configuration. Parity is then structural: rules, path priorities, hidden
  metrics paths, exposed and redirect rows, per-route Basic Auth and IP policy,
  the certificate resolver per row.
- **Snapshot.** One consistent read of domains, applications and metrics
  settings, rendered into the existing token-guarded provider response
  (`internal/server/panel_handlers.go:209`) beside the panel's routers, which
  move to `websecure-client`. One response is one generation, identified by
  the hash of its content; the guard's set of relay-eligible hosts comes from
  the same response. A read error keeps answering 500, never an empty
  configuration (`:201`). The response carries what routing needs and nothing
  else.
- **Backends.** HTTPS routers reference `krill-<appID>@swarm`
  (`internal/docker/engine.go:378`): the port, the network and replica
  discovery stay in Swarm. No task IP list (`TaskAddresses`,
  `internal/docker/client.go:1311`, outlives its inventory), no host-port
  guess, no saved `applications.port`. The panel keeps its own service. A
  missing backend removes that router as it does today; a request then falls
  only to routers of the same host. **UNVERIFIED** that a router from the HTTP
  provider may reference a service of another provider, and that it is
  re-evaluated when the Swarm provider delivers or withdraws that service.
- **Certificates.** Direct rows keep `le`; relay-eligible rows use `le-alpn`
  and its own file, as prepared (`internal/traefik/bootstrap.go:177`). Off and
  relay roles never get a TLS-ALPN resolver.

#### Name binding: a per-request guard pinned by SNI

The relay authorizes a connection by the SNI of its ClientHello; the client
gateway routes each request by its HTTP authority. On one shared listener the
two disagree, and an HTTP/2 connection can carry any authority. The binding
therefore has to hold for every request, in the only place that has both
values: inside the gateway.

**Rule.** On the client HTTPS entrypoint, when the connection's TLS ServerName
is a relay-eligible host, a request is served only if its authority names that
same host: compared ASCII case-insensitively, without a port suffix. Any other
request is refused (proposed status 421) before any other middleware, redirect
or backend of the router it selected. The check uses the value the routers
match on (`req.Host`, whichever of `:authority`, `Host` or an absolute request
target supplied it), covers HTTP/1.1 and every HTTP/2 stream, and is first on
every HTTPS router the publisher issues: applications, panel and canary.

**Why no connection provenance is needed.** A tunnel connection reaches the
client gateway only after the relay authorized its SNI, and that SNI cannot
change afterwards: Go's TLS server rejects a second ClientHello (after a
HelloRetryRequest) whose SNI or ALPN differs from the first, refuses a trailing
dot in SNI and never renegotiates (Go 1.26.11 `crypto/tls`:
`handshake_server_tls13.go`, `handshake_messages.go`, `conn.go`; this
repository's toolchain, not yet the pinned image's build). So every tunnel
connection is pinned. The cost falls on direct traffic: a client that connects
with the SNI of a relay-eligible host and then requests another host on that
connection is refused too. That is connection coalescing through a webhook
host; other direct traffic is unchanged.

**Checks at both ends.** The relay keeps its own decision on SNI, ALPN class
and source. The client parses the ClientHello it is about to forward: its SNI
must equal the admitted host. If the pinned image's TLS stack does accept a
changed second ClientHello, both ends validate every ClientHello on the stream
and close it otherwise (**UNVERIFIED**, gate). An Encrypted ClientHello hides
the name from the relay and is refused.

**The guard** is the only non-stock component: a Krill-authored Traefik
middleware, standard library only, about one screen, loaded through Traefik's
local-plugin mechanism and unit-tested as ordinary Go. **UNVERIFIED** that the
pinned image loads it from a read-only mount, that it sees `req.TLS.ServerName`
for HTTP/1.1 and HTTP/2, and that it runs ahead of the other middlewares. It is
a gateway extension on a service that today bind-mounts only the Docker socket:
approving the direction did not approve it, and the first gate asks for it by
name. How its sources reach the container is undecided (a read-only bind mount
from a fixed host directory, which exists only where Krill runs, or a Swarm
config, which reaches every manager). A later Traefik with a built-in matcher
of this kind would replace it.

#### Source policy (proposal; replaces one Acceptance item)

Nothing in the candidate trusts a source address, so no local dial address is
added to any allowlist. A host with `domains.allowed_ips` keeps it for the
direct path and cannot be made relay-eligible; a relay-eligible host cannot
get one. Both writes are refused under the host lock. The relay's host
allowlist is the filter for the relay path, applied on the relay to the
caller's real address. An origin exclusive to Link may be reconsidered when
some task proves it under the supported host model.

#### Admission: generations and host tickets (proposal)

- **One probe proves the data plane.** Krill requests the gateway's actual
  `:443` at `KRILL_ADVERTISE_ADDR`, the target Link dials, with the SNI of a
  relay-eligible host and a canary header carrying the generation's secret.
  The canary router answers 204 with the generation, and the guard precedes it.
  `404`: the candidate configuration is not what answers. `204`: it is, but the
  guard refused nothing, so ingress must never open on this gateway. `421`:
  served and guarded. A second request with another SNI reads the generation.
  HTTP/1.1 and HTTP/2 are both probed. The certificate never authenticates the
  answer.
- **A tunnel connection for host H is joined only when** the publisher owns
  HTTPS; the latest probe is inside its lease and reported generation G; G
  lists H as relay-eligible; role, session, grant and the live `via_relay` row
  say H. The third condition means the gateway that will terminate the
  connection has already loaded the rule that confines it; no poll interval is
  ever assumed. Krill keeps its latest generations in memory to answer it, so
  after a restart ingress stays closed until the gateway reports a generation
  published in that run.
- **Closed** at startup, when a probe fails or the lease runs out, on a role or
  ownership change, session or grant loss, host or policy removal, and while
  the gateway task is replaced. Opened only by a fresh probe, after
  `StartupGate` has handed off the real router (`cmd/krill/main.go:704`), never
  from the earlier converge step (`:224`).
- **Established connections.** The gateway keeps serving connections that a
  replaced generation accepted (for how long is **UNVERIFIED**), so closing the
  tunnel connection is the only reliable end. On an invalidation Krill closes
  the ingress streams of that host; it can cut a webhook in flight and cannot
  undo a delivered request. Direct connections are never closed this way.
- **Direct HTTPS is not gated by the probe.** A failed probe leaves it on the
  gateway's last configuration, as a failed provider poll does today.
- **KRL-004** remains the authority for who may act and with what live rights
  (`internal/api/link.go:23,178`, `internal/mcpsrv/link.go:50`,
  `internal/server/api_handlers.go:68`): flat mutation input, live org-admin,
  grant and role checks, cross-org 404, references to applications named after
  action verbs. Existing success shapes stay; a new control or status field is
  operator-only and needs approval.

#### Ownership transitions (proposal, not authorization)

1. **Upgrade in legacy ownership.** No gateway redeploy and no ingress,
   whatever the stored role.
2. **Activation is one explicit operator action, separate from the role.**
   Entering `client` activates nothing. The preflight refuses unless the
   gateway can reach Krill (the panel provider's condition,
   `internal/panel/panel.go:104`); no Swarm service outside Krill's
   applications carries `traefik.enable=true`; every application's labels
   equal what its rows render, drift being healed through `syncAppLabelsCtx`
   and what remains a stop; the guard's sources match their hash. It states
   that `:80` and `:443` pause while the one gateway is replaced StopFirst
   (`internal/docker/spec.go:161`) and asks for a recovery path that does not
   depend on `:443`. No application or database is redeployed. Direct HTTPS
   returns with the provider's first poll, the panel next; ingress opens only
   after the probe, and only once a relay-eligible host exists.
3. **Leaving the publisher.** Ingress closes first, then the legacy spec is
   deployed once: by the counterpart action, or when the role leaves `client`.
4. **Binary rollback.** The previous release has no ingress stream handler and
   advertises no ingress capability (a hello flag like `Egress`,
   `internal/link/protocol.go:78`; `ProtoVersion` stays 1), and its own
   reconcile restores the legacy spec over the labels as they are. It cannot
   wait for the new confirmation logic: `ConfirmStartup` follows `gate.Swap`
   (`cmd/krill/main.go:704,712`). A certificate issued into `le-alpn` is
   unknown to the previous release, so after a rollback a relay-eligible host
   serves no valid certificate until the release is back; `le` hosts are not
   affected.

Operators see coarse states only: legacy, activating, publisher active,
activation failed, return to legacy required, and which paths are unavailable.

#### Evidence, unknowns and the first gate

**Read locally** (this worktree and its preparatory diff): the label and panel
route builders (`internal/traefik/labels.go:96,128,207`,
`internal/panel/panel.go:177`), the gateway spec, fingerprint and reconcile
(`internal/traefik/bootstrap.go:113,158,252,282`), the provider response
(`internal/server/panel_handlers.go:209`), label sync
(`internal/server/domain_handlers.go:366`, `internal/deploy/deployer.go:1254`,
`internal/docker/client.go:805`), startup order (`cmd/krill/main.go:224,704,712,908`),
the Link protocol and role surface (`internal/link/protocol.go:22,78`,
`internal/api/link.go:23,178`), and the Go 1.26.11 TLS server source named
above. No upstream Traefik source was used. The results below distinguish
behavior observed on the pinned image from behavior of the local Go toolchain.

| # | Unknown on `traefik:v3.6.1` | Settled by |
| --- | --- | --- |
| U1 | A router that names an absent entrypoint is served nowhere and registers no `le` domain; which entrypoints a router without explicit ones gets | G1 |
| U2 | An HTTP-provider router may reference a `@swarm` service and is re-evaluated when that service appears or vanishes | G2 |
| U3 | The image loads a local plugin from a read-only mount; it sees `req.TLS.ServerName` and runs first, for HTTP/1.1 and HTTP/2 | G3 |
| U4 | `le-alpn` on the client entrypoint completes TLS-ALPN, and an `acme-tls/1`-only connection never reaches an HTTP router | G4 |
| U5 | The image's own TLS stack refuses a changed second ClientHello | G5 |
| U6 | How long a replaced configuration keeps serving established connections | G6 |
| U7 | The probe's three answers distinguish legacy, unguarded and guarded data planes | G7 |

**First gate, requested separately:** disposable `traefik:v3.6.1` gateways and
neutral fixtures. No product change, external CA, real DNS, or attempt to get
around a vulnerable configuration. The guard is built for it as a fixture:
that is the gateway extension this draft does not otherwise assume.

- **G1** Provider isolation: a gateway with `web` and `websecure-client` and
  routers that name `websecure`, `websecure-client` and no entrypoint. Which
  entrypoint serves each; whether any `le` domain is registered.
- **G2** Cross-provider backends: publisher-style routers over real Swarm
  services, through shared paths, Basic Auth, an IP allowlist, stop, scale,
  task replacement and a changed port, with the router arriving before and
  after its service.
- **G3** The guard: the pinned image loads it; a mismatched authority is
  refused before other middlewares on HTTP/1.1 and on several HTTP/2 streams of
  one connection; case variants, a trailing dot, an absolute request target; a
  non-eligible SNI is unaffected; unpinning a host takes effect with the next
  generation.
- **G4** ACME: `acme-tls/1` alone reaches the client resolver and no HTTP
  router; a mixed offer negotiates HTTP and is guarded; an offline validator
  completes the validation if a fixture for one exists.
- **G5** The TLS stack: a second ClientHello with another SNI or ALPN after a
  HelloRetryRequest.
- **G6** A replaced configuration and the keep-alive and HTTP/2 connections it
  accepted.
- **G7** The probe's 404, 204 and 421 on a legacy, an unguarded and a guarded
  gateway.

Stop and report if U1 or U3 fails. If U5 fails, do not open ingress until the
binding is established by design. A positive request alone is not evidence of
isolation.

#### Gate results (2026-11-30)

The disposable `traefik:v3.6.1` run finished with `go test` exit 1. Keep the
observed routing and ACME results separate from failures of the test harness.

| Check | Result | Evidence and limit |
| --- | --- | --- |
| G1 — provider isolation | **FAIL** | `web` served the plain HTTP fixture and still redirected the TLS fixture to HTTPS. Swarm HTTPS routers explicitly naming the absent `websecure` did not serve traffic on the candidate listener; the legacy gateway served the same labels. A router without an explicit entrypoint was attached to both `web` and `websecure-client`. More importantly, the ACME logs attributed `le` issuance attempts to inactive Swarm routers, including a host the publisher also assigned to `le-alpn`. An inactive Swarm router that named `le-alpn` triggered that resolver too. No certificate was issued. |
| G2 — Swarm backend parity | **UNVERIFIED** | The run stopped waiting for the provider generation before it could verify the backend lifecycle. |
| G3 — request guard | **UNVERIFIED** | A separate smoke check loaded the local plugin from a read-only mount. The full run did not establish HTTP/1.1 or HTTP/2 request binding or middleware order. |
| G4 — ACME | **UNVERIFIED** | The disposable CA served its directory over HTTPS but advertised an HTTP nonce URL, which the ACME client rejected. The earlier fixture established only that the client's challenge handler refused a handshake with no active challenge; no local issuance or renewal was proven. |
| G5 — TLS retry | **UNVERIFIED on Traefik** | The fixture failed before reaching the retry. A separate check of local Go 1.26.11 confirmed the stack's documented consistency check, not the behavior of the pinned image. |
| G6 — live connections across generations | **UNVERIFIED** | Generation waits timed out before the HTTP/1.1 and HTTP/2 lifecycle checks. |
| G7 — admission probe | **UNVERIFIED** | The generation probe timed out and did not establish which configuration or gateway task would handle admitted traffic. |

The generation canary used an unsupported rule matcher (`Headers` rather than
`Header` on Traefik v3). The fixture was corrected after the run but not rerun.
That harness error does not account for the observed ACME activity of inactive
Swarm routers. The earlier shared-host TLS-options failure was not repeated.

**Decision:** renaming the HTTPS entrypoint isolates the tested explicit routes
from serving HTTPS, but not from ACME; unspecified entrypoints still inherit the
new listener. The candidate does not establish one owner of HTTPS routes and
certificates. A green canary or successful fixture issuance would not reverse
G1. Also, the Swarm spec hash records the requested spec, not the running task
or a durable activation decision. One canary response does not establish guard
coverage or bind the next tunnel dial to the same task and generation.

**Reopen only for a revised design** that gives the HTTPS owner exclusive control
of active routes **and** resolver inputs, including stale labels and implicit
entrypoints, while keeping `:443`, the `:80` behavior and the rollback contract.
Before any activation, establish which task and configuration handle admitted
streams and how revocation closes them before their guard can disappear. The
source-policy and authority-with-port changes are still proposals, not agreed
behavior. Prove the ownership boundary first; fixing and rerunning the broader
fixture alone cannot make this candidate eligible. Product wiring, cutover and
public ACME remain out of this gate.

**Minimum acceptance after the gate, not run:**

- Sole HTTPS owner with Swarm backends: no legacy Swarm HTTPS router answers on
  `:443` of a publisher client while `:80` keeps serving; application and panel
  routes and protections match the legacy rendering through an added or removed
  path, a deployed port change, scale, stop, task replacement and independent
  provider arrival; off and relay ownership and raw ports unchanged. Two
  in-process Link endpoints through two gateways serve an allowed webhook, and
  the relay handles ciphertext only.
- Binding: on a tunnel connection with an authorized SNI, a request for another
  host, the panel or the same host with a port suffix is refused before auth,
  redirect and backend, on HTTP/1.1 and HTTP/2; enabling and disabling
  `via_relay` changes it within one generation; a direct connection with
  another SNI behaves as today.
- Admission: closed at startup, after role, ownership, grant, peer or host
  changes, on database or transport loss and on gateway task replacement;
  opened only by a probe of the current generation that lists the host;
  established streams close on invalidation. Repeated across activation, a
  failed activation, the return to legacy and a binary rollback.
- Source policy: both refused writes, and the relay allowlist applied to the
  real source.
- KRL-001 pairing, KRL-002 egress and the KRL-004 UI/API/MCP contracts
  preserved; the two ingress operations under real grants and references.
  KRL-003, KRL-006 and KRL-047 are out of scope. KRL-007 (human-owned) keeps
  live issuance and renewal, real DNS, webhook delivery and long runs.

**Acceptance items this draft would change, each needing approval:**

- "`traefik.AppLabels` uses `le-alpn` instead of `le`": the publisher picks the
  resolver per row; legacy labels stay as they are.
- "A role change into or out of `client` redeploys the gateway once": only
  leaving `client`, or the explicit activation, redeploys; the resolver exists
  only in the candidate spec.
- The `allowed_ips` item and its "address Traefik sees for Krill's dial"
  check: replaced by the source policy above.
- The client stream item: it gains the generation condition and the ClientHello
  re-check.
- A new operator action to activate and to return to legacy, with status.

**Candidate touches, not added to frontmatter by this draft:** existing
`cmd/krill/main.go`, `internal/traefik/bootstrap.go`, `internal/traefik/labels.go`,
`internal/traefik/ingress_acme_integration_test.go`, `internal/panel/panel.go`,
`internal/server/panel_handlers.go`, `internal/link/protocol.go`,
`internal/link/service.go`, `internal/link/client.go`, `internal/link/relay.go`,
`internal/link/gateway.go`, `internal/hostshare/via_relay.go`,
`internal/hostshare/store.go`, `internal/deploy/store.go`,
`internal/server/domain_handlers.go`, `internal/docker/engine.go`,
`internal/docker/client.go`; candidate new `internal/traefik/client_https.go`,
`internal/server/gateway_client_https.go`, `internal/link/client_ingress.go`,
`internal/link/relay_ingress.go` and a package for the guard's sources. For the
eventual UX/API: `internal/api/link.go`, `internal/server/api_link.go`,
`internal/server/api_handlers.go`, `internal/server/link_handlers.go`,
`internal/mcpsrv/link.go`, `internal/web/templates/app_domains.templ`,
`internal/web/templates/link.templ` (and their generated files),
`internal/web/i18n/en.go`, `internal/web/i18n/ru.go`,
`docs/internals/networking.md`, `docs/internals/agent-api.md`,
`docs/guides/domains.md`, `docs/guides/link.md`, `docs/install.md`.
No further migration, no host-level network or firewall change, no second
listener. Anything else the gate turns up is named before a path is reserved.

**Cost and decision.** The gate is about one engineering day if the fixtures
suffice. After it, the route model and publisher, the spec and ownership
record, the guard, relay and client stream code, admission and probe, the
activation action, UI/API/MCP, documentation and the regression matrix are on
the order of one to two engineering weeks with review. The risk stays high:
direct HTTPS and the operator panel share the listener, and a wrong "verified"
would open every host on the client to the tunnel. Decide now only on the first
gate, on the source policy and on the separate activation action. Route
cutover, its outage window and implementation are not approved by implication.

## Local evidence

- PostgreSQL: old-style inserts omit the new field and retain the `false`
  default. Shared-host enable/disable updates the whole host and a later path
  inherits its flag. Plain and internal routes are refused.
- PostgreSQL: the relay catalog stores canonical DNS names and CIDRs for the
  exact peer ID. A conflicting host, bad list entry or missing peer rejects the
  whole batch. App, panel and link reservations are exclusive in both directions;
  app and ingress reservation writes have a single winner under concurrency.
- Go TLS fixtures: the parser preserves the bytes and offers of ordinary HTTPS,
  an ACME-only attempt, and multiple offers; no policy uses ALPN alone.
- Two disposable `traefik:v3.6.1` gateways (no Link stream): ordinary direct and
  TCP-relayed HTTPS serve the same app and present the same client gateway
  certificate. An ACME-only handshake reaches the client gateway's TLS-ALPN
  handler and is refused there without an active challenge. This does not prove
  ACME issuance, per-host HTTP isolation, or Link ingress.
- Gateway safety gate **FAIL** for per-host TLS options alone: the lab policy
  disabled TLS 1.2 with both shared paths using the same option. With one path
  using the default option the pinned gateway accepted TLS 1.2 on the same host.
  This checks policy selection, not access to another HTTP app.
- Existing Link integration **PASS**: pairing via the pinned relay gateway and
  ordinary panel HTTPS (not an ingress stream). Unit and database suite, migration
  lint, generated drift, focused host-store race tests and task validation passed.
- Unverified: full Link ingress, live grant and offer checks, the client
  gateway's observed Krill dial address with host-mode port publishing, UI/API,
  role-triggered reconcile, and live issuance/renewal (KRL-007).

## Narrow design gate: Swarm provider disabled on the client (2026-12-06)

This is a separate candidate, not a rerun or reversal of the entrypoint-rename
NO-GO. The disposable client and relay used `traefik:v3.6.1` and listened on
`:443`. The relay forwarded TLS unchanged to the client's `:443`. The
candidate had **no Swarm provider and no Docker socket**: an HTTP provider
snapshot owned the fixture app and panel routes and their resolver choices.
Only the separate legacy control read the Swarm routing labels, selected by a
unique fixture label, without opting the services into the installed gateway.

| Check | Result | Local observation |
| --- | --- | --- |
| HTTPS, passthrough and basic `:80` | **PASS** | The app and panel returned distinct expected markers over HTTPS. Plain HTTP served the app; HTTP on the TLS app and panel hosts returned a 302 to the respective HTTPS URL. Relay inventory contained one non-internal TCP passthrough route and no HTTP routes. An ordinary request to the forwarded host returned the same backend marker and byte-identical client leaf certificate as a direct request. The leaf was the fixture gateway's default certificate, not a CA-issued certificate. |
| Route and ACME ownership at startup and after update | **PASS** | Legacy labels with an explicit HTTPS entrypoint and with no entrypoint both served on the legacy control, but were absent from the candidate's router inventory and returned 404 there. Refresh added new legacy-labelled names without removing the originals and published new authorized names through HTTP. The local HTTPS directory observer returned 503 and logged requests for both resolvers on both gateways. Traefik attributed candidate attempts only to the expected `@http` routers: `le` for direct app and panel, `le-alpn` for the relayed host, and the respective new names on refresh. The legacy control logged attempts for both styles of `@swarm` router in both stages. No certificate was issued. |
| Discovery through a replacement | **PASS (single node and replica)** | The fixture publisher queried the local Docker API with `TaskList`, scoped to the exact fixture service ID and desired-running tasks. It required a running task and read `NetworksAttachments` for the exact fixture overlay ID. It parsed the numeric port from a fixture-owned label on that task's container spec, set alongside the actual listener argument. The HTTP snapshot published `http://<overlay-task-address>:<task-port>`, not a static IP, a published port, or a `@swarm` service reference. After replacing the task and changing the listener from 8191 to 8193, a fresh snapshot named the new task address and port; the candidate answered with the new backend marker over HTTPS and HTTP without a gateway restart. |

`go test -count=1 -tags=integration -run '^TestIngressPublisherWithSwarmProviderOff$' -v -timeout=3m ./internal/traefik`
exited 0 with the Colima host socket and in-VM socket override, Ryuk enabled.
The fixture's services, task containers, gateway containers and networks were
absent after cleanup. The test is `internal/traefik/ingress_publisher_isolation_integration_test.go`.

**Design may continue; ingress remains disabled.** This establishes route and
resolver-input isolation for the tested configuration, not an activation or
rollback procedure. Full removal of the Swarm provider also removes its `:80`
routes: the candidate HTTP snapshot has to own those too. The fixture only
checks basic HTTP/HTTPS behavior, not route and middleware parity. Discovery
was refreshed explicitly by the test; it does not prove production port
metadata, automatic discovery, rollout or scale convergence, freshness of task
addresses, multi-node/overlay or multi-organization isolation. The fixture
relay does not exercise Krill Link, grants, source policy, per-request SNI to
HTTP authority binding, or revocation. Startup without configuration,
cutover/rollback, and real ACME issuance and renewal remain unverified.

## Draft: client gateway cutover and rollback on the same ports

**Design only, not approved for implementation or activation.** Keep public
`:80`/`:443`, the Link dial target `KRILL_ADVERTISE_ADDR:443`, and TLS and
certificates on the client. The relay still passes bytes and neither `off` nor
`relay` changes gateway ownership. The lab PASS above establishes provider
isolation only. On a publisher client, Krill must render both listeners; keep
writing the normal legacy labels so a supported return has current routes
(`internal/deploy/deployer.go:1254`, `internal/server/domain_handlers.go:391`).

### What the current code does

- The gateway is one replicated service, constrained only by
  `node.role==manager`, with host-mode `:80`/`:443`, a Swarm provider and
  `krill-traefik-acme:/letsencrypt` (`internal/traefik/bootstrap.go:158,196`).
  `buildSwarmSpec` chooses StopFirst for those ports and Swarm rollback on
  update failure (`internal/docker/spec.go:106,125,147,171`); the service write
  increments `ForceUpdate` and uses Swarm's service version
  (`internal/docker/client.go:374`). Baseline task IDs and `UpdateState` are
  used for convergence (`internal/docker/client.go:448`,
  `internal/traefik/bootstrap.go:252,309`). A matching spec hash is not an
  active task, and a running task and settled update are not a loaded route
  graph, a verified provider poll or working HTTPS.
- Startup opens `KRILL_LISTEN_ADDR` behind a 503 gate, then migrates, seeds, and
  reconciles the gateway **before** handing the listener to the real router
  (`cmd/krill/main.go:103,135,158,220,704`). Initial gateway failure is a
  warning, not a startup refusal. The background worker triggered by org
  creation reads the network list anew but captures the gateway arguments
  (`internal/server/org_handlers.go:109`, `cmd/krill/main.go:588,908,933`).
  Both writers must respect the same durable ownership decision. Waiting for
  the publisher on the current early reconcile path would wait on a provider
  served only after `gate.Swap`.
- The panel provider has its own auth header and refuses proxied polls; it
  answers 500 on a read failure rather than replacing routes with an empty
  snapshot (`internal/server/panel_handlers.go:201`). `panel run 01` requires
  an advertise address and a listener reachable from the gateway; this does
  not prove an operator can reach the direct admin listener
  (`internal/panel/panel.go:100`). Direct access can be closed externally by
  the firewall (`internal/server/panel_handlers.go:598`). Verify admin access
  via the actual listen address or a tested local maintenance path independent
  of Traefik and its DNS. When Krill is down or still returning 503, that admin
  listener is not a recovery tool: the operator needs authenticated host
  console or SSH access to the owning manager and its local Docker API.
- In `f11fac7` the gateway had only `le` HTTP-01 and the same mount and
  `acme.json` path (`f11fac7:internal/traefik/bootstrap.go:153,165,194`). The
  current preparatory diff adds a second, unwired `le-alpn` resolver with
  `acme-alpn.json` (`internal/traefik/bootstrap.go:177`); `cmd/krill/main.go:180`
  still builds only the legacy settings. Keep the direct resolver, CA mode,
  account and file in place, and keep the ALPN file separate. One writer uses
  the correct volume on the correct node at any time. A named volume on
  another manager is not evidence of the same contents; check actual placement,
  volume driver/identity, file permissions and independently restorable
  certificate state. Do not initialize an unexpected empty store or overwrite
  either file with a pre-cutover copy during an ordinary return.
- The current self-updater arms a transient **binary** revert before the swap
  (`internal/selfupdate/install.go:159`, `internal/selfupdate/systemd.go:166`).
  Its script restores `.prev` and restarts the unit; it does not restore a
  Swarm spec, routes or certificates (`internal/selfupdate/revert.go:16`).
  `ConfirmStartup` runs just after `gate.Swap` and consumes the matching
  version marker without probing the data plane (`cmd/krill/main.go:704,712`,
  `internal/selfupdate/confirm.go:54`). Explicit binary rollback has no timer
  (`internal/selfupdate/updater.go:334`). The existing transient timer does
  not survive reboot, and the container path does not use the updater
  (`docs/install.md:129,165,549`). Neither Swarm nor the binary timer is the
  recovery mechanism proposed below.

### Recommended sequence: explicit, timed cutover, then separate ingress admission

An **automatic switch at upgrade** couples a new binary, schema and the first
provider-backed gateway restart; binary startup confirmation would miss routing
failure. Do not do it. A **separate maintenance operation** can preflight and
bound when recovery starts, independently of binary replacement. Recommend it;
its operator interface and the duration of the maintenance and recovery windows
are decisions, not defaults. **Parallel zero-downtime replacement** is not
established: two tasks cannot both own the same host-mode ports on the serving
node or safely write the same store. Another node does not inherit public IP,
DNS, volume or task identity. StopFirst drops open connections and interrupts
both listeners; the trial and a failed trial's return may each interrupt them.
No duration has been measured for this transition.

1. **Upgrade stays legacy.** An additive, clean migration is allowed; it does
   not activate publication, issue ALPN certificates or set relay ingress.
   Preserve the legacy spec and the existing panel provider contract on this
   path. Entering `client` does not authorize a cutover. An already accepted
   publisher is different from an install that has never switched: a later
   compatible upgrade preserves its durable mode; it must not rearm an old
   trial or silently return to legacy.
2. **Preflight with writers fenced.** Require the authenticated publisher to
   render a complete, consistent `:80`/`:443` graph before replacing anything.
   Include active and pending panel routes, app paths, redirects and protection,
   and correct network, service/task and applied port identity for each
   backend. Enumerate existing routes and label drift; do not drop routes the
   publisher cannot account for. Verify current legacy labels and direct TLS,
   both resolver settings/storage, the serving node/address, a settled gateway,
   and the independent admin/host recovery path. Close admission to mutations
   that affect the snapshot, then drain or refuse in-flight applies: deploy,
   stop/scale, domain/panel/role edits, org/network changes, and update/rollback.
   The final preflight runs under that reservation, not just a busy check.
   `AppRouting` is per app and process-local (`internal/oplock/oplock.go:1,91`,
   `internal/server/domain_handlers.go:366`); Link's `opMu` and the updater's
   busy checks are not this barrier (`internal/link/service.go:60,409`,
   `internal/selfupdate/updater.go:279,315`). Prevent unsupervised upgrade and
   maintenance writers during the window; if they cannot be excluded, refuse.
3. **Persist and arm before writing.** Proposal: one protected, durable host
   journal (not `/run`, not the spec hash, and readable without PostgreSQL)
   records the accepted and desired modes, phase, unique transition ID,
   deadline, expected service ID/manager and a validated legacy recovery target.
   Save the legacy spec inputs, network and volume identities and references to
   existing protected provider credentials; no plaintext token in a journal,
   log or export. One option is to retain the existing provider credential
   reference in both modes so the local recovery actor can recover the legacy
   provider arguments from the authenticated manager's service spec without the
   DB. Prove reconstruction before arming; `PreviousSpec` alone is not a stable
   snapshot. The new controller arms and confirms a bounded, host-managed
   recovery job outside `krill.service`, before it writes the candidate. In a
   trial keep remote ingress closed throughout, and before removing any guard
   close in-flight admissions and both ends of any existing streams, waiting
   for quiescence. Replace the same gateway Service ID StopFirst; do not stage
   a second owner of the ports or store.
4. **Prove running, loaded and reachable separately.** Check intended spec and
   resolver files, the settled replacement task on the serving manager, and an
   authenticated observation of that task's loaded, expected generation:
   complete HTTP(S) inventory, live backends, no legacy publisher and guarded
   paths. Send fresh requests to the actual published `:80`/`:443` for ordinary
   sites and the configured panel, with the expected redirects, protections and
   direct `le` certificates. Check operator reachability independently; a local
   200, default certificate or single canary cannot establish it. On cold start,
   get the admin router and authorised provider serving before waiting for
   publisher readiness; report a separate gateway state. Only accept the cutover
   while its timer and epoch are current and the evidence is fresh. Persist
   acceptance under the recovery fence before cancelling the job. Arm ingress
   only in a later stage, after proving end-to-end TLS and per-request binding
   to the admitted host on the actual terminating task and configuration.
   A probe followed by an unrelated dial is not that proof: admission must
   exclude or be invalidated by task/generation changes, including changes while
   a stream is open. Keep ingress closed on uncertainty. Verify per-host
   certificate readiness and the TLS-ALPN validation-only path separately;
   offering ALPN is not authorization and must not substitute for the HTTP guard.

### Recovery and repeated starts

The proposed host job and controller use the **same host lock and epoch** for
state transitions and version-checked writes to the single gateway service.
The early and background reconcilers, cutover, confirmation and return must
all participate. Read the phase, service ID and version under the fence before
writing; never reuse a pre-lock spec/version. Do not hold the lock while
waiting for convergence. Confirmation and expiry serialize: the first valid
transition wins; an old job checks its ID, phase and deadline and cannot act
on an accepted or newer trial. A lost Docker response is an unknown write,
not a refusal. The returning actor must fence that version with a Swarm CAS
write even if it still sees the legacy spec, then re-inspect and verify the
result so a delayed candidate write cannot land afterwards. Do not blindly
retry `ServiceDeploy`, remove/recreate a missing service, or treat Swarm's
`rollback_*` status as a successful candidate. Persist recovery intent before
attempting it; crash or reboot must not erase it.

| Transition or failure | Proposed behavior |
| --- | --- |
| Preflight, journal, timer setup, or reservation fails before the write | Leave legacy serving, no ingress; disarm/invalidate only that trial. Do not apply on an ambiguous arm result. An unresolved reservation freezes conflicting writes until local inspection. |
| Trial expires, process restarts, provider/DB fails, candidate cannot bind, or intended task/config fails readiness | No ingress was enabled. Reboot must check the durable pending trial **before** the first reconciler can write. Recover to the verified legacy target, rather than restarting the trial. The external actor must be able to apply the spec on the owning manager without Krill or DB, with the legacy Swarm labels and intact store. Do not mark legacy healthy until the task and direct traffic are verified. The panel itself needs Krill and its provider; the watchdog cannot restore it while they are down. |
| Recovery cannot reach Docker, verify the timer or owning node, access the right volume, or converge the safe target | Record recovery required; keep ingress and automatic candidate writes closed. Retry only the same fenced return when prerequisites are again known valid; never alternate modes. A missing or corrupt journal with a non-legacy/unknown service also stops writers; it is not an instruction to choose from a hash. A host or storage failure can prevent any bounded **completion**. Report the specific missing dependency and require the tested local recovery path. |
| Accepted publisher restarts or upgrades compatibly; DB/provider/API later becomes unavailable or placement drifts | No stale trial job may undo accepted mode. Reconcile the accepted mode only when state, topology and storage are verified; do not silently redeploy to legacy or assume a live spec equals the accepted data plane. Revalidate the actual task/generation before admitting any stream; close existing streams on loss of that proof. The old snapshot may still serve direct traffic while the task lives; safe behavior with stale task IPs, policy changes and cold start is unproven and is a design gate. DNS failure does not authorize a switch or certify recovery. |
| Operator returns to legacy in the same binary | Use the same fence and a freshly checked safe target/current labels and networks, not the historic trial snapshot. Durably close ingress admission; close and account for every in-flight dial and established stream before removing its guard. If Krill cannot acknowledge quiescence, the independent recovery actor must prove the owning process is stopped before unguarding, without holding a lock that blocks its exit. Converge legacy and verify direct sites/panel; a failed return remains in recovery with ingress closed, not back in publisher. Leaving `client` for `off` or `relay` must complete this return before applying the role change. |

An installer-style Linux/systemd host with a verified local manager/socket is
one candidate for the first recovery envelope, **not an approved support
restriction**. Use a separate host job and reboot check with bounded calls;
the operator must be able to observe and recover them without the panel. The
existing transient updater timer is not sufficient. For a container install
prove an external supervisor with persistent journal, boot ordering, exclusive
manager writes and the same ability to restore without the Krill container;
do not assume systemd inside the image. Until the recovery envelope is agreed
and proven, leave installations in legacy mode.

### Binary rollback and the webhook are different recoveries

- **Before downgrading to a binary that does not understand publisher mode,**
  return to verified legacy in the new binary, commit the legacy mode, and
  fence/finish any recovery job. Same for an out-of-band old image or installer
  swap; an old executable ignores the new journal and cannot be made to honor
  its fences after it starts. Proposal: refuse the managed incompatible
  downgrade while publisher or recovery is active. For upgrades while accepted,
  verify that **both** the target and the actual rollback binary understand the
  journal and accepted mode, including the timer path, or require a separate
  verified return first. Keeping unrestricted rollback from publisher would
  instead need a compatibility release in advance. This is an open release
  decision, not an approved rollback restriction.
- **What the base actually does:** `f11fac7` embeds migrations through 68 and
  skips a clean newer schema (`f11fac7:internal/database/migrate.go:85`); it
  refuses dirty schema. The additive 69 column defaults false and is ignored
  by old readers/writers; any future ownership state must preserve this
  compatibility. No down migration on binary rollback. The old initial and
  background reconciles build the legacy spec on this and subsequent starts
  (`f11fac7:cmd/krill/main.go:180,224,588,933`). They can replace the publisher
  in place independently of the new design; errors may still leave the UI
  running without working sites. The old client refuses relay-opened streams
  (`f11fac7:internal/link/client.go:297`). Old edits can leave new `via_relay`
  flags stale; re-upgrade in legacy does not reuse them as permission. Test
  the verified-legacy downgrade against the actual previous binary on repeated
  boots and back into the new binary. Neither a stale flag nor a stale trial
  may reactivate the publisher or ingress.
- **Direct sites are not the relayed webhook.** Legacy can serve direct sites
  with usable `le` certificates and current labels once its original routes
  converge. It does not serve `le-alpn` as a resolver; the file stays intact
  for a future compatible client. A domain still pointing at the relay will
  not automatically reach the old client or renew through its HTTP-01 resolver.
  DNS, relay offers and certificates need a separate operator recovery plan;
  no automatic DNS change, no ACME file copy/merge, no promise of restoring
  the relayed webhook with the binary. Document this next to the existing
  rollback limits (`docs/install.md:163,186,206,223`).

### Before implementation and before production

- **Separate lab gate before product implementation:** disposable Swarm and
  the pinned Traefik, the existing ports and a local observer/CA only. Prove
  true StopFirst cutover and return with legacy labels and direct cert state
  intact; prove provider startup/reload ordering, route/`:80` parity and safe
  backend discovery beyond the single explicit refresh. Demonstrate task and
  generation binding with defensive assertions and stream closure before
  unguarding. Exercise crash/restart/reboot, expired/stale timer and concurrent
  confirm, lost/late Docker write, DB/provider/API loss, wrong/missing volume,
  failed return and repeated previous-binary boots on a clean new schema.
  Measure interruption and recovery by observed requests, not task status.
- **Before production:** agree the supported recovery environment, independent
  operator access, acceptable interruption and recovery-start window, activation
  and confirmation surface, and minimum rollback release or required return-to-
  legacy procedure. Approve a rollout window separately. KRL-007 must prove real
  DNS, public certificate reuse/renewal and TLS-ALPN issuance, webhook delivery,
  and controlled recovery including DNS restoration if needed. None of those
  checks, nor the activation design itself, is proven by the narrow gate above.

## Local StopFirst cutover and return spike — 2026-12-06

**PASS, one isolated historical run.** The local spike runner is not part of
this release's source or checks. Traefik `v3.6.1` ran on a one-manager Docker `28.5.2` Swarm
inside a disposable DinD container on an internal bridge. The outer container
published no ports and mounted no host socket or directories. The same inner
Swarm Service ID had one replica and host-mode `80:80` and `443:443` throughout.
Every update used `stop-first` with `FailureAction=pause`; the predecessor was
recorded shut down before its distinct successor was recorded running. The final
service versions for the five stages were `26 → 46 → 59 → 72 → 86`.

- **PASS — cutover and confirmation.** The application returned `200` on HTTP
  and HTTPS with the candidate generation header. The panel returned `200` over
  HTTPS, and the legacy-only label route changed from `200` to `404`. The candidate
  spec had neither the Swarm provider nor the Docker socket. Confirmation consumed
  trial one's marker; its watchdog recorded no write at the deadline, 10.874 s
  after confirmation. Service version `46`, the running task and the candidate
  responses survived the deadline.
- **PASS — manual return.** The harness, acting as operator, restored the saved
  legacy arguments and socket mount on the same service. Application HTTP/HTTPS,
  panel HTTPS and the legacy-only label route returned `200`.
- **PASS — timed return without the publisher.** After candidate two served the
  application and panel, the harness stopped only the Nginx fixture that
  published its graph and served the panel. Traefik logged fetch failures but
  app probes did not fail before the return write; the running task retained its
  loaded app routes. A separate watchdog process won trial two's marker, recorded
  `provider_running=false`, and wrote legacy on the same Service ID (version
  `72` before the write, `75` on submission). The new legacy task restored app
  `200` on both ports and the old label route while the publisher was still down.
  The panel returned `404` until the fixture publisher/backend restarted, then
  `200`. This was not a Swarm failure-action rollback.
- **PASS — fixture certificate and cleanup.** HTTPS probes verified the exact
  original leaf, including after both returns; the same fixture volume and its
  creation timestamp were retained. The runner removed its outer container,
  bridge and anonymous volume, verified absence by label or ID, and found no
  change in the outer service ID/version inventory or the shared gateway's
  running task ID, including against the preflight baseline.

Two namespace-local observers sent fresh requests nominally every 120 ms: 402
per port, with a maximum start-to-start interval of 123 ms on `:80` and 122 ms on
`:443`. The gap below is the interval between successful probe starts bracketing
one failure run, not an exact outage duration. Time to target is from the start
of the explicit write to the first successful response from the target mode.

| Transition | Failed probes per port | Gap `:80` / `:443` | Time to target `:80` / `:443` |
|---|---:|---:|---:|
| First cutover | 23 | 2.880 / 2.880 s | 6.002 / 6.002 s |
| Manual return | 11 | 1.440 / 1.440 s | 4.499 / 4.499 s |
| Second cutover | 21 | 2.639 / 2.640 s | 5.676 / 5.676 s |
| Watchdog return | 7 | 0.961 / 0.961 s | 4.074 / 4.074 s |

Trial two reached its 18 s deadline after 18.003 s. From observed publisher
stop to the watchdog write was 11.078 s, and to the first successful legacy
response on each port was 15.152 s. These are single-run fixture observations,
not a downtime bound or a zero-downtime claim.

Private evidence: `stopfirst run 02` under the local KRL-005 task archive,
with exact runner sources, `run.log`, `results/events.tsv`, both request sample
streams, both watchdog logs, `measurements.txt`, and outer before/after snapshots.

**UNVERIFIED:** real Krill publisher and ingress, real ACME issuance/renewal or
reuse of `acme.json`, systemd and reboot recovery, durable journal and version
fencing (including late writes and concurrent confirmation), multi-node
placement, and production or binary rollback. No ingress or product behavior
was enabled; this spike does not approve the cutover design or its downtime.

## Local paired Link ingress path gate — 2026-12-06

`bash internal/traefik/testdata/ingressgate/run-link-path.sh` ran
`TestIngressPathThroughPairedLink` once in the final run (9.63 s; test and
runner exit `0`). Both pinned Traefik `v3.6.1` listeners used `:443` in separate
namespaces inside disposable DinD with no outer port bindings or host binds.
The client's only route publisher was the fixture HTTP provider, with no
Swarm provider or Docker socket in the candidate. Pairing, the gateway
listener's PROXY v2 and mTLS, Link's authenticated peer session and yamux were
real; opening and receiving ingress streams and admission policy were test glue.

| Check | Result | Observed evidence |
|---|---|---|
| A — allowed path | **PASS** | Direct and relayed HTTPS served the exact client leaf, serving-generation header and hook backend marker. The same actual yamux stream ID was observed at both ends. Before confirmation, the relay request hit the ingress listener but opened no stream and hit neither backend. |
| B — domain binding | **PASS (HTTP/1.1)** | The existing local guard on the candidate returned `421` on the same already-open allowed TLS connection when asked for the other domain; its backend was not called. The other domain returned `200` directly; its name and the unknown name opened no streams at the relay. |
| C — live admission | **PASS (fixture)** | Confirmation checked the running Swarm task before and after an HTTPS generation probe. A persisted host removal, a new served generation on the same task, and a real replacement task at the same generation all rejected new streams until reconfirmed. The previously used TLS connections closed; the authenticated yamux session survived. The harness rechecked proof and retired stale admission on the next attempted stream, not by a background watcher. |
| D — direct path and cleanup | **PASS** | Both direct domains still returned `200` with Link admission closed. Ryuk was enabled inside DinD; the inner stack, outer fixture container, bridge and anonymous volume were removed. Outer service IDs/versions and the shared gateway's running task and container identity were unchanged. |

Private evidence: `link-path run 03 (run.log)` and sibling inventory and
before/after files under the local KRL-005 task archive. The first attempt
(`link-path run 04`, exit `1`) reached pairing on the relay but exposed a
missing client settings row in the test setup; the final run initializes it.

**UNVERIFIED:** production ingress wiring and active retirement without a new
request, concurrency or stale-proof races, HTTP/2 and ACME traffic, nonempty IP
allowlists, public DNS/ACME, Telegram, and production rollout. This gate did not
activate ingress on an installed Krill or repeat the StopFirst spike.

## Resume checkpoint — 2026-12-07

Paused after the [local paired Link ingress path gate](#local-paired-link-ingress-path-gate--2026-12-06)
passed A–D on unchanged `:443`: real TLS/mTLS, Traefik and yamux, but test-only
ingress and admission. Reproduce with
`internal/traefik/testdata/ingressgate/run-link-path.sh` and
`internal/link/ingress_path_integration_test.go`. The private snapshot
`20261206T150209Z` predates the gate; the gate log is separate at
`link-path run 03 (run.log)`. The new fixtures and the uncommitted work remain
in this worktree at `f11fac7`.

On resumption, before changing code, compare the worktree diff against current
`master` and preserve its task-card edits, including the title change in
`0e1323a`. No rebase or merge was done at this checkpoint.

- **First:** build a narrow, test-first end-to-end product ingress slice on the
  same `:443`, deny by default, in a disposable environment only. Verify allowed
  and denied domains, admission bound to the serving task and rules generation,
  closure of an already-open stream on revocation without a new request (the old
  fixture closed lazily), and continued direct HTTPS. Do not switch a live Krill
  gateway or choose or approve new UI.
- **Later:** ordinary route parity, reliable gateway cutover and return, HTTP/2
  and ACME checks. Public DNS/ACME, Telegram and live deployment are separate
  work (KRL-007 and separate permission). KRL-051 and the egress bot are not
  dependencies.

## First product slice — blocked at the runtime boundary (2026-12-08)

Compared worktree `f11fac7` with local `master` `0e1323a` before edits. The
commits do not differ under `cmd/krill`, `internal`, or `docs/internals`; the
master title is carried over without rebasing or changing the existing body.

**Blocked within current `touches`.** `Service.GatewayTCP`
(`internal/link/service.go:675`) publishes only the Link session hostname;
there is no authenticated public ingress route for an app host. Even with
fixture publication, the real client starts `refuseStreams`
(`internal/link/client.go:252,299`) and closes every relay-initiated stream.
The previous gate manually opened and received ingress streams and put its
serving-proof check in the fixture. `ReplaceIngressHosts`
(`internal/hostshare/ingress.go:37`) persists the reservation, but no runtime
owner closes an open ingress connection after that write. Moving the fixture
behind a new helper would not exercise those production boundaries.

The next slice needs explicitly reserved paths for relay publication and
admission, the client stream dispatcher and lifetime, and the runtime gateway
proof and revocation path. This does not require enabling ingress in ordinary
startup or authorizing a live gateway cutover.

**PASS (focused only):** existing ClientHello/header and Traefik spec tests,
exit `0`; command and output in `first-slice run 05 (checks.log)` under the local
KRL-005 task archive. **UNVERIFIED (product):** the allowed and denied HTTPS
paths, task/generation invalidation, closing an already-open stream without a
new request, and direct HTTPS during revocation. No new runtime code, DinD
run or gateway change was made.

## First product slice — isolated gate PASS (2026-12-08)

The subsequent scope approval restores `internal/link/**`. The additional
Traefik reservations are `internal/traefik/ingress.go` for candidate arguments,
guarded publication and serving proof; `internal/traefik/ingressguard/**` for the
guard executed by the pinned gateway; and `run-link-path.sh` for the disposable
integration runner. The previous checkpoint is retained as history.

`TestProductIngressOnPairedServices` uses the ordinary Link services and peer
session loop. Product code renders the relay's passthrough routes, authenticates
PROXY v2 plus gateway mTLS, opens and receives the ingress stream on the paired
yamux session, and owns admission and autonomous revocation. The candidate uses
only the HTTP provider; the product guard and its signed generation probe ran
inside Traefik `v3.6.1`. The fixture assembles the opt-in services, supplies the
backend graph and test certificates, and installs the guard in disposable
Swarm. It does not replace admission or forward application TLS itself.

- **PASS — allowed path and default deny.** The relay had already loaded its
  app route when an unconfirmed request was denied without a backend hit.
  Confirmation enabled HTTPS on the same `:443`; it returned the expected
  backend marker and byte-identical client leaf. Unknown and unreserved names
  were refused. A different domain on the existing guarded connection returned
  `421` without a backend hit; it answered `200` directly (HTTP/1.1).
- **PASS — live proof.** A new guarded generation on the same running Swarm
  task and a new task at the same generation independently invalidated the
  ticket. The previous connections closed and new ones were refused until
  reconfirmation.
- **PASS — independent closure and direct HTTPS.** Removing the real client
  org grant and removing the real relay host reservation each closed an
  already-used TLS connection without another ingress request. An existing
  direct connection and fresh direct requests still worked; the paired Link
  session stayed up.
- **PASS — isolation and cleanup.** Both gateways used `:443` inside DinD,
  with no outer bindings or host mounts and with Ryuk enabled. The fixture
  container, network and anonymous volume were removed. Outer service versions
  and the shared gateway's running task and container snapshots matched.

`bash internal/traefik/testdata/ingressgate/run-link-path.sh TestProductIngressOnPairedServices`
failed as expected before product changes (`link-path run 06 (run.log)`);
the final run passed in 9.21 s, test and runner exit `0`
(`link-path run 07 (run.log)`). Focused race-enabled tests exited `0`
(`ingress-checks run 08 (checks.log)`). Logs are in the private KRL-005 archive.

**UNVERIFIED / later:** no normal startup or installed gateway wiring, full
route parity, production plugin installation and publisher authentication,
fencing against independent or concurrent gateway/DB writers, multi-node
placement, managed cutover/return, HTTP/2 or ACME. The slice uses bounded
observations and has no ACME exception; public DNS/ACME, Telegram and rollout
remain separate. This is not acceptance of the rest of KRL-005.

## App/panel HTTP graph parity — isolated gate PASS (2026-12-08)

Reserved `internal/traefik/labels.go` for the common domain rules and
`internal/traefik/app_graph.go` plus its focused test for the HTTP projection
and binding checks. `IngressCandidateArgs` now listens on both ordinary ports.
The renderer merges the existing panel graph unchanged before adding the
guard. App services come from typed `Domain` settings and explicit bindings,
not arbitrary labels or `@swarm` references. This does not wire the ordinary
startup, backend discovery, cutover or rollback.

The differential test ran two pinned Traefik `v3.6.1` containers in disposable
DinD, each on `:80` and `:443`. Only legacy loaded the inner Swarm provider;
the candidate loaded the HTTP graph without a Docker socket. The fixture read
one running task per app by exact Swarm service ID and used only that task's
address on the fixture overlay and its asserted backend port. This does not
prove production discovery or protect an installed gateway from a stale task IP.

- **PASS — 20 legacy/candidate comparisons.** Plain HTTP and direct TLS;
  HTTP-to-HTTPS `302`; one-hop primary redirects (`301`/`308`) retaining path,
  query and non-GET method semantics; shared host root, exact and nested paths
  (a sibling prefix still went to root); hidden metrics and internal routes
  returned `404`. IP denial returned `403` before Basic Auth, the challenge was
  identical, and allowed credentials reached the correct backend.
- **PASS — panel and guard.** Panel redirect, restricted UI and machine route
  behaved alike. The otherwise accessible machine route got `421` when reached
  with the protected app's TLS name and another HTTP authority. Candidate logs
  showed `le-alpn` on both shared-host app routers and `le` on direct, redirect
  and panel routers. Resolvers were deliberately not configured; TLS used only
  local fixture leaves. No ACME issuer was contacted or tested.
- **PASS — no legacy or ingress regression in the checks.** The serialized
  legacy label outputs matched the pre-change implementation in 3,072 cases;
  legacy gateway/Swarm spec tests and the raw host TCP/UDP deploy spec test
  passed. The previously green paired product ingress test passed again,
  including autonomous revocation and direct HTTPS.

Commands and private evidence (test and runner exit `0` unless marked):

- `bash internal/traefik/testdata/ingressgate/run-link-path.sh TestClientRouteParity`:
  pre-renderer RED (`link-path run 09 (run.log)`, exit `1`, candidate app `404`);
  final PASS (`link-path run 10 (run.log)`, 2.54 s). The red fixture's `/api`
  expected marker was corrected to match whoami's JSON body.
- `bash internal/traefik/testdata/ingressgate/run-link-path.sh TestProductIngressOnPairedServices`:
  final PASS (`link-path run 11 (run.log)`, 9.06 s).
- Focused race-enabled tests and exact label comparison:
  `http-parity-checks run 12 (checks.log)`. Both DinD runs kept Ryuk enabled,
  published no ports on the outer daemon, removed only their own resources,
  and matched the outer service and gateway task/container snapshots.

**Before cutover:** establish authenticated production publication and safe
backend/task lifecycle ownership, including stale addresses and concurrent
writes. Agree the supported recovery environment, interruption window and
binary rollback boundary before implementing a managed switch. Full startup
wiring, route cases outside this matrix, HTTP/2, ACME, operator/API controls,
public DNS/Telegram and any live acceptance or deployment remain outside this
gate. KRL-005 is not complete.

## Authenticated client publisher — partial local gate (2026-12-08)

- **PASS — opt-in publisher and ready-generation witness.** The product server
  serves the existing provider endpoint only to a direct authenticated poll; it
  denies missing, wrong and forwarded credentials, including a real request
  forwarded by Traefik. PostgreSQL policy reads are one read-only snapshot.
  The pinned candidate served the selected panel backend on unchanged `:80` and
  `:443` (HTTP redirect and HTTPS machine route). Identical polls kept the same
  bytes and generation; an allowlist change switched the signed generation on
  the same task. Start without a graph, a failed domain read and a routed app
  without a safe binding all returned `500`, not a partial or empty graph.
  On a failed read the old direct panel route remained loaded by Traefik, but
  the product witness refused it. Recovery published a new generation even when
  the policies had not changed. The only injected Traefik config was the local
  fixture certificate; no CA was contacted.
- **FAIL — raw Swarm task IP or VIP as a durable app binding.** With Swarm
  28.5.2 in DinD, an exact service kept its VIP through task replacement and
  scale-to-zero. After service deletion, the former VIP and a former task IP
  were assigned to tasks of different services on the same overlay ID. These
  were allocation observations only; no traffic was sent to retired addresses.
  Exact service/network/port inspection before publication, faster polling or
  withdrawing Link admission cannot bind a later direct HTTP connection to that
  service while Traefik retains a snapshot. The runtime port also needs applied
  provenance: `syncAppLabelsCtx` can rewrite the legacy routing-port label using
  the saved app port without replacing its task; the release port alone does
  not identify the serving task.
- **UNVERIFIED / blocked — positive product app routing and safe stale-graph
  behavior through replacement, deletion, zero tasks and lost inventory.** The
  opt-in snapshot refuses every app requiring an unverified backend. It does not
  publish a panel-only success when apps require bindings and does not use raw
  addresses, DNS names, saved/published ports or arbitrary labels as fallbacks.
  The next design must bind the data-plane connection to the applied app/service
  and port on the owning network (for example, an authenticated upstream), or
  make the locator non-reusable for the entire lifetime of every serving graph.
  Nothing calls the new assembly from normal startup. Fencing writers, durable
  recovery, cutover and external acceptance remain separate.

Private archives under the local task archive:

- `bash internal/traefik/testdata/ingressgate/run-link-path.sh TestClientIngressSnapshotProvider`:
  RED `link-path run 13 (run.log)` (legacy empty `200`); fixture network correction
  after `link-path run 14 (inner-inventory.log)` showed the private provider was
  unreachable from the inner overlay; PASS `link-path run 15 (run.log)`, 8.25 s.
- `bash internal/traefik/testdata/ingressgate/run-link-path.sh TestSwarmBackendAddressLifetime`:
  PASS `link-path run 16 (run.log)`, 8.68 s (the lifetime observation, not a
  security guarantee). Both PASS runs kept Ryuk enabled and verified no outer
  port publications, fixture-only cleanup and unchanged outer gateway state.
- `bash internal/traefik/testdata/ingressgate/run-link-path.sh TestProductIngressOnPairedServices`:
  regression PASS `link-path run 17 (run.log)`, 8.84 s (its existing fixture
  backends, not production bindings).
- `bash internal/traefik/testdata/ingressgate/run-link-path.sh TestClientRouteParity`:
  regression PASS `link-path run 18 (run.log)`, 2.47 s, all 20 comparisons.
- `auth-publisher-checks run 19 (checks.log)`: race-enabled Traefik and deploy
  spec/routing tests, server integration compilation and shellcheck.
  `validation.log` records Git and task validation and the outer baselines.

## HTTP/2 and local TLS-ALPN-01 — paired fixture gate (2026-12-08)

- **PASS — HTTP/2 over product Link and guard.** With the existing fixture
  upstreams, both directions used the original `:443`. The client negotiated
  ALPN `h2`, verified the exact client gateway leaf, and got `200` from the
  expected backend. Another `:authority` on the very same connection got
  `421` with neither backend hit; the original authority still worked. Removing
  the persisted client org grant closed the idle HTTP/2 connection without a
  new request. The already-open direct HTTP/2 connection still served the app
  and the paired Link session survived. The earlier HTTP/1.1 checks also passed.
- **PASS — fail-closed local validation; FAIL — successful TLS-ALPN-01 on the
  current product slice.** The offline CA registered an account, created an
  order and dialed the paired relay on `:443` with `acme-tls/1`. The reservation
  had the nonempty relay IP allowlist `172.17.0.1/32`; an ordinary request from
  that same fixture namespace worked before and after. The CA recorded the
  challenge `invalid (handshake: EOF)`; neither HTTP backend was hit. The existing
  relay branch rejects that ALPN before opening a Link ingress stream
  (`internal/link/ingress.go:140`); the client independently refuses it
  (`internal/link/ingress.go:273`). Only the fixture CA's advertised HTTPS URLs
  were corrected, not Link or guard policy.
- **UNVERIFIED — issuance and renewal.** No successful challenge handshake,
  finalization or issuance occurred. Ordinary HTTPS used its existing fixture
  leaf. No client-side application allowlist, public resolver or installed
  gateway behavior was inferred from this test.

Command: `bash internal/traefik/testdata/ingressgate/run-link-path.sh TestProductIngressOnPairedServices`.
Private archive `link-path run 20`:
`run.log` (9.28 s, test/cleanup/runner exit `0`), `inner-inventory.log`,
fixture sources and pre/post outer snapshots. The early run
`link-path run 21 (run.log)` stopped at the fixture CA's wrong HTTP URLs before
validation. The final run used the isolated DinD bridge, both testcontainer
socket settings, Ryuk, and no outer port publication; the shared gateway and
outer service snapshots matched. `validation.log` records local checks.

### Backend decision remains open

- **Keep a Swarm VIP behind a control-plane barrier.** The earlier fixture
  kept the VIP through a replicated service's scale-to-zero, not deletion.
  `AppRouting` serializes deploy, Stop and label updates in one process
  (`internal/oplock/oplock.go:92`, `internal/deploy/deployer.go:800`,
  `internal/deploy/stop.go:352`, `internal/server/domain_handlers.go:370`).
  It does not cover app/project/environment removal
  (`internal/server/app_handlers.go:1145`, `internal/server/project_handlers.go:131,201`);
  global Stop removes the service (`internal/docker/client.go:1002`). A VIP
  guarantee would have to defer service removal/recreation, network detachment
  and incompatible port changes until all serving gateways retire old graphs
  and drain applicable connections. Failed publication, restart or rollback
  would have to preserve that reservation or refuse the operation durably.
  Independent Docker writers would have to respect the same boundary. This
  makes routine destructive operations depend on gateway health and recovery.
- **Authenticate the upstream connection.** The current renderer emits plain
  `http://IP:port` (`internal/traefik/app_graph.go:106`). Authenticating at the
  upstream TLS handshake could reject an address now owned by another workload
  before sending application bytes. It requires a service-incarnation identity
  tied to the applied app/network/port, an endpoint that can present it, and
  credential provisioning/rotation. Existing plain-HTTP apps would need a TLS
  endpoint they do not have today. This does not by itself revoke existing
  connections to a still-authorized old backend or solve cutover/recovery.
- **Recommendation, not a decision:** validate upstream identity first with
  the pinned gateway and a disposable TLS fixture: intended identity works;
  a different identity is rejected before any HTTP request. This tests the
  missing data-plane guarantee without depending on fencing every Swarm writer.
  No upstream proxy, sidecar, lease, recovery system or activation was added.

## Disposable upstream TLS identity proof — 2026-12-08

**PASS — fresh connections on pinned Traefik v3.6.1, frontend `:443`.** A
read-only file graph set `serversTransport.serverName` and trusted only the
fixture CA via `rootCAs`; verification was not bypassed. The original backend
returned its marker (`200`; 1 accepted TCP connection, 1 TLS ClientHello, 1 HTTP
request). After the test closed the original listener and sockets, a replacement
with a different SAN signed by the same CA bound the same IP and port. The same
Traefik container and unchanged graph dialed it for the old route:
`500` with the SAN mismatch in Traefik's log, 1 new TCP connection, 1 ClientHello
for the old name and 0 HTTP requests. The preconfigured control route for the
replacement's identity returned its own marker (`200`), on its second new TLS
connection. A third listener with the original SAN but a different CA got
`500` (`x509: certificate signed by unknown authority`); 1 new TCP connection,
1 ClientHello, 0 HTTP requests.

**UNVERIFIED — production bindings.** Rebinding the listener models address
reuse; actual Swarm reallocation was observed separately above. TLS resumption
was disabled in the fixture and the old sockets were explicitly closed, so this
proves neither revocation of authenticated keep-alives nor applied-port binding,
credential lifecycle, plain-HTTP adapters, migration, or publisher integration.
No backend design, activation, or rollout is approved by this result.

Command: `bash internal/traefik/testdata/ingressgate/run-link-path.sh TestIngressUpstreamTLSIdentity`.
Private archive `link-path run 22`:
`run.log` (test 0.99 s, test/cleanup/runner exit `0`), fixture source, inner
inventory and before/after outer service versions and gateway task/container
snapshots. Both socket settings were used; Ryuk ran, and neither Traefik nor
the outer DinD published a port. Only fixture resources were removed.
An earlier run (`link-path run 23`) caught Testcontainers auto-publishing
the image's unused `:80` inside DinD only. Another private setup run
caught the pinned gateway returning `500`, not the fixture's assumed `502`,
for the x509 rejection. No gateway policy was changed. See `validation.log`
for the final Git and taskmoor checks.

## TLS adapter feasibility proposal — 2026-12-08

**Open; no design selected.** Swarm reallocated a task address and a VIP on the
same overlay. `TestIngressUpstreamTLSIdentity` separately proved that a *new*
TLS connection at an unchanged address fails before HTTP on wrong SAN or CA.
It did not establish adapter-to-app ownership, the applied port, credential
issuance, or what happens to an existing keep-alive. Both hops must bind to the
intended app, service incarnation, task and applied port. A valid adapter leaf
does not make a second hop to a reusable task IP or VIP safe.

- **Native application HTTPS** avoids another runtime: authenticate the app
  directly by its scoped identity. It needs app support and credential
  configuration; it is not transparent to an ordinary HTTP app.
- **Separate Swarm proxy/sidecar on the overlay, or one proxy per node:** easier
  scheduling or fewer containers, respectively, but neither co-location nor
  the overlay binds its second hop. Reject either with IP/VIP-only forwarding.
- **One managed helper per replica:** investigate a standalone container on
  the task's own daemon using `container:<full-container-ID>`. If supported,
  share **only** its network namespace. The helper listens on a distinct port
  on the verified org-overlay interface; upstream HTTP goes only to the fixed
  loopback port in that namespace. No host ports/networking, privileges,
  Docker socket (in Traefik or helper), shared PID/app filesystem, or app image
  or entrypoint changes. Ordinary Docker container network sharing is not a
  Swarm sidecar contract; a real worker task is unverified. An app bound only
  to a non-loopback interface, a port collision, or a sandbox policy that
  disallows the join can defeat transparency. No fallback to an overlay HTTP
  address and no support restriction without a separate decision.

**Control path.** Reconcile the full replica set by manager service/task ID,
node, desired and actual running state, exact container ID and org network ID;
confirm current incarnation and effective namespace membership on that node
before issuance and again before publication. `runningContainerID` returns the
first matching container (`internal/docker/client.go:831`); `Tasks`/`TaskInfo`
are topology projections lacking exact task/container IDs
(`internal/docker/client.go:1141`, `internal/docker/engine.go:129`). Use exact
Swarm task records plus daemon-local container inspection. `RemoteClientProvider`
already tunnels Docker over verified SSH (`cmd/krill/main.go:408`); verify daemon
NodeID as `verifiedNodeClient` does (`internal/docker/release.go:19`), rather
than treating a missing worker registration as local. For the port, record the
selected deployment's effective application port with a new applied runtime
revision and verify that the **running task's** spec/incarnation matches that
record, including during rollback or a mixed rollout. The saved editor port,
editable routing labels, `EXPOSE`, published ports and the latest service spec
are not evidence of what a task applied. `buildSpec` renders routing labels
from `App.Port`; `syncAppLabelsCtx` can rewrite them without a task restart
(`internal/deploy/deployer.go:1254`, `internal/server/domain_handlers.go:359`).
The existing applied fingerprint is not a port value; a release snapshot port
alone does not identify the serving task. Missing provenance, namespace proof,
or loopback readiness means no issuance/publication for the binding.

**Data path and keys.** Traefik connects to the helper over HTTPS on the org
network, checking the dedicated issuer chain and exact expected SAN, then the
helper forwards only to its recorded loopback port. Bind the listener to the
intended interface and account for direct callers on the overlay; do not
expose a formerly loopback-only app around gateway policy (e.g. require a
separate gateway client identity unless network isolation proves equivalent).
Keep the issuer encrypted in the control plane and refuse issuance without
that protection. Prefer generating each leaf key inside the helper; exchange
only a CSR and certificate via a controller-authenticated per-container
channel. No app access to keys, no helper private key in Traefik and no secret
in env, argv or labels. A service-incarnation + applied revision + port SAN
can group equivalent replicas with distinct leaf keys, but cannot enforce
one particular task at Traefik. Test a task/incarnation SAN for the strict
binding; a shared replica identity would need an explicit change of scope.
`serversTransport` is per load balancer, not per server, so distinct names need
separate transports/backend groups and a balancing design. No wildcard,
insecure verification, or cross-app certificate.

**Lifecycle and cost.** Re-attest before reissue or rotation; replace the
binding only after the new leaf and endpoint are verified, within the same
authorized scope. Never retarget an existing helper or carry its key to another
task. A failed renewal cannot extend authorization. On revoke, Stop,
scale-down, deletion, replacement or loss of namespace/port observations,
retire the binding and make the helper stop accepting and explicitly close both
sides of active connections. A provider error can leave the old graph loaded,
and certificate expiry/removal does not close a pooled session. A disconnected
helper would need locally enforced bounded freshness for both new and active
connections; that bound and enforcement are not designed here. On controller/worker
restart re-attest before opening or reissuing, and clean only positively owned
helper IDs and their credentials. This adds a container and proxy hop per replica,
and would change future deploy/reconcile behavior; overhead is unmeasured.
Cutover, recovery policy and public ACME remain separate.

**Recommended next experiment, not approved here.** In a disposable multi-node
Swarm, try the unprivileged same-daemon join to a real task container on a
worker. Prove the effective shared network namespace and absence of the other
shares, ports and privileges; read distinct markers from two replica/port
bindings, including an old/new applied-port change. Exercise scale-down and
task replacement with the prior graph retained; test fresh TLS rejection on
address reuse (label a synthetic rebind if the allocator does not reuse it),
and observe already-open connections separately. Stay on the isolated `:443`,
never switch the installed gateway. If the namespace, loopback, port ownership
or lifecycle cannot be proved without relaxing isolation, record the blocker
and reconsider native HTTPS or another design; do not claim transparent support.

## Disposable same-daemon TLS helper on a Swarm worker — 2026-12-08

- **A PASS — namespaces and two live routes.** Docker 28.5.2 manager and worker
  ran in separate DinD containers. Two real worker tasks had helpers created
  with `container:<full-ID>`; `/proc` confirmed the exact shared network
  namespace and separate PID, mount, IPC, UTS and cgroup namespaces. User/time
  namespaces were the ordinary daemon defaults, not separately isolated.
  Helpers ran as UID 65532 with zero effective/bounding/ambient caps, no new
  privileges, read-only root and only their own read-only fixture binary/key
  mounts. No socket, app mount, host namespace or port was requested for a
  helper. Traefik v3.6.1 on the isolated `:443` verified fixture CA and distinct
  task SANs; each route returned its marker and hit its own loopback app.
- **B PASS — real port rollout, UNVERIFIED — allocator reuse.** Swarm replaced
  both tasks on `8191 → 8192`. With the old graph unchanged, both new frontend
  requests returned `504` and the new helpers/apps recorded zero HTTP hits.
  The new identities and `8192` markers served only after publishing the next
  graph. Old/new IPs differed: this is stale-route failure, not fresh SAN
  rejection on reuse. No synthetic rebind was substituted here.
- **C PASS — stale route after scale-down; no autonomous revoke.** The
  removed container was gone; the surviving route returned `200` and a new
  request to the removed binding returned `504` on the unchanged graph. The
  old helper still held the old namespace, listener and one kernel-reported
  `ESTABLISHED` socket; app loopback refused and the former overlay address
  was unreachable even from the helper. The held frontend HTTP/2 connection
  still reported open before another request. No socket was closed by the
  fixture to obtain that observation. Neither the TCP state nor this check
  proves successful traffic on that old connection or a revocation guarantee.

This used fixture-supplied applied ports. Production port discovery, app
compatibility, PKI/reconciliation and cutover remain **UNVERIFIED**.

Command: `bash internal/traefik/testdata/ingressgate/run-link-path.sh TestIngressWorkerTLSHelper`.
Private archive `link-path run 24`:
`run.log` (29.44 s; test, cleanup and runner exit `0`), fixture sources and
inner inventories. Both socket env settings and Ryuk were used inside DinD;
neither outer container published ports or mounted the outer socket or host
paths. Before/after outer service versions and shared gateway tasks/containers
matched. The setup run `link-path run 25 (run.log)` reached both namespace
joins but failed before routing because the directory provider ignored `.json`;
the final fixture used a `.yaml` file. See `validation.log` for local checks.

## Helper retirement and connection ownership proposal — 2026-12-08

The worker gate showed that a removed app, an unreachable overlay address and
fresh `504`s can coexist with a live helper listener and an `ESTABLISHED`
socket. That does not prove traffic still flows, or that it was revoked.
`StopApp` serializes app Stop with deploy apply under `oplock.AppRouting`; it
does not own the standalone helper. Link's `invalidateLocked` closes only its
tracked tunnel connections, not Traefik's backend pools or shared direct HTTP/2
connections. Neither is a helper retirement acknowledgment.

**Bind and withdraw the exact epoch.** Bind each helper process epoch to its
own full helper container ID and upstream TLS identity, on the verified worker
Swarm NodeID, for one app/service ID, task ID, full app container ID and running
incarnation, and that incarnation's applied port. Check the full manager task
and the container on the selected worker daemon (`verifiedNodeClient` is the
node-verification precedent); neither names nor reusable addresses are identity.
A restarted process starts denied in a new epoch, with no inherited grant. Do
not auto-restart a retired helper or authorize a replacement in its container:
use a new owned container and TLS identity so delayed Docker commands against
the old ID cannot stop the replacement.

For Stop, fence under the existing app/deploy serialization before scaling or
removing; feed definitive task retirement on replacement, scale-down or removal
into the same per-epoch rule. Record the withdrawal durably, serialize it with
grant issuance, and immediately make that binding ineligible for publication
and new admission. Invalidate any ingress proof that depends on it rather than
waiting for Traefik to poll or Docker to answer. A whole-host revoke closes that
host's tracked Link connections. A backend revoke closes that helper's legs;
it must not close unrelated direct or shared frontend HTTP/2 connections.
Link cannot identify individual HTTP streams inside tunneled TLS. A stale
loaded graph is not permission to continue serving.

**Revoke explicitly; expire locally if control is lost.** Send an authenticated
revoke for the exact epoch. The helper serializes a terminal deny with accepting
and registering sockets, admitting requests (including on reused connections),
and authorizing loopback dials. It closes the listener and pending handshakes,
cancels requests and pending dials, and force-closes the actual sockets on both
legs, including idle pools, active multiplexed streams, and any upgraded sockets
it supports. Close a racing accept or dial result before it can carry traffic.
Acknowledge the exact epoch idempotently only after its sockets, loops and
in-flight work have quiesced. This does not recall bytes already forwarded or
queued in the kernel or peer.

A Docker stop can help on a reachable worker, but the command result or a
client-side timeout is not proof of quiescence. Attachment EOF may be a useful
signal but is not a liveness bound across an SSH or daemon failure. Prefer a
short helper-local authorization deadline as the fallback when revoke cannot
arrive but data still can. Initial authorization and renewal require a fresh
controller check of eligibility and the exact running binding, and an
authenticated reply to an outstanding one-time challenge for that epoch. Bound
the deadline from when the helper sent the challenge, not when a reply arrives;
discard late, duplicate, wrong-epoch and terminal replies. Serialize grants
with the controller's fence and renewal with the helper's deny. A grant already
in flight cannot buy time beyond its original bound. Loss of observation stops
renewals, not necessarily the app: only fresh proof before the current deadline
can renew a still-live epoch; an expired or revoked epoch cannot reopen.

Expiry takes the same terminal close path without a new request or controller
contact. Use local monotonic elapsed time that includes suspend, or fail shut if
elapsed time on resume cannot be trusted; enforce the bound before admitting
or resuming forwarding, not only in a timer callback. Wall time, certificate
expiry, cached observations and process restart do not extend the bound. A
shorter bound reduces the exposure window at the cost of more renewals and more
false stops during control interruptions. The deadline bounds authorization,
not proof that an unscheduled or unreachable process has finished closing.
Track withdrawal, confirmed quiescence and cleanup separately. After an exact
quiescent acknowledgment or independently verified hard stop, recheck ownership
on the verified daemon and remove only that helper's full container ID. If the
worker cannot be checked, leave closure or cleanup unconfirmed as appropriate.

**Proposed gate, not run.** Reuse the disposable worker setup on `:443` with
an unchanged stale graph, a healthy independent route, an idle backend TLS
connection and an active HTTP/2 request. Keep the app live: test explicit revoke,
then loss of control with the data path still reachable. Measure the last
successful forwarding, closure on both helper-owned legs, termination of the
affected request, and refusal of fresh requests without fixture teardown. Keep
unrelated requests working on an already-open direct HTTP/2 connection. Check
late grants, suspend/resume, restart into a denied new epoch, and a delayed stop
against the old identity; verify the acknowledgment and exact cleanup leave the
app and replacement untouched. The A/B/C observations above stand; retirement
and its bound remain **UNVERIFIED**. This is a recommendation for review, not
approval of a protocol, timeout, helper rollout, PKI, startup, cutover or ACME.

## Disposable helper retirement gate — 2026-12-08

- **A PASS — exact-epoch revoke.** With the worker app still live, the helper
  closed its listener and both TLS and both loopback sockets before its ACK.
  The active HTTP/2 stream reset and a separate authenticated idle TLS peer saw
  EOF. The app logged closure of the matching streaming and idle HTTP peers.
  A fresh request on the unchanged graph returned `502`; the independent
  worker route returned `200` on the same frontend HTTP/2 connection. A
  direct loopback probe and the original app container's start time confirmed
  it was still serving without a restart. No stop or teardown preceded these
  observations.
- **B PASS — local deadline with grants withheld.** No fresh client request
  or control grant triggered retirement. The app, overlay and Traefik data
  path stayed up; the active client received 106 chunks before reset. The
  idle TLS peer saw EOF and the app logged both exact peer closures again.
  With the graph unchanged, a new request returned `502`, the listener stayed
  closed, and the independent route and same app incarnation still served.
- **C PASS — terminal and replacement isolation.** The replacement on the
  same app and address started denied, with no listener. It refused an old
  epoch's grant and revoke. After its own grant, the stale graph rejected its
  different SAN; the replacement served only after the graph was updated. Removing
  the old helper by full ID on the verified worker left the replacement and
  app serving. A delayed reply to the replacement's outstanding challenge
  after expiry was rejected; its listener did not reopen.

One helper monotonic clock per epoch, relative to revoke (A) or the deadline
(B); `last write` is the last successful TLS socket write on the streaming
connection, and closure times are local close returns, not peer timestamps:

| Gate | Last write | Terminal deny | TLS leg closed | Loopback leg closed |
| --- | ---: | ---: | ---: | ---: |
| A | −49.104 ms | 0 ms | +0.097 ms | +0.105 ms |
| B | −72.084 ms | +0.390 ms | +0.763 ms | +0.808 ms |

**UNVERIFIED:** physical control partition, suspend/resume, daemon/process
restart, and forced late-dial or ACK races. B models loss of grants over fixture
stdin; its eight-second window is a fixture parameter, not a production bound.
The replacement was a new container, not a restart. No production lifecycle,
startup, cutover, PKI or ACME behavior was tested.

Command: `bash internal/traefik/testdata/ingressgate/run-link-path.sh TestIngressWorkerTLSRetirement`.
Private archive `link-path run 26`:
full log, fixture sources, inventories and before/after comparisons (16.47 s;
test, cleanup and runner exit `0`). Traefik v3.6.1 used only the nested `:443`;
Ryuk remained enabled. The two outer DinD boxes had no published ports,
outer socket or host bind mounts; shared service versions and gateway
task/container records matched before and after exact fixture cleanup. The
original worker rollout/scale-down gate also passed (`link-path run 27`,
29.06 s); actual Swarm allocator reuse remains unverified there.

## Product worker helper vertical slice — 2026-12-08

**Implemented, explicitly assembled only.** `StartIngressHelper` verifies the
canonical org overlay, manager service/task, worker NodeID and exact live task
container/incarnation. `IngressTaskLabels` is the applied port and revision
contract at the task template; it must match worker inspect. Missing metadata
fails closed. The isolated gate stamps those labels explicitly; normal deploys
and legacy routing labels are unchanged. The worker launches the real Krill
binary's internal helper mode from a local immutable image, attached to that app
container's network namespace with no helper mounts, capabilities or published
ports. The helper creates its own key, sends a CSR over Docker attach, and
requires the pinned gateway client leaf before forwarding to app loopback.

The product session owns fresh verification, a boot/epoch-scoped challenge and
explicit revoke/cleanup. The local deadline uses Linux boot elapsed time;
retirement shuts both legs and waits for the registered work before acknowledging.
`SetClientIngressPublisher` can now compile live sessions into separate
CA/SAN-verified transports under the app service, using only gateway-local
credential file paths. Without such sessions a routed app still makes the
snapshot unready; no locator fallback was added.

- **PASS** — `TestProductIngressWorkerHelper` used actual nested worker Docker
  attach and Traefik v3.6.1 on `:443`. The installed fixture's applied `8191`
  won over the deliberately wrong editable input `8192`; a foreign overlay
  client without the gateway certificate got a TLS refusal before app HTTP.
  Explicit revoke closed the active HTTP/2 stream and the idle TLS connection;
  the app confirmed both loopback peers closed and kept its original start time.
  An independent route stayed usable on the same HTTP/2 connection.
- **PASS** — a fresh helper on the same address had a different exact SAN;
  Traefik's stale graph refused it before serving with the updated graph.
  Cleanup by the old full ID left the replacement and app usable. With further
  grants withheld, the replacement closed both active and idle peers without
  a fresh request (10.068 s from the controller's renewal start in this run).
  The stale graph returned `502`, and a delayed grant did not reopen it. This
  is a fixture observation, not a recommended production timeout.
- **PASS** — the paired HTTP/2 gate, route parity and authenticated publisher
  regression reran unchanged in scope. The local TLS-ALPN callback continues
  to fail closed; successful issuance and renewal were not verified.

The live worker gate uses the product helper/session/renderer, with fixture
app markers, explicit authorization callback, local image import, gateway
credential mounts and a control route. It does not run the complete DB-backed
publisher against the live worker: that endpoint's no-binding/failure behavior
was checked separately. **Still open:** a production replica owner supplying
real grants and task provenance, app Stop/rollout/rollback fencing and cleanup
without an ACK, persisted PKI/credential delivery including mixed-architecture
workers, and ordinary startup/cutover. Physical loss of the control channel,
suspend/resume and worker/daemon restart remain **UNVERIFIED**.

Private run archives under the local task archive:
`link-path run 28` (worker, 18.20 s), `link-path run 29` (paired, 9.29 s),
`link-path run 30` (parity, 2.61 s), and `link-path run 31` (publisher,
8.13 s). Each stores its command, full output and exact exit statuses. Each
fixture passed its outer service and gateway task/container before/after audit;
no outer ports were published and no outer socket was mounted in DinD.

**PASS** — targeted helper/provenance/graph tests ran 12 times under `-race`;
`git diff --check`, taskmoor and runner lint passed (`validation.log` in the
worker archive). Full `make test` also passed inside a separate offline DinD
fixture (`link-path run 32`, exit `0`). The first suite attempt
(`link-path run 33`, exit `2`) exposed fixture-only prerequisites: load the
cached silo image and timezone data, and suppress macOS metadata in the source
archive. Neither full-suite run changed the outer service or gateway baseline.

## Product replica lifecycle checkpoint — 2026-12-08

The explicit candidate now assembles the real deployer, a DB-authorized
`IngressReplicaOwner`, and an authenticated `SetClientIngressPublisher`.
Apply (including rollback) stamps the actual task-template port/image/revision.
Stop and replace invalidate admission under `AppRouting` before service changes;
worker retirement and exact-ID removal are separate. Only a complete, rechecked
replicated service inventory can supply endpoints. An unknown inventory neither
renews grants nor proves a helper has gone away. Ordinary startup is unchanged.

`bash internal/traefik/testdata/ingressgate/run-link-path.sh TestClientIngressReplicaLifecycle`
ran on a disposable nested manager and worker with a real migrated PostgreSQL,
Ryuk, and an authenticated worker Docker connection on an internal bridge. The
fixture supplied the locally loaded app and helper images and disposable TLS
credentials; the real Link operator service persisted the role and grant. The
deployer minted all applied metadata and the owner alone started, renewed, and
retired the helpers. Traefik v3.6.1 listened on host-mode `:443` inside DinD.

- **PASS — Start and applied settings.** Both target replicas answered HTTP/2
  with their exact worker container markers and port `8191`. Publishing without
  the provider token returned `404`; the authenticated publisher without the DB
  grant returned `500`. Saving `8192` left both `8191` bindings and the serving
  generation unchanged.
- **PASS — rollout, rollback and Stop.** The real deploy worker applied `8192`;
  rollback restored `8191`. Both replacements used new task and TLS identities,
  and exact old helper IDs disappeared. Stop returned `404` for the target
  route; the independent route still served via its unchanged helper on the
  same gateway task.
- **PASS — persisted withdrawal and stale configuration.** Grant removal
  withdrew publisher admission and removed the exact helper without stopping
  its app. The retained graph returned `502` with no old helper. Restoring the
  grant created a new helper identity at the same locator; the retained graph
  returned `500` and Traefik logged the exact old/new SAN mismatch. Only a fresh
  graph and witness restored traffic. Removal by the owner was observed; this
  gate does not distinguish an ACK from a verified stop on every retirement.
- **RED → GREEN — path-only witness.** After correcting a fixture-only extra
  mount, the real authenticated graph served both application paths while the
  probe to `/` still failed (`link-path run 34`, exit `1`). The candidate
  adds a low-priority, nonce-header-gated HTTPS witness route with no app
  backend, only when an eligible host has a live TLS binding. The signature
  and host checks remain in the guard; a normal request to `/` still gets `404`.

The final lifecycle archive is `link-path run 35` (22.30 s, test, cleanup
and runner exit `0`) under the local task archive.
The two Colima boxes had no outer published ports, Docker socket or host bind
mounts. Their exact fixture resources were removed; the outer service versions
and gateway task/container records matched before and after.

**PASS — regression checks.** The same runner's offline `make-test` mode
(`link-path run 36`) and `TestProductIngressWorkerHelper`
(`link-path run 37`), `TestProductIngressOnPairedServices`
(`link-path run 38`), `TestClientRouteParity` (`link-path run 39`) and
`TestClientIngressSnapshotProvider` (`link-path run 40`) all exited `0`,
including their outer baseline audits. The targeted lifecycle/worker/helper
race tests passed 12 repetitions, as did `go vet -tags=integration`,
`git diff --check`, `taskmoor validate` and runner lint (`validation.log` in
the lifecycle archive).

**UNVERIFIED in this gate:** a physical worker control-channel partition with
lease expiry, suspend/resume, owner or daemon restart, external Swarm changes,
and concurrent failures of multiple workers. Retirement and renewal share one
owner loop, so failed retirement attempts can delay unrelated renewals; the
successful Stop run does not establish availability under that backlog. The
previous helper gate covers local expiry without further grants, not a physical
partition. The candidate still has no installed startup or gateway cutover,
durable owner/key recovery, worker-image distribution or real DNS/ACME
verification.

## Helper image delivery proposal — 2026-12-08

**Current facts.** `.github/workflows/release.yml:39–68` publishes the Krill
image for `linux/amd64` and `linux/arm64` under the repository owner's GHCR
namespace (including forks); the build enables provenance and SBOM generation.
`Dockerfile:35–60` packages the target `cmd/krill` at `/usr/local/bin/krill`.
A build containing `cmd/krill/main.go:60` can therefore run the helper from that
same image. Tag releases separately attach host binaries, CLI archives and
`checksums.txt` (`release.yml:80–128`). The systemd installer verifies the
standalone download against that file or takes an explicit local binary
(`install.sh:314–354`); neither path provisions the helper image. The file does
not attest an OCI image or bind it to the running binary. The workflow was read,
not run: no registry digest, published helper mode, or verified association
between a shipped image and a running controller was established.

Today `IngressReplicaOwner` passes one image ID to every helper
(`internal/link/ingress_replicas.go:61,310`). `IngressWorker.Start` verifies the
worker NodeID and inspects a local Linux image by exact ID before creation
(`internal/docker/ingress_worker.go:276–302`). It does not resolve the platform
or establish release provenance; `internal/docker/release.go:19,99–129` has
node verification and pull primitives for app releases, not this policy. A local
image ID identifies the image config, not the OCI index or platform manifest.
The config IDs differ across platforms. A matching tag, version string, or
repository name proves neither provenance nor compatibility for official,
forked, development, or standalone installs.

**Recommendation.** Reuse the existing multi-arch Krill image from the same
verified compatible build. It costs the full image's cold transfer and disk
space on each required worker; reuse its cached layers and ID thereafter. A
smaller helper image would add a second build, compatibility and rollback
lifecycle; it is not needed now. Offline/preloaded delivery is an explicit
alternative with the same verification, not a fallback to an arbitrary local
image. A private mirror needs a separate trust and credential decision. Public
images need no operator-supplied registry credentials; do not reuse app tokens.

**Proposed contract.** Explicit candidate assembly takes one descriptor
verified at a trusted release/operator boundary. It binds controller build
identity and helper protocol compatibility to a canonical image repository,
index digest and per-platform manifest/config digests. A future release may
need authenticated metadata linking the standalone binary identity to that
mapping; the current checksums and build attestations are not a verified
consumer-side binding. Neither a descriptor format nor a delivery or signing
mechanism is selected here.

Use the manager's exact task-to-node assignment and the verified target daemon's
NodeID and native OS/architecture/variant, never the controller's architecture.
Cross-check the platform and fail if selection is ambiguous. Before activation,
pull the matching manifest by digest with the explicit target platform, or
inspect an already verified local copy, on the required node only. Check the
manifest against the pinned index, then match the inspected local platform and
config ID; recheck the exact daemon and ID at creation. Offline delivery must
verify the artifact and its platform/manifest/config mapping before accepting
the local ID: `docker load` need not retain `RepoDigests`, and retagging a tar is
not verification. Keep preparation out of the app editor and provider poll.

Preflight blocks candidate cutover on incomplete image inventory. An unknown,
missing or unavailable binding cannot create a helper or receive a grant; no
`latest`, tag, emulated image, or other release is a fallback. Upgrades and
rollbacks each select the descriptor verified for the controller build being
activated; rollback to a build without helper support leaves ingress off. Stop
and helper cleanup remove only owned containers, not shared images or someone
else's cache. Ordinary startup and the working gateway remain unchanged. This
proposal does not establish that healthy hosts stay available during failures.

**Future isolated gate (not run).** On disposable verified local and remote
nodes, serve an OCI fixture by digest on a private registry, then exercise an
explicit no-network, verified preloaded path. Record resolved manifest/config
and created container image IDs, successful helper handshake, cold bytes and
pull count; require zero repeat pulls on verified warm reuse and zero registry
requests offline. Exercise native `amd64` and `arm64` where available; an absent
architecture gets a metadata-selection test only, with native execution marked
unverified. Wrong NodeID, architecture, ref or release, missing image and
unreachable registry without a verified cache must produce no helper or grant
and block activation. A rollback must select its own known-good mapping, with
existing known-good IDs and ordinary startup unchanged. No publishing or live
infrastructure is needed for this gate.

### Isolated helper image delivery result — 2026-12-08

`bash internal/traefik/testdata/ingressgate/run-link-path.sh TestIngressHelperImageDelivery`
passed in 4.14 s (test, cleanup/baseline, runner exit `0`). The private run log
and source snapshot are in `link-path run 41`.

- **PASS — OCI / native arm64.** The fixture TLS registry served a real pinned
  OCI index with distinct `linux/arm64` and `linux/amd64` manifest/config
  digests. The worker's verified NodeID and native platform selected arm64.
  Cold delivery made one immutable manifest pull on the worker (four worker
  registry requests; 11,964,944 blob bytes), none on the manager. The exact
  inspected config ID ran the real helper and completed its control handshake
  and grant ACK. Warm reuse made zero registry requests or extra pulls.
- **PASS — offline / fixture rollback.** With the fixture TLS endpoint closed,
  the checksum-verified archive was loaded and the trusted platform/manifest/
  config mapping identified its exact local ID without relying on a tag or
  `RepoDigests`. The real helper became ready; zero registry requests or attempts
  and no extra pulls were recorded. The current image stayed present and its
  helper started again while the endpoint remained closed. This is a fixture
  mapping switch, not a gateway rollback.
- **PASS — refusal.** Wrong NodeID, platform, index digest or release mapping,
  absent local image, unreachable registry without a verified local copy, and
  a modified archive all stopped before any helper creation or grant attempt.
  The image selection and checks are fixture code, not product preflight.
- **UNVERIFIED:** native amd64 execution (real index/manifest selection only),
  production variant detection, release provenance and gateway cutover/rollback.

The nested Docker socket settings and Ryuk were active. The disposable boxes
had no outer published ports, bind mounts or outer socket. Exact fixture cleanup
left outer service IDs/versions and running gateway task/container records
unchanged. No external registry, normal startup, existing worker, or release
was changed.

## Local release-candidate gate — 2026-12-08

**Release: NO-GO.** `bash internal/traefik/testdata/ingressgate/run-link-path.sh
TestIngressLocalReleaseCandidate` ran one disposable client manager, worker, and
separate relay manager. The same `krill fixture-current` binary from the task
worktree booted on both managers. The client harness passed in 21.59 s; the
relay harness, fixture cleanup/baseline audit, and runner also exited `0`.
That exit means the blocker reproduced and independent checks passed, not that
KRL-005 can be activated. See `release-gate-manifest.txt`, `run.log`, `relay.log`
and gateway logs in the private `link-path run 42`.
The first attempt (`link-path run 43`, exit `1`) derived the fixture probe's
provider token from ciphertext; it did not establish an activation result.

| Step | Result | Observation and release prerequisite |
|---|---|---|
| Fresh PostgreSQL, binary and gateway | **PASS** | Both databases began without the migrations table. Stock startup reached schema `69`, `dirty=false`, seeded the operator, and brought up pinned Traefik v3.6.1 on host-mode `:80` and `:443`. Binary startup was tested, not `install.sh`/systemd or release-asset verification. |
| Worker preparation | **PASS fixture only; UNVERIFIED product** | A disposable CLI Swarm join and verified daemon agreed on NodeID and `linux/arm64`. The independent delivery subtest used one pinned pull (four worker requests, 11,964,944 blob bytes), zero extra warm/offline requests, and real helper control handshake/grant ACK. The stock process logged a node mismatch on its predeploy sweep because the fixture worker was not registered through Krill. Before release, test supported worker registration and a product preflight that verifies delivery and compatibility before activation. Native amd64 is still unverified. |
| Core client↔relay Link | **PASS** | Real UI roles/code/pair, separate gateways, relay `:443`; both authenticated status APIs reported `connected`. This did not grant ingress. |
| Explicit ingress activation | **FAIL — first product blocker** | The authenticated client provider returned legacy panel routes only; the same running gateway still used Swarm plus panel HTTP, no ingress guard or `le-alpn`. POST to the unpublished app host on the relay returned `404` on both ports. `cmd/krill/main.go:234` reconciles legacy Traefik and `:460–463` creates Link without ingress config; `internal/server/panel_handlers.go:215` selects the ingress publisher only when explicitly wired. There is no installed activation tying verified worker inputs, the publisher/owner and the running gateway to Link admission. That supported path must exist before retrying the positive ingress chain. |
| Authorized HTTPS webhook | **UNVERIFIED** | No product activation or reservation was manufactured. Rerun a permitted POST after real ingress admission and verify the client app response and certificate. The prior paired and replica-lifecycle slices are independent fixture evidence only. |
| Local TLS-ALPN-01 issuance and renewal | **UNVERIFIED in this gate** | Blocked before challenge traffic. The previous paired fixture reached the local validator but failed its challenge (`EOF`); the binary used here refused `acme-tls/1` at both ends. See the later installed private-ACME gate below. |
| Manual and emergency return | **UNVERIFIED** | No installed cutover ran. The earlier StopFirst spike returned a fixture gateway by operator/watchdog, not a product rollback. Verify both supported returns after actual activation, including direct and panel reachability. |
| Ordinary site and panel | **PASS routing; UNVERIFIED trusted TLS** | Stock gateway served the worker's ordinary HTTP/HTTPS marker and the pending panel login before/after the worker lab, on the same task and service version. Strict clients rejected the fallback certificate. The legacy resolver could not resolve a public CA via the isolated Docker resolver; no public issuance was attempted over the network. Recheck trusted HTTPS and panel after the supported switch and both returns. |

Both socket settings and Ryuk were active. The three outer fixture boxes had
no published ports, outer Docker socket or host bind mounts. Their exact IDs
were removed; outer service IDs/versions and the running gateway task/container
records matched before and after. No working installation or rollout was changed.

## Same-service gateway trial core — 2026-12-08

**PASS — isolated trial, not installed activation.**
`bash internal/traefik/testdata/ingressgate/run-link-path.sh TestIngressGatewayTrial`
used pinned Traefik v3.6.1, the existing offline nested Swarm runner and a
separate watchdog process running the same Go recovery code. The harness
provided the authenticated HTTP graph, a disposable certificate and the
private journal key; it did not apply, confirm or restore the gateway using
shell commands. Final run `link-path run 44 (run.log)` under the private KRL-005
archive: 51.58 s, test exit `0`, outer baseline/cleanup exit `0`, runner exit `0`.
The first attempt (`link-path run 45`, exit `1`) correctly refused a fixture
journal directory that was not mode `0700`; it never applied a trial.

- **PASS switch and confirm:** the same Swarm service used host-mode `:80/:443`
  throughout. StopFirst installed a different serving task; signed witness
  confirmed the intended generation. Direct HTTP, HTTPS app and HTTPS panel
  reached their expected backends; HTTPS used the same verified fixture leaf.
- **PASS refusals:** missing recovery, process gone despite an armed journal,
  unavailable provider, older epoch, wrong generation and confirmation after
  expiry. The stock legacy writer could not overwrite the candidate. Focused
  tests include absent/owned/malformed/empty gateway labels, epoch-scoped recovery
  locks and a restarting watchdog that must not advertise liveness before
  authenticating the journal. The wrong-key regression failed before the fix
  (`trial-checks run 46 (recovery-key-red.log)`) and passed after it. Final
  focused `-race -count=5`, `go vet -tags=integration` for Docker and Traefik,
  `git diff --check` and `taskmoor validate` passed (0 errors, 0 warnings;
  `trial-checks run 47 (checks.log)`).
- **PASS return:** manual return after confirmation and timeout return after
  restarting the independent process from the sealed journal while the provider
  returned `503`. Both restored the original service spec except the rollout
  counter, with the original local volume, fixture leaf and storage sentinel. The HTTP app
  returned while the provider was still unavailable; HTTPS and panel recovered
  after it came back. Ryuk ran inside DinD; no outer ports, bind mounts or outer
  socket were passed through. The recorded outer service/task/container
  baseline matched before and after.
- **PASS offline suite:** `bash internal/traefik/testdata/ingressgate/run-link-path.sh
  make-test` used cached dependencies and nested Docker with both socket
  settings. Package tests, baseline audit and runner passed (`link-path run 48 (run.log)`,
  exit `0`).
- **UNVERIFIED / release NO-GO:** no installed entrypoint wires this core to
  recovery supervision, complete graph and writer reservation, or Link
  admission. The watchdog evidence is process restart inside DinD, not host
  reboot, clock discontinuity or installed systemd/container recovery. Worker
  image/PKI provisioning, an authorized relayed webhook after installed
  activation, and ACME TLS-ALPN issuance/renewal were not part of this trial.
  Next prerequisite: prove an independently supervised host recovery actor
  with a durable key and boot ordering before wiring any installed switch.

## Linux reboot recovery gate — 2026-12-08

**PASS — pending-trial recovery on an isolated, controlled power cycle.** The
fixture used a checksum-verified cached Ubuntu 24.04 arm64 image in a private
Lima/VZ instance, systemd 255, its own Docker 28.5.2 Swarm, and cached Traefik
v3.6.1 and whoami images. A read-only artifact disk and serial console supplied
and observed the fixture; no SSH, host filesystem share, guest port forwarding,
outer socket or external download was used in the successful scenario.

- **PASS new boot:** the verified candidate was serving the app, panel and
  original fixture leaf while pending. The publisher was stopped before
  `systemctl poweroff`; VZ recorded the guest stopped at `17:47:41Z`, before
  the `17:48:28Z` deadline. After starting the same disk, the kernel boot ID
  changed from `cf6397ef-df89-4f5d-bbfd-709d66574a7f` to
  `de66d9db-eec9-465b-b490-9ec7407edc05`. The host launcher for the first boot
  missed the stop because the quiet console omitted its shutdown marker; it
  cleared only the stale host agent after VZ reported the guest stopped.
- **PASS autostart and return:** Docker started 33.08 s into the new boot;
  the separate, enabled recovery unit started at 35.37 s, after Docker's
  manager readiness check. Without a manual recovery start or provider, it read
  the same pending epoch and expired deadline from the authenticated journal
  with its persisted fixture key. The unchanged `watch`/restore code completed
  return at 43.58 s. The same Swarm service was serving on host-mode `:80/:443`,
  with the original spec except the rollout counter, the same ACME volume,
  fixture leaf and sentinel.
- **PASS reachability:** first observed direct HTTP app success at
  `17:49:51.876Z`, with the publisher still down. Strict HTTPS rejected
  Traefik's default certificate then. After the observer started the publisher,
  direct HTTP and HTTPS app/panel with the original verified leaf passed at
  `17:49:54.317Z`. Both post-boot Go checks exited `0`.
- **Harness caveat:** after both checks passed, `systemctl show` opened a pager
  on the serial console, so the final shell marker did not run. The marker
  waiter was stopped; the measured Go results, boot IDs and relevant unit journals
  were captured before deleting only the fixture guest and payload. Cleanup and the
  outer service version/task/container baseline comparison exited `0`. The
  archived runner now disables that pager; it was not rerun.

Private archive: `reboot run 49`.
See `trial-boot1-serialv.log`, `trial-boot2-serialv.log`, their `ha.stderr.log`
peers, `reboot-gate-console.log`, `reboot-gate-boot2.log`, and `cleanup.log`.
The offline arm64 fixture build, integration-tag vet, `git diff --check` and
`taskmoor validate` passed. **UNVERIFIED:** already-confirmed/stale epochs on
boot, abrupt power loss and clock changes, and installed recovery supervisor,
key provisioning, startup integration and release/ACME acceptance. This
fixture adds no installed activation; release remains **NO-GO**.

## Installed operator surface — 2026-12-08

Use `krill ingress start|status|confirm|return`, independent of the HTTP
listener. The first diagnostics target is the root-operated Linux/systemd host
install and its one local Swarm manager. `status` reports only the observed
local gateway, not permission to switch or a claim about the loaded HTTP graph.
A reserved marker or an unverifiable gateway is not legacy. Unsupported hosts,
unknown state and refused actions exit nonzero without changing Krill, Docker
or persistent state. Ordinary startup and the legacy provider are unchanged.

The current gateway marker only fences the two legacy gateway reconciles.
It does not reserve app, domain, role, membership, network or updater writes;
there is also no way to exclude a second privileged Docker client by inspecting
the manager. Do not substitute a service-version check or an idle observation
for a held reservation. Until there is such a reservation, `start` stops before
preparing a journal or switching the service. Do not arm a recovery unit for
an operation that cannot be started, or expose trial-core `confirm`/`return`
without authenticated ownership and proof of stream quiescence.

The executable gate was RED before dispatch was added: all four verbs ran
ordinary startup and exited `1` for missing database and admin configuration.
It is GREEN for an uninstalled binary: the four verbs exit `3` before ordinary
startup, and invalid syntax exits `2`. The installed Linux/systemd binary
reported a real legacy task from the local manager (ignoring a caller-supplied
`DOCKER_HOST`). `start` exited `3` with the writer-reservation refusal. The
service ID/version, task/container, port bindings and ACME volume matched
before and after. This is a verified refusal, not a successful activation.

The fresh offline arm64 guest used the installer-shaped systemd unit, a local
Swarm manager, empty PostgreSQL and Swarm on both sides, and the same ordinary
binary for the host client and the isolated relay. Both databases reached
schema 69, clean. The UI paired the instances through relay `:443`; both
operator status APIs reported connected. A normal UI-created app deployed
from cache. The app's direct HTTP and fallback HTTPS routes and the pending
panel HTTPS route answered before and after the commands. Strict verification
rejected the fallback certificate; relay POST without an ingress route got
404 on both ports. `confirm` and `return` also refused with exit `3` and no
installed trial. With `krill.service` stopped, `status` still reported the same
task and direct HTTP still served; after legacy restart the routes and pairing
were back with the same gateway. This was not a trial return or accepted-mode
restart.

**Release: NO-GO.** First refusal: `exclusive_writer_reservation_unavailable`.
The flag in `internal/docker/client.go` is consulted only by the gateway
writer; `StopApp`, domain label sync and managed rollback are not members of a
shared reservation. The installed path does not call trial `prepare`, `apply`,
`confirm` or `return`. No journal, candidate spec, recovery unit or Link
admission was created. Complete authenticated graph parity under a held fence,
installed key/recovery (including manual and emergency return or boot), accepted
restart, trusted direct certificates, relayed HTTPS and TLS-ALPN remain
unverified. The fixture reboot proof above does not change this verdict.

Private archive: `installed run 50`.
See `installed-run-serialv.log` for the observations and `installed-cleanup.log`
for removal of the owned guest and the unchanged outer gateway/service/task
baseline. The same run's suite phase stopped before compiling tests because
systemd's test environment did not set a Go module cache; this is distinct
from the completed CLI gate.

The complete `make test` recipe (`go test -timeout 30m ./...`; `make` was
absent in the guest) passed in a separate fresh offline VM with both socket
variables set. Docker recorded a Ryuk start. The earlier suite attempts
exposed guest packaging and VFS disk-space limits, not product failures;
the successful run used the complete pinned Linux toolchain and native
`overlay2` with 46 GiB free at startup. `run-serialv.log` contains the suite;
`suite-cleanup-final.log` records removal of the powered-off VM and its media,
and equal outer service-version and gateway task/container baselines. The
executable regression, targeted race checks (including empty/malformed epoch
markers), repository-wide vet, integration-tag vet for affected packages,
`taskmoor validate` and `git diff --check` passed.

## Installed maintenance trial — 2026-12-08

The root CLI runs outside `krill.service` and takes the installed transition
lock and managed-updater reservation. It refuses queued or live updater
actors. A sealed durable intent precedes a clean systemd stop of the full
control plane. Startup with a live intent serves only the authenticated
provider and the read-only panel login page on the existing listener, never
regular writers or Link admission. The installation is the ownership boundary;
arbitrary concurrent root, Docker or PostgreSQL administration is unsupported.

First envelope: one local Swarm manager, existing client role, pending panel
without a source allowlist, no applications/managed databases or live Swarm
routing labels, and an already trusted direct panel leaf. Check the complete
legacy panel-only graph and direct HTTP/HTTPS, then repeat with the restricted
publisher under the reservation. Keep the same Service ID, host `:80`/`:443`
and ACME volume. A separately enabled systemd recovery unit arms authenticated
pending state and can restore the exact legacy gateway without PostgreSQL or
the publisher. A manual return verifies the restored task, releases the hold
and starts normal Krill; an expired pending trial restores the gateway but
leaves ordinary writers stopped until the local operator returns it. An
unknown journal or changed spec is not permission to proceed. `confirm` does
not accept this trial: accepted restart/owner and Link admission are outside
the supported envelope. Do not stage app identities, enroll hosts or change
roles as part of a trial.

Checkpoint: the production path is in `cmd/krill/ingress.go`,
`cmd/krill/ingress_maintenance.go`, `internal/traefik/ingress_installed.go` and
the two installer units. The managed-update regression was RED for both update
and rollback and is GREEN with the real host lock. The maintenance handler
regression, uninstalled executable rejection, and affected integration-tag vet
passed. The offline gate stages the previous
and current ordinary binaries, exact installer units, cached images and a
private trusted panel leaf in
`maintenance run 51`. Only the
VM and media owned by that archive's `vm.sh` may be touched. The serial gate
(`stage/check.py`) first checks the RED binary, then exercises installed start,
manual return and expiry with the publisher stopped. Do not reuse the original
installed-diagnostics suite result as maintenance evidence.

First live gate passed (`first-run-serialv.log`, boot
`cd2d8a46-b61e-4b5e-8553-3599da925f38`). The old installed binary refused while
normal pairing and the locally trusted panel served. The new binary refused
a real queued managed restart before writing intent or the gateway spec.
It then twice produced a new guarded task on the same gateway service,
`:80`/`:443` and ACME store, keeping the original trusted leaf. Manual return
settled the exact legacy spec and resumed the ordinary panel and pairing.
A separate systemd recovery process was restarted with the second pending
publisher stopped. It returned the gateway on expiry while `krill.service`
stayed stopped. The operator then released the hold and ordinary routes and
pairing resumed. `confirm` refused and did not mutate the journal. The first
guest and media were removed; the outer baseline matched (`first-cleanup.log`).
The next gate adds a compatible pending-publisher restart and a corrupted
journal refusal; this is not an accepted restart.

A too-broad native race command inherited the existing Docker socket; PG tests
failed before starting PostgreSQL at the Ryuk mount, and read-only inspection
found no remaining Ryuk container. The outer service/gateway baseline matched.
The affected command-package DB tests are now staged to execute only in the
owned guest with both socket settings.

Final gate **PASS** (`run-serialv.log`, fresh boot
`bc5d141c-b07f-4677-b342-ddf1dff8d848`). It repeated both installed returns
with the final binary and exact installer units. In pending, a compatible
restart recreated the restricted publisher and proved the same signed
generation, service/task, ports and trusted panel leaf. No ordinary writer
started. Separately, a corrupted released journal made systemd startup and
local status refuse; the legacy gateway stayed identical. The fixture
restored the original sealed bytes before starting the second trial. The
final expiry again returned the same gateway to legacy without starting the
publisher. The full `cmd/krill` package passed against the disposable Docker
socket with Ryuk enabled, including the DB cases from the failed native run.
`-race` passed for `internal/selfupdate`, `internal/traefik` and the maintenance
handler; executable gate, `go vet ./...`, shell syntax, formatting, taskmoor
and diff checks passed. `final-cleanup.log` records exact guest/media removal
and unchanged outer service versions and gateway task/container baseline.

**Release remains NO-GO for accepted ingress.** `confirm` is intentionally a
refusal; no accepted mode, helper-backed app routing, relayed HTTPS, or
TLS-ALPN issuance was exercised. Restarting the pending publisher and
restarting its recovery actor are not an accepted restart or a kernel reboot
gate for the installed units.

## Installed ingress bootstrap prerequisite — 2026-12-08

**Preparation only; accepted ingress remains NO-GO.** Normal startup can
explicitly prepare one existing application with `KRILL_LINK_INGRESS_PREPARE_HOST`.
`cmd/krill/ingress_prepare.go` requires the installed root systemd unit, the
verified local sole Swarm manager and an unowned gateway. The PostgreSQL
preflight requires a paired client, an org grant, one eligible HTTPS app on
its migrated org overlay and no global placement. It does not require—or
set—`via_relay`. The existing manual panel deployment is the only path that
writes the preparation labels. It records the port and image passed to Swarm,
not an independent reading of the saved editor port. Startup, webhook, API
and system jobs do not prepare labels or queue any rollout for ingress.

The owner now verifies revisions using a key derived from `KRILL_SECRET_KEY`
with a separate purpose, host, cluster and manager. Verification survives a
restart under the same identity; a changed port, host, cluster, manager or key
fails. This restores revision verification, not helper adoption. Preparation
neither starts the helper owner nor alters or switches the gateway provider.
The original live scope still requires `via_relay` and an org grant.

**Verified.** The revision regression first failed when a fresh owner rejected
a previous revision; the deploy queue regression first failed when a webhook
received a label; the startup regression first reached `net.Listen` despite
a non-local Docker setting. All three pass with the fix. The database
regression used a fresh, disposable PostgreSQL 17 cluster with the embedded
migrations and a private Unix socket. It only substituted the test's database
factory, not the query or authorization logic; it confirmed that preparation
requires pairing and retains the selected app and grant without granting Link
admission. A second check on that private cluster also covered global placement,
a shared host and the previous applied revision after reinitializing the key.
The daemon-free targeted race checks, integration-tag vet, Linux arm64 binary
and integration-test compilation passed. Private evidence:
`preparation run 52`.

**Exact remaining gates.** `cmd/krill/ingress.go` refuses installed `confirm`
before any transition. The installed `start` preflight in
`cmd/krill/ingress_maintenance.go` rejects applications/managed databases and
live Swarm routing labels. It serves the sealed panel graph, not the dynamic
helper graph. Normal startup does not run the full owner, call
`SetClientIngressPublisher`, or supply `IngressClient`/`IngressRelay` to Link.
The app's `SetViaRelay` and the relay's `ReplaceIngressHosts` have no operator
caller. A tested immutable image ID in a fixture is not a selected and
verified installed artifact with restartable gateway/helper credentials.
Moreover, the current installed `return` returns the gateway before stopping
maintenance, and owner shutdown only attempts bounded helper retirement;
neither is proof that accepted-mode work has quiesced before unguarding.
Do not enable confirmation until all these dependencies are satisfied.

**UNVERIFIED:** positive installed preparation, task inspection and actual
helper re-adoption after a systemd restart, installed recovery after kernel
reboot, and accepted product startup. The previous guest image exports and
boot media had already been removed; this slice did not read from the working
Docker daemon, fetch new images, or run any Docker or testcontainers tests.

## Installed fixed application ingress — 2026-12-12

The fixed scenario supersedes the prerequisite-only contract above for one
app and does not widen the panel-only maintenance trial. On the single local
Swarm manager there is exactly one app task, an unrestricted HTTPS catch-all
domain, the gateway, and no managed DBs or panel domain. The direct route
already serves a system-trusted leaf. With `KRILL_LINK_INGRESS_PREPARE_HOST`
set, a normal manual Deploy prepares the exact live task. The operator sets
`KRILL_LINK_INGRESS_HELPER_IMAGE` to a preloaded native immutable image whose
executable is verified against the installed binary. On the relay with
`KRILL_LINK_INGRESS_RELAY=true`, `krill ingress reserve HOST PEER` replaces the
reservation with that one peer/host through `ReplaceIngressHosts`.

On the client, `krill ingress start` uses `SetViaRelay`, starts the real
helper and dynamic publisher, and produces a pending, guarded witness on the
same gateway service and ACME volume. `krill ingress confirm` saves accepted
ownership only after direct and guarded proof. The paired session must obtain
a fresh proof to admit streams. Restart verifies the same task and creates a
new helper epoch. The publisher-only client refuses control-plane writes
with 423; workload and configuration changes require `krill ingress return`
first. Return durably closes admission and proves the unit and helpers stopped
before removing the guard; unknown quiescence leaves the guard in place.

- [x] Ordinary direct HTTPS works with no opt-in and Link ingress is closed.
- [x] Manual Deploy, exact relay reservation, `start` and guard proof precede
  `confirm`; the relay cannot reach the app while pending.
- [x] Trusted HTTPS POST reaches the selected replica before and after a real
  client `krill.service` restart, on the same app/gateway tasks and leaf and
  with a new helper epoch. Other SNI/authority values do not reach the app.
- [x] The confirmed journal is not restored by the pending watchdog. Return
  verifies quiescence, keeps the gateway service, ports and ACME volume, and
  leaves direct HTTPS live with Link closed.

**PASS, installed single-route gate.** A disposable Linux arm64 VM ran the
built client under the installer unit, plus the ordinary relay in a separate
network and mount namespace, with two actual Docker daemons and PostgreSQL
clusters. There were no shared host mounts, host Docker socket or host TCP
forwarding in the accepted run. Through the reserved `site.installed.example.test`,
the app returned `krill-accepted-app POST /accepted 0d89fb08f3f2` and, after
`systemctl restart krill.service`, `krill-accepted-app POST /after-restart
0d89fb08f3f2`, both with status 200 and the same trusted client leaf. The
helper epoch and gateway generation changed without replacing either task.
Repeated POSTs spanning more than one stock provider poll interval worked;
wrong SNI or authority did not reach the app, writes returned 423, and the
restarted watchdog exited without restoring the confirmed journal. An image
with a non-traversable executable path was refused before the journal or
service changed. The final `return` kept direct trusted HTTPS and closed Link.
Private transcript and artifact manifest:
`accepted run 53 (accepted-serial.log)`
and `sustained-ready.sha256` in the same directory.

Public ACME, multiple hosts or replicas, other application routes, new UI/API
and production rollout remain out of this gate.

## Deploy while fixed ingress is confirmed — 2026-12-12

This follow-up keeps one app, one HTTPS host and one manager. The existing
bearer-authenticated Deploy accepts a new local tag for the selected image
app; the existing deployment status reports the outcome. No other writer is
unlocked. An ineligible service (including StopFirst or exclusive resources)
is refused before the job is created. There is no new listener, published
port or worker entry point. Both replacement app tasks preserve the literal
`ContainerSpec.Env` verified against the running task, not the saved draft;
Swarm templates, mounts, ports, configs and secrets remain ineligible. Env
values are not persisted in the ingress journal, routed through the gateway
provider, logged, or returned in API responses.

A temporary signed standby on the same org network obtains its own leased
helper. The running gateway proves the standby's actual `GET /` over mTLS
against its exact helper SAN before it can become active. The HTTP graph and
Link guard generation need not change to change the verified backend. The
same running guard counts requests at selection; a signed drain witness
requires a different active backend and no pending request on the old one.
The standby then serves while the canonical service rolls to the same image;
a second verified switch and drain leaves only the canonical service. On a
failed standby, the old task and its image remain serving. The journal pins
the final canonical task. Before the recovery follow-up below, interruption
between standby promotion and recording the canonical task was an unresolved
outcome, not a verified rollback to v1.

**Red:** `pre-live-handoff-serial.log` in the private `handoff run 54`
archive records a healthy confirmed v1, the start of a real slow v1 POST,
and HTTP 423 from the existing bearer-authenticated Deploy for `next`.

- [x] A delayed standby leaves v1 serving; every HTTPS POST in the series
  succeeds, new requests switch to v2 before the slow v1 POST completes, and
  the gateway is not replaced or restarted.
- [x] An unready image yields a real Deploy error, v2 stays live, and there is
  no stale standby/helper. Unauthenticated and unrelated writes stay denied.
- [x] The restarted client and the restored direct route serve the current
  canonical v2 task, with the same trusted leaf and gateway service/ports.

**Isolated live gate passed:** `POST /api/v1/apps/<id>/deploy` with `next`
produced manual deployment 3 (`done`). All 169 HTTPS POSTs in the series
succeeded without retries. v2 served new requests before the slow v1 POST
finished with v1's response. The gateway service and running task stayed
unchanged during the rollout. `bad` produced manual deployment 4
(`error`, candidate readiness deadline); another 86 HTTPS POSTs succeeded on
canonical v2 without retries. Only the canonical service and its one helper
remained alongside the gateway. A real client systemd restart kept the v2 task,
gateway and trusted leaf. `return` restored direct v2 HTTPS on the same gateway
service and ports and closed relay admission.

Private evidence: `handoff run 54`
(`accepted-serial.log`, `accepted-evidence.sha256`, `observe-standby.sha256`).
This gate does not cover an interrupted handoff, public ACME, or the broader
KRL-005 matrix.

**Applied environment follow-up:** The same narrow rollout gate saved a new
but unapplied env draft before ingress confirmation. The previous binary
returned HTTP 409 to Deploy; the fixed binary returned deployment 3 (`done`).
The actual v1, standby v2, and canonical v2 HTTPS responses carried the
expected non-secret marker for the applied value, not the draft. All 173
POSTs during the rollout and 86 POSTs during the unready deployment 4
(`error`, readiness deadline) succeeded without retries. No stale standby or
helper remained. Deploy without a token returned 401; Stop and env writes
returned 423. The fixture values were absent from the captured API replies,
guard snapshots, route targets and client logs. This follow-up did not rerun
the restart or return gate and does not establish crash recovery.

Private evidence: `handoff-env run 55`
(`pre-env-green-serial.log`, `live-serial.log`, `live-evidence.sha256`).

## Recover a confirmed app Deploy after a client crash — 2026-12-12

Scope remains the fixed one-app, one-host, single-manager route. Extend the
sealed journal with the deployment identity, immutable image and tag,
authenticated spec fingerprints, exact app/standby bindings, and durable
create, promotion, apply and cleanup intents. Keep environment and secrets out
of the journal. Resume under the same operator lock; never keep the journal
transaction locked across a gateway probe. Reconcile Docker by exact service
identity and expected specs before deciding whether an operation took effect.
Never reuse a previous helper lease. Commit the final tag and outcome together
before clearing the journal, so a restart sees the same deployment result.

Touched owners: `cmd/krill/ingress_app.go` (startup), `cmd/krill/ingress.go`
(status), `cmd/krill/ingress_handoff.go` (coordinator and DB result),
`internal/traefik/ingress_installed.go` and `internal/traefik/ingress_trial_test.go`
(sealed transitions), `internal/docker/ingress_worker.go` (detached helper
identity and cleanup), and `docs/internals/networking.md` (operator contract).
No migrations or new routes.

- [x] In the same private two-Krill VM fixture, kill only the client Krill
  process once standby v2 replies, a slow v1 POST is still pending, and the
  canonical task is v1. Record the refusal on the old binary and the same
  deployment's outcome on automatic restart with the changed binary.
- [x] Verify trusted HTTPS through recovery to the exact canonical task; count
  separately any unavailable attempts after the kill. Prove the same gateway
  and no stale standby/helper. A second restart must not apply again.
- [x] Verify the next authenticated Deploy still works and `return` restores
  direct HTTPS with the current tag. Keep unknown or incompatible evidence
  fail closed; no claim of uninterrupted traffic during a client crash.

**Live result:** The old binary's new systemd PID refused the unresolved
handoff. In the final run, SIGKILL hit the client main PID 4091, 5.55 seconds
into the slow POST and after the standby had responded. The canonical service
still ran v1. systemd started PID 9025 automatically; the first recovered
trusted HTTPS POST reached standby v2 after 3.35 seconds. There were 12 TLS
EOFs before that reply and none thereafter through deployment completion.
The same deployment 3 became `done` (`next`), with canonical task
`jatdgx59fo7tbh2oadwjmn2t9`, no standby and one fresh helper. The same
Traefik service, running task, ports and trusted leaf stayed in use.
Deployment 4 (`bad`) became `error` with 86 POSTs served by canonical v2.
A second restart preserved deployment 3 and the canonical task. Deployment 5
(`again`) then succeeded normally; `return` kept direct v2 and closed relay
admission. No canonical update-response loss or manager/VM crash was injected.

Private evidence: `handoff-resume run 56`
(`pre-resume-first-serial.log`, `live-serial.log`, `live-evidence.sha256`).

## Installed private ACME issuance and renewal — 2026-12-12

Keep the fixed one-host, one-image-app, one-manager mode. A root operator can
explicitly supply a private HTTPS ACME directory on IPv4 and a local PEM trust
bundle when they run `ingress start`. Seal the settings with the candidate.
Keep the original trusted-leaf mode and the stock `le` resolver unchanged.
The candidate uses `le-alpn` and `acme-alpn.json` in the existing volume;
only an explicit private test policy can shorten the renewal interval. Do not
install a TLS-ALPN resolver on the relay or open a new listener.

Use a distinct, bounded Link stream: both ends must see the reserved SNI and
exactly `[acme-tls/1]`. Only that stream can bypass the relay source ranges.
Require the authenticated live peer and reservation, the client role and org
grant, the exact journal-owned host-mode gateway and resolver, and a valid
pending recovery deadline or confirmed intent. The client gateway handles
TLS-ALPN-01 before its HTTP routers. Ordinary relay admission remains closed
until `confirm`. Private mode accepts a changed leaf only with the configured
CA, valid hostname and lifetime, signed route generation and the exact serving
gateway task. Restore stock `le` without copying the private account or leaf.

Touched owners: `cmd/krill/ingress.go`, `cmd/krill/ingress_app.go`,
`internal/config/config.go`, `internal/link/{client,header,ingress,protocol,relay,sni_test}.go`,
`internal/traefik/{ingress_installed,ingress_trial,ingress_trial_test}.go`,
`docs/configuration.md`, and `docs/internals/networking.md`. No schema, UI,
relay bootstrap or deployment-writer changes for this follow-up.

- [x] Record the old binary refusing a clean client before placing an order.
- [x] Run actual `ingress start` on the clean client, with real TLS-ALPN-01
  validation by a private Pebble CA through relay `:443` to client `:443`.
  Reject ordinary relay POST before `confirm`, foreign SNI/authority and mixed
  ALPN; verify the app's marker with strict HTTPS after confirmation.
- [x] Observe a distinct validated order and renewed certificate before the
  previous leaf expires, on the same live Traefik v3.6.1 task, volume and
  account. Strict POSTs with the application marker must succeed before AND
  after the change, with the same SAN and trust chain.
- [x] Verify restored stock routing and pairing on `return`, keeping relay
  app admission closed and never accepting the default certificate.

**Live result:** On the old binary, `ingress start` rejected Traefik's default
certificate before placing an order. In the isolated VM, Pebble v2.8.0 then
validated two distinct TLS-ALPN-01 challenges and issued two leaf certificates
for `site.installed.example.test` (UTC):

| Leaf | Seen | Serial | SHA-256 | NotAfter |
|---|---|---|---|---|
| Initial | 09:02:21 | `59667F11ECB6771B` | `fabaf2793c5a237bd21ec8fb3c11675f4710511fc0a63ef1f56d710c974391f8` | 09:05:20 |
| Renewed | 09:03:14 | `0DFCDEADA0D7D368` | `22405f72553f5601a5f73a348af36a6d5d0fa5f593e447ae165c4ff24be15855` | 09:06:11 |

The CA's issuing root, both observed serials, and the exact SAN were verified
by the live checker. It saw 49 successful relay POSTs before rotation, then
successful direct and relay POSTs with the new leaf. The fixture used a
180-second CA leaf and Traefik's native one-minute renewal checks, with no
clock adjustment or ACME storage writes by the checker. The candidate did
not change the stock ACME store. `return` restored the original spec and
stock routing, pairing stayed usable, and relay app admission closed. On this
clean legacy store `direct_tls=unverified` correctly reported the absence of
a trusted stock leaf. Public ACME, public DNS, Telegram, and multi-node/multi-host
acceptance remain unverified.

Private evidence: `installed-acme run 57`
(`pre-acme-live-1-serial.log`, `live-serial.log`, `live-evidence.sha256`).
All Swarm and DB activity was in the owned guest, with no host Docker socket,
shared filesystem mounts or host forwards; the guest disconnected external
network interfaces before running the applications or CA.

**Production Let's Encrypt opt-in:** The same fixed client can set
`KRILL_LINK_INGRESS_ACME_LETS_ENCRYPT=true` for an explicit `ingress start`.
Public DNS must already point the app hostname at the relay, with `:443`
reachable. Only the fixed production directory is used, with the stock
ACME contact and system TLS roots. The `le-alpn` account and certificates
are kept in `/letsencrypt/acme-alpn-public.json`, independent of both the
private `le-alpn` store and stock `le`. Reject private settings, custom
public CA URLs, test duration overrides, and `KRILL_ACME_STAGING=true` in
this mode. The option has no effect on ordinary startup, installation,
update or role changes. The Link validation, confirmation, renewal and
return paths remain the same; this option does not widen the scope.

Touched owners: `cmd/krill/{ingress,ingress_app,ingress_maintenance_test}.go`,
`internal/config/config.go`, `internal/traefik/{ingress_installed,ingress_trial_test}.go`,
`docs/configuration.md` and `docs/internals/networking.md`.
The offline tests cover the precise production resolver arguments and system
root selection, conflicts, default/preinstalled behavior and the unchanged
private resolver arguments and trust. At this stage no public ACME requests
or DNS changes were made. See the public named-volume gate below for initial
issuance; the Pebble run does not establish public renewal.

### First-order rollout race

- [x] Keep the guarded TLS route available, but withhold `le-alpn` until the
  existing validation witness accepts the exact settled gateway. Do not relax
  the rollout fence for validation, confirmation or recovery.
- [x] Regression: a running candidate with host-mode `:443` and Swarm state
  `updating` receives the TLS route without the resolver; `completed` receives
  the resolver. The previous publisher fails at the `updating` assertion.
- [x] Private Pebble over a paired relay: with a 15-second Swarm update monitor,
  the TCP-ready candidate had no `certResolver` and Pebble had no orders while
  Swarm reported `updating`. The same task then reached `completed`, and Pebble
  validated TLS-ALPN-01 and issued one certificate. Strict relayed POST was
  refused before confirmation and passed afterward. Public ACME was blocked.

### Non-empty client and named-volume Pacer acceptance — 2026-12-12

Baseline: private verified snapshot `20261212T184425Z`. The public Telegram
result in that snapshot is not evidence for either gate below. Use one final
paired run on fresh disposable Linux daemons, with one control-plane node and
one worker, a separate relay and private Pebble only. Do not reuse public test
infrastructure, real tokens, user data or accounts.

**Selected route.** Explicitly prepare and opt in one exposed HTTPS Pacer host
and its exact manager task. The worker hosts a legacy app, never a Link public
listener. Keep the installed provider token, role and org grant, domain and host
ownership, service/task/container/node/network and signed revision checks, and
exact gateway witness. Before any switch, require a complete guarded graph
whose non-selected routes agree with the supported legacy Swarm labels and
panel config. Refuse conflicts, unexplained labels, missing or ambiguous
backends, or another selected route. Do not leave a second, unguarded Swarm
publisher on the shared listener: the authorized SNI with a foreign HTTP Host
must not reach a legacy app or the panel. The selected host has no raw HTTP
fallback; legacy HTTP(S) paths, policies and `le` resolver are not replaced by
`le-alpn`. Preserve the managed DB service and the existing network attachments.
Use the same sealed trial, pre-confirm closure and independent return. Verify
trusted panel and neighbor HTTPS, HTTP behavior, and a DB query before, during
confirmed ownership, and after return; also check exact service identities,
worker sockets, and wrong Host/SNI cases. Private CA roots, not insecure TLS
verification, must be used in this gate.

**Original blockers.** `verifySingleIngressManager` rejected any worker,
`fixedIngressDomain` and `verifyFixedIngressTask` required an empty
installation, and the provider refused enabled panel routes. The fixed
renderer gave every app `noop@internal`. Removing those checks without a
complete guarded graph would silently replace or drop neighboring routes.

**Named volume.** The existing fixed Deploy in `cmd/krill/ingress_handoff.go`
starts a standby before draining the predecessor and explicitly refuses mounts.
Keep that path and its drain proof unchanged for eligible stateless apps. For
this stateful gate, the proposed separate path is an explicit serial handoff:
verify one local named `/data` volume, canonical manager placement, exact live
mount identity and compatible Pacer versions; refuse anonymous volumes, bind
mounts, alternative nodes, extra mounts and other existing exclusions. Drain
admission and wait for the old HTTP requests, then prove the old exact task
has exited before the replacement can mount the volume. Use the normal Deploy
API and existing sealed handoff/recovery barriers. No replacement is selected
without an attested helper, with the expected mount and a successful readiness
check. If the candidate fails, either refuse it before the cutover or re-run
the old immutable image only after the failed candidate has stopped. Keep the
same volume; never restore an older snapshot over newer committed rows. Do
not promise this rollback for an image that can make incompatible schema
changes.

Stock Pacer at `ac1278e6280b0f6af7bc5294f0779accf2236207` declares `VOLUME /data`,
opens SQLite WAL and runs the idempotent history schema on startup; it also
registers the webhook **before** opening SQLite and starting HTTP. Gateway
HTTP drain is not proof of its asynchronous Telegram queue durability.
The lab should mock Bot API over verified TLS without modifying Pacer, retain
updates during retryable unavailability, and prove results against the live
webhook and both existing and newly committed synthetic history rows. During
any transition, verify failed requests cannot fall through to an unverified
backend and that only one application task can write the volume. The prior
volume-free fixture and a standalone SQLite reopen test are not this proof.

**Approved for the isolated stand only.** The operator accepts both measured
interruptions: the same-manager host-mode `:80`/`:443` during StopFirst gateway
activation and return, and a retryable outage for the selected Pacer only
during single-writer Deploy and rollback. The Bot API fixture must hold
unaccepted updates and prove they were processed after the route returns.
Record both intervals. Unknown readiness or rollback stays fail closed.
This does not authorize an outage or any action on a real installation.
Required review stays with the parent before release.

**Implementation.** The fixed graph keeps attested legacy routes and `le`
resolvers while refusing competing routes or a second relay host. The gateway
and selected app are verified on the one active local manager; worker
membership no longer blocks activation. The installed provider resolves
supported neighbor routes only from exact saved-label matches and the live
service VIP on the gateway's org overlay. Managed databases are not changed;
the trusted panel serves its restricted login and static assets during
ownership. Mixed or unrecognized routing labels fail closed at preflight.

The serial Deploy path verifies a selected app-owned plain local named
`/data` volume, the current live mount and immutable previous image before
acceptance. It closes the target, proves HTTP drain with `drain-closed`, and
admits the candidate only after a zero-replica barrier, terminal task states,
absence of any running or pending container attached to the named volume,
and a fresh guarded readiness probe against the new task. The journal binds
versioned paused and running specs plus the volume identity. On failure the
same zero-writer checks precede the restart of the previous image. No old
SQLite snapshot is copied back; preserve the same volume. Eligibility requires
sealed private ACME or an explicit production Let's Encrypt opt-in; a
preinstalled leaf alone does not qualify. Neither ACME mode guarantees
compatibility for arbitrary image upgrades.
The existing concurrent path for mount-free applications is unchanged.

The focused manager, legacy route provenance, and volume-shape checks ran
with no reachable host daemon. The fixture uses stock Pacer release images
and a private Bot API with one synthetic mailbox; it remains a fixture, not
another public Telegram acceptance run.

Earlier focused checks passed on the unchanged ingress code (snapshot fence,
exact task before ACME resolver, guard drain, refusal on unverified return) and
on unmodified Pacer (`pkg/telegram`, `pkg/history`). An earlier attempt at
`TestIngressPreparationDoesNotGrantAdmission` autodiscovered Colima and failed
at the Ryuk socket mount before testing admission; the transient resources
were removed. This work did not repeat that check on the shared daemon.

**Combined live gate — PASS, private lab only.**

- [x] One installed manager plus a real worker, a separate relay daemon and
  private Pebble in an owned Linux guest. Trusted direct neighbor HTTP(S),
  the enabled HTTPS panel's maintenance login page, and a managed PostgreSQL
  query remained usable after activation and after return. The neighbor and
  DB task IDs did not change. No worker `:443` listener. Ordinary relay
  requests were refused before confirm; a mismatched HTTP Host could not
  reach the neighbor or panel via the selected SNI. The gateway returned to
  legacy ownership and the relay route closed. The selected name did not
  have a stock direct TLS leaf; `direct_tls=unverified` on return is expected.
- [x] Stock ARM64 `v1.7.2` -> `v1.7.3` through the existing authenticated
  Deploy endpoint, then one unready test image failed and the prior immutable
  `v1.7.3` resumed on the same `/data`. Both transitions saw a zero-writer
  interval and no sample with more than one writer. The controller also
  checked terminal tasks and absence of mounted running/pending containers
  before starting a writer. SQLite `integrity_check` returned `ok`; the
  original row and the row added after upgrade survived rollback, and a third
  row could be saved afterward.
- [x] The fake Bot API and retry queue held an update through each of
  activation, upgrade and failed replacement. Each got HTTP 200 and one
  reply after recovery, with 92, 13 and 150 unsuccessful delivery attempts
  before that respectively. From first negative sample to successful
  delivery: 22.392s including the pre-confirm closure, 3.157s on upgrade,
  36.610s on failed candidate and rollback. The combined neighbor/panel probe
  recovered 16.792s after its first failed activation sample. The return
  probe observed 18.970s between the first and last negative samples; the
  follow-up was successful but first recovery was not timed. These are
  fixture measurements, not outage or delivery guarantees.

The setup and early activation checks found genuine regressions: Docker can
report an empty endpoint mode while assigning a real VIP, and the ACME app
trial had removed `le` from the candidate even though its new graph included
legacy routes. The final gate allowed implicit VIP only with an exact live
VIP and rejected DNSRR, retained the stock `le` resolver and kept `le-alpn`
and its store separate. Private evidence: `mixed-live run 58` under the
KRL-005 task archive. No production install, public DNS, public CA request,
real bot credential or host Docker was used. Public renewal, general
stateful-image/schema compatibility and the full ordinary panel during
ownership are not covered. No release or required parent review was run.

### Public certificate with a named-volume handoff — 2026-12-12

- [x] Admit the existing serial `/data` path with sealed production Let's
  Encrypt opt-in. No-ACME mode still refuses it; private ACME and the
  mount-free path are unchanged. The admission regression fails on public
  mode before the change and passes afterward; the same regression checks
  private mode, a preinstalled leaf and a bind mount.
- [x] Confirmation, signed closed/drain and candidate proofs use the same
  sealed certificate policy as issuance. Public mode verifies the selected
  hostname against system trust, with no pin across legitimate ACME renewal.
  Volume, task, manager, image and rollback fences are unchanged.
- [x] Public named-volume stand: the relay refused ordinary traffic before
  confirmation. The candidate had to settle with Pacer and the neighbor
  ready before the CA window opened. One normal issuance window produced one
  public leaf for the selected test host in the separate tmpfs store. The
  stock resolver store did not change, the peer had no ACME route, and CA
  egress closed before confirm without a manual retry.
- [x] System-trusted POST succeeded after confirm, before Deploy, after stock
  Pacer `v1.7.2` -> `v1.7.3` and after the unready candidate rolled back to the
  immutable `v1.7.3` image. The same public leaf served throughout the
  handoff checks. On the same named `/data` the monitor saw a zero-writer
  interval in each transition and never sampled two writers. All three
  history rows were present and SQLite `integrity_check` returned `ok`.
- [x] Neighbor HTTP and PostgreSQL `SELECT 42` passed, with no replacement of
  either peer task. The fake Bot API handled one reply per synthetic update;
  no real Telegram traffic. Negative-sample to first accepted POST was
  0.548s after confirm, 4.233s for Deploy and 37.697s for rollback. Neighbor
  HTTP recovered 20.919s after the first failed return sample. Activation
  downtime was not separately timed. Results are measurements, not an SLA.

The isolated public fixture returned to legacy and its guest and relay
stopped. The selected host had no trusted stock direct TLS on return. Private
verified evidence: `public-volume run 59` under the KRL-005 task archive.
Public renewal remains unverified. This does not authorize production
activation or replace required release review.

## First code review dispositions — 2026-12-13

Reviewed the 17 `code-1` findings against the worktree. Evidence below separates
installed behavior, focused regression tests and code inspection. The private
archive is `review-fixes run 60` under the KRL-005 task archive. No second review
or production check was run.

| ID | Disposition | Evidence and limits |
| --- | --- | --- |
| `bugs+impl-1` | fixed | `REVIEW_JOINT_PRIVATE_PASS`: new streams refused during drain; the accepted POST returned in full before old writer stop; replacement used the same volume and peer tasks stayed unchanged. `TestPairedIngressPreservesAcceptedPostDuringDrain` independently checks a real paired Link with PostgreSQL. |
| `bugs+impl-2` | fixed | Same installed run checked the real stock sidecar against an isolated HTTPS target before, during and after fixed ownership, with ordinary requests still closed before confirmation. The process switch itself does not preserve old sockets. |
| `bugs+impl-3` | fixed | Same installed run activated with a deployed internal-only neighbor carrying the stock disabled label. `TestFixedLegacyAppRefusesUnownedRoute` checks that unexpected routing is still refused. |
| `bugs+impl-4` | fixed in code | After a journal attempt, reconciliation gets the same DB fence with an independent bounded context, verifies the exact checkpoint, clears only an unaccepted plan, and launches only a verified committed one. No injected lost COMMIT reply or canceled enqueue on installed Swarm. |
| `bugs+impl-5` | fixed | `TestPublicIngressRequiresDedicatedStoreAndAcceptsRenewal` rejects stock/foreign entries and accepts the dedicated replacement leaf. Public CA and real public renewal were not exercised in this review pass. |
| `bugs+impl-6` | fixed | `LONG_POLL_DELIVERED`: authenticated Deploy status returned after exceeding the listener's five-second default. The deadline extension is limited to this authenticated GET with a valid positive wait. |
| `arch+quality-2` | fixed in code | Mount-free Deploy requires the original service to show an explicit constraint for the verified manager; standby and canonical reuse it. Installed test was serial named-volume, not a competing-worker stateless rollout. |
| `arch+quality-3` | fixed in code | Higher-version sealed predecessor with completed Swarm rollback follows the recovery phase: verify exact fresh canonical task and old image, select it, drain and remove standby, then record error. Automatic stateless rollback was not injected in this run. |
| `arch+quality-6` | fixed | Ordinary relay admission leaves eight TLS-ALPN slots within both relay and per-peer quotas. Mixed-mode client egress reserves the ingress budget as well as the control/closing margin. `TestIngressAndEgressShareStreamBudget` failed at the prior 960 egress allocation, then passed; no mixed-load saturation run. |
| `arch+quality-8` | fixed | History records the immutable result and preserves the requested app tag. A confirmed predecessor release is carried forward only from its authenticated revision with matching effective Swarm runtime. `TestIngressImageCarriesVerifiedReleaseNotSavedDraft` failed without a snapshot, then passed against guest PostgreSQL; it covers the pending draft and a mismatched runtime remaining unknown. Installed handoff ran before this metadata change. |
| `adversarial-1` | fixed in code | Terminal lease closes the attach input; return verifies the manager and reaps only the sealed helper/task/image identity. The installed stand returned to legacy and closed relay; detached-helper crash recovery was not forced in this pass. |
| `adversarial-2` | fixed | `TestIngressHelperRenewsTLSWithoutReplacingTheListener` checked the same listener with controlled time beyond the old leaf expiry; `TestClosedDrainRequiresAbsentSelectionAndNoRequests` rejects a signed target without usable backend trust. No natural 12-hour installed helper rotation. |
| `adversarial-3` | fixed in code | Mount-free acceptance verifies the exact live predecessor container and rejects any actual mount, including anonymous image volumes. Existing volume shape tests passed; an anonymous-mounted live predecessor was not separately deployed in this pass. |
| `docs+tests-4` | fixed | The paired PostgreSQL regression set the relay pool to one connection and asserted both app and Link routes were published. |
| `docs+tests-5` | fixed | Added exactly `docs/install.md` to `touches`. Installer and SSH rollback now point to the current-binary return prerequisite: legacy restored, relay closed, DNS and direct TLS verified separately; no bypass when return is unverified. |
| `docs+tests-6` | fixed | `TestPrivatePebbleIssuesThroughPairedIngress` passed in a fenced Linux guest (8.58s). A fresh private Pebble order used TLS-ALPN-01 through paired Link to real Traefik v3.6.1. The ordinary relay request was refused before confirmation with zero backend hits; after confirmation it served the same strictly verified leaf and the expected backend. The existing negative challenge test is unchanged. |
| `docs+tests-7` | fixed | Networking guide documents the installer-provided systemd recovery unit and the local native image built from the installed binary with its exact image ID. The private fixture used this binary and loader path. |

Installed return reported `gateway=legacy`, `admission=closed` and
`direct_tls=unverified`; it is not proof of DNS or direct certificate recovery.
The joint scenario used a synthetic named-volume application and isolated
HTTPS target, not production Pacer or Telegram. The review guest and both
review runtimes were stopped after the targeted checks.

### Reproduce the positive private ACME regression

In an owned Linux guest with external egress blocked, stage `pebble` and
`pebble-challtestsrv` (Pebble v2.8.0) in an executable directory. Preload
`traefik:v3.6.1`, `postgres:16-alpine` and `testcontainers/ryuk:0.13.0` into
that guest's local Docker daemon. Run from the source checkout in the guest:

```sh
env -u DOCKER_CONTEXT -u DOCKER_TLS_VERIFY -u DOCKER_CERT_PATH \
  -u TESTCONTAINERS_RYUK_DISABLED \
  KRILL_INGRESS_FIXTURE=isolated-linux KRILL_PEBBLE_DIR=/path/to/pebble-bin \
  DOCKER_HOST=unix:///var/run/docker.sock \
  TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=/var/run/docker.sock \
  go test -tags=integration ./internal/link -run '^TestPrivatePebbleIssuesThroughPairedIngress$' -count=1 -v
```

The test generates its own CA credentials and uses loopback-only test ports.
Pebble's DNS points the selected name only at the relay listener. Only the
client Traefik serves the challenge; no certificate is preloaded for that name.
The verified source and sanitized evidence are in `pebble-regression run 61`
under the KRL-005 task archive, separate from the installed review run.

## Second code review dispositions — 2026-12-13

Verified the 101-file `pebble-regression run 61` starting snapshot before
editing. The 19 active findings are tracked below. The separate pre-existing
`docs+tests-10` comment on Deploy tag timing is noted, not a blocker for this
diff, and was not changed. No third review was run.

| ID | Disposition | Evidence and remaining limits |
| --- | --- | --- |
| `bugs+impl-1` | fixed | Both serial and stateless recovery take the enqueue transaction advisory lock at explicit `READ COMMITTED` before a separate state read; canceled or uncertain reads never clear the plan. `TestFixedIngressRecoveryWaitsForEnqueueOutcome` waited on a real PostgreSQL lock and distinguished commit, rollback and timeout, with a one-connection recovery pool and a repeatable-read server session default. It simulates the transaction boundary, not a killed systemd process. |
| `bugs+impl-2` | fixed | Enqueue has its own bounded deadline and passes the transaction-bound preparation into both spec builders. `TestIngressPreparationDoesNotGrantAdmission/one_connection_within_ingress_deploy_transaction` signed candidate and restored refs on the sole occupied PostgreSQL connection. A complete installed enqueue with this pool setting was not run. |
| `bugs+impl-3` | fixed | `TestFixedIngressMountFreeReplacementPinsStockPlacement` accepts the stock label if its sole owner is the verified manager, pins both replacement specs and rejects a label shared with a worker. API fixture, not a panel-driven Swarm rollout. |
| `bugs+impl-4` | fixed | `TestFixedIngressRollbackSeparatesRegistryDigestFromLocalImageID` accepts the sealed registry digest with a separately verified local image ID, and rejects the wrong image or revision. Swarm automatic rollback itself was not run. |
| `bugs+impl-5` | fixed | `TestFixedProbeUsesHTTPSForwardingAndReservedALPN` makes a real mTLS HTTP request; the backend returns 200 only with the expected HTTPS scheme, host and authenticated probe channel. |
| `bugs+impl-6` | fixed | Refuses a configured pre-deploy command before row creation, including a reread under the enqueue fence. The new release does not inherit a command or its old fingerprint. Guest PostgreSQL release history/rollback tests passed; no installed migration command was run. |
| `bugs+impl-7` | fixed, installed verification passed | `krill ingress rotate-gateway-client` selected a new exact internal client leaf without changing Traefik, app or helper identity. The private-Pebble installed run completed 60 numbered HTTPS POSTs without retries or loss (12/33/15 before/during/after); a separate held POST also returned its full body. The domain leaf was unchanged; the same helper returned HTTP 200 with the new client credential and explicitly rejected the old one at TLS. The cutover took 3.406 s. The sealed-journal reopen test kept the committed pin, rejected a stale pre-commit checkpoint and a competing Deploy, and rejected an inconsistent checkpoint. No live Krill restart was mixed into the continuity run. |
| `bugs+impl-8` | recovery runbook | `docs/install.md` documents resetting only the exact restored domain for a new, stock gateway with no local ownership journal, after fencing the old host and withdrawing its relay reservation. If any journal exists or legacy proof is missing the procedure stops. No automatic takeover or database restore on Swarm was exercised. |
| `bugs+impl-9` | fixed in runbook | `docs/install.md` requires confirmed return and panel recovery before uninstall; disables/stops and removes the recovery unit before removing the binary, and treats the released journal as private. No uninstall was run. |
| `arch+quality-2` | fixed | The drain witness has an independent deadline and a new scope check; the same task, generation and paired session remain required. `TestPairedIngressPreservesAcceptedPostDuringDrain` exhausted the regular readiness budget and delivered the entire accepted POST while turning away a new TLS flow. |
| `arch+quality-3` | fixed, installed verification passed | After 15.058 s of client PostgreSQL suspension, past the helper lease, a new relay TLS handshake ended in EOF while the old helper container was still running. Docker events show the old helper retired and a different helper started after PostgreSQL resumed. The same confirmed Swarm app task served HTTPS again 1.318 s after resume, with no change in the Krill systemd `MainPID` or `InvocationID`. The replacement requires the signed backend probe before active selection. |
| `arch+quality-4` | fixed in code | A pre-existing `rollback_completed` is accepted only for the exact sealed predecessor at the original service version; a new candidate cannot use that predecessor exception. No installed restart in the warming phase was run. |
| `arch+quality-5` | fixed in code | Authenticated application hellos release the shared Link handshake slot before PostgreSQL. Ordinary and validation reads have independent limits, and reads no longer run under the flow quota mutex. The paired PostgreSQL and Pebble checks passed; concurrent reconnect and ACME under sustained DB contention was not load-tested. |
| `adversarial-4` | fixed | After pinned mTLS, a reserved ALPN selects a bounded probe quota; ordinary app traffic cannot use it by setting an HTTP header. `TestIngressHelperProbeSurvivesFullApplicationQuota` filled the application counter, verified a new ordinary connection did not reach the backend, and got replies through both the probe and an already accepted application connection. No new listener. |
| `adversarial-5` | fixed, installed verification passed | One accepted POST returned HTTP 200 and its complete body 117.101 s after serial Deploy enqueue. New relay TLS was refused during drain. The old task was the only writer in 220 samples; Docker events place its first stop signal after the complete response and its exit 596 ms before the new task started. The new task was the only writer on the same local named `/data` volume (same mountpoint, creation time and inode); the append-only history preserved the old start, accepted update and reply before the new start. This was a successful Deploy, not a rollback. |
| `docs+tests-5` | recovery runbook | After a lost grant, remove only `KRILL_LINK_INGRESS_PREPARE_HOST` from the systemd environment before `return`, let `return` stop maintenance, then verify the stock panel independently of legacy gateway and app TLS. Installed grant loss and panel return were not reproduced. |
| `docs+tests-7` | fixed | The real paired drain test requires refusal at TLS and exactly one backend hit while also reading the full held POST response. HTTP 503 would not pass the check. |
| `docs+tests-8` | fixed | `TestIngressHelperRenewsTLSWithoutReplacingTheListener` uses the same `Renew` exchange and the helper's production control handler over a paired pipe; the existing listener serves a new leaf past the predecessor's expiry with controlled time. Not a natural day-long or Docker-attach run. |
| `docs+tests-9` | fixed | `TestPrivatePebbleIssuesThroughPairedIngress` issued a certificate in the fenced Linux guest with the validator outside the ordinary IP allowlist; after allowing the client IP, ordinary HTTPS remained closed until confirmation and then served that exact leaf. |

### Gateway client mTLS rotation contract

A root operator can rotate only the internal gateway-to-helper client certificate
on a confirmed fixed route. The same gateway and helper prove the new key before
normal traffic selects it. The journal commits the new exact pin before switching
the signed target and revokes the old pin after outstanding handshakes settle.
Overlap is bounded and cannot be renewed. Already accepted HTTP responses keep
their connections. Recovery never restores an old committed pin; unknown state
closes admission. Deploy and return serialize with rotation. The domain leaf and
Swarm tasks do not change. No credential material enters output or evidence.

The synthetic guest used explicit local Docker sockets; Pebble, relay test
listeners and guest were stopped. The private source and sanitized evidence
are in `code2-fixes run 62`. The separate installed check of that exact
source exercised helper lease recovery and the over-budget serial drain on
one fenced guest. Its runner output and Docker events are in
`installed-edges run 63`. A later run specifically verified the gateway
client credential cutover; see `installed-rotation run 64`. No public
issuance, live Pacer check, installed single-writer rollback or production
action was performed in these checks.
