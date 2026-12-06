---
id: KRL-047
title: Блокировать прямой исходящий трафик в обход Krill Link, когда у сайдкара нет запущенных задач
kind: fix
status: backlog
priority: 2
component: krill
depends_on: [KRL-002]
touches:
  - internal/link/**
  - internal/docker/**
  - internal/deploy/**
  - docs/internals/networking.md
  - docs/guides/link.md
  - AGENTS.md
harness: any
reviews: {spec: 0, code: 2}
created: "2026-11-28"
---

## Goal

An app with a Krill link selection never reaches a selected host directly, also while
`krill-link-egress` has no task at all. Today it does: with no sidecar task Docker's
embedded DNS stops answering the app's egress-network aliases and forwards the name
upstream, so the app gets the real address and its traffic leaves the client install
past the link. KRL-002 measured it on Docker 29.5.2 with `api.telegram.org`: DNSRR
within 5 s, VIP after 10–16 s. It only reduced the risk: two replicas
(`sidecarReplicas`, `internal/link/sidecar.go:37`), Krill never scales the sidecar down,
and every reconcile (`egressReconcile` = 1 minute, `internal/link/egress_manager.go:24`)
redeploys it when fewer tasks run, with an ERROR (`deploySidecar`,
`internal/link/egress_manager.go:326`). A manual scale to zero, a `docker service rm`
or both tasks down is still a fail-open window until the next reconcile. This task
closes it: a selected host stays refused, never direct, whatever the sidecar's task
count.

`kind: fix`, not `design`: the outcome is a behavior of production code proven by an
integration test. Choosing the mechanism is the first step of the plan; Context lists
the options with what was measured and what was not, so the plan can pick one without
a separate design task.

## Acceptance

- [ ] WHEN the sidecar has zero tasks (scaled to 0 by hand, or every task stopped) THEN
      an app with `api.telegram.org:443` selected that connects to `api.telegram.org:443`
      is refused or finds the address unreachable, and never reaches the real address.
      An integration test on a real Swarm (`-tags=integration`) proves it with
      `api.telegram.org`, a name that really resolves on the test host (asserted in the
      test before the check, so a name resolving to nothing cannot pass as fail closed),
      for at least 30 s after the last sidecar task stopped, beyond both measured
      fallback delays.
- [ ] WHEN the sidecar's service is removed and created again (by hand, or by Krill after
      the last egress network went and a new app took one) THEN no app's connection to a
      selected host leaves directly at any point; if the mechanism keeps an address of
      the sidecar in the app's spec, a reconcile that finds it stale logs an ERROR and
      brings the app's spec back in line, and until then the connection is refused.
- [ ] WHEN the sidecar runs again THEN the app's connections go through the link again
      without an operator action.
- [ ] WHEN a connection reaches the link listener THEN only a task of the app on its own
      egress network is taken for that app — the identification is not weaker than
      `egressIndex.lookup` today (`internal/link/egress_plan.go:247`: the PROXY
      destination is the sidecar's address on that network and the source a task of
      `krill-<appID>` on it); a container of another app or organization is refused.
- [ ] WHEN a destination is removed from an app's selection THEN it is still refused
      until a deploy without it has converged, and the served names keep their
      retirement rule (`planSidecar`, `internal/link/egress_plan.go:102`); the existing
      `TestEgressOnSwarm` subtests pass.
- [ ] WHEN the mechanism leaves a resolution path that still falls back (for example an
      app that queries DNS itself and ignores `/etc/hosts`) THEN that path is named in
      the guide's limits and in `docs/internals/networking.md`, with what was measured.
- [ ] WHEN the task is done THEN `docs/internals/networking.md` (Egress), the guide's
      "The sidecar must keep running" paragraph and the AGENTS.md pitfall "The egress
      sidecar must never reach zero tasks" say what holds now, and the unticked
      scale-to-0 case of KRL-002 is answered in this task's notes.

## Checks

- Unit: whatever the chosen mechanism adds — the spec field (with `json:",omitempty"`,
  the AGENTS.md rule for new optional `ServiceSpec` fields), the app identification
  table, the stale-address detection.
- Integration (`-tags=integration`, the Colima env from AGENTS.md): `TestEgressOnSwarm`
  extended — the sidecar scaled to 0 and the app's connection to `api.telegram.org:443`
  refused for 30 s; the sidecar removed and recreated; egress back afterwards.
- A worker node: the sidecar runs on a manager and is reached over the overlay; KRL-002
  left the worker path unverified (single-node suite). Run it on a multi-node Swarm if
  one is available, with `KRILL_IT_CONSTRAINT=node.role==worker`; otherwise say so in
  the notes.
- `make test`; `make generate` only if a `.templ`/`.sql` file changes.

## Limits / non-goals

- The released link core (`v0.17.0`) is not changed. Its documented window stays: there,
  **Stop** removes a global-mode app (`ServiceScale` with 0 calls `ServiceRemove`,
  `internal/docker/client.go:1002` at `v0.17.0`) and **Deploy** creates it from a spec
  without the egress network (`ServiceDeploy` carries attachments over only from a
  running service), so the recreated app resolves real addresses. Raising the rollback
  gate (`link.CoreRelease`) to the release of this task is a separate decision.
- No UDP/QUIC, wildcard or MTProto: the egress limits of KRL-002 stay.
- No change to what the relay checks.
- Not a replacement for the two replicas and the reconcile; they may stay as defense in
  depth.

## Context

Measured 2026-11-28 on the local single-node Swarm (Colima, Docker 29.5.2) with
throwaway `krl047probe-*` services and networks (removed afterwards); nothing here was
run on a multi-node Swarm.

1. **Static `/etc/hosts` entry on a stable sidecar VIP + identifying the app by its
   network** (the option KRL-002 named).
   - Measured: a service created with `--host api.telegram.org:<VIP>`
     (`ContainerSpec.Hosts`, swarm format `IP host`) gets the line in `/etc/hosts`;
     `getent hosts` (musl) returns the VIP while `nslookup` (DNS) returns the real
     address once the alias fell back. With the VIP service at zero tasks a connection
     to the VIP fails with "Host is unreachable" after about 3 s — fail closed; after
     scaling back up the same name reaches the service through the VIP.
   - Measured: a VIP stays across `docker service update --force`, an env change,
     `--network-add` and `--network-rm` of another network; remove + create gives a new
     one on the same network. The old VIP, still in an app's `/etc/hosts`, answered
     "Host is unreachable" too. Not verified: whether IPAM later hands that address to
     another endpoint on the network (on a per-app network that can only be a task of
     the app or of the sidecar).
   - Measured: `docker service update --endpoint-mode vip` switches a DNSRR service in
     place. The sidecar is DNSRR today (`internal/link/sidecar.go:133`) exactly so that
     Krill sees the app's task address; through a VIP the backend saw the network's
     load-balancer endpoint as the source (the `<network>-endpoint` address), as
     KRL-002 also found. So `egressIndex.lookup` (source must be an app task) refuses
     every connection through a VIP; identification would have to go by network: the
     PROXY destination (the sidecar's task address on the app's network) names the app,
     and the source must be that network's load-balancer address on some node. There is
     one such address per node and network; how Krill lists them for remote nodes
     (verbose network inspect, per-node clients) is not checked.
   - Weakening to weigh: the egress networks are created `Attachable: true`
     (`overlayCreateOptions`, `internal/docker/client.go:247`), so a container started
     by hand on a node and attached to an app's egress network would also show up as the
     load-balancer address. That needs docker access on the node; whether anything needs
     the egress networks to be attachable is not checked.
   - Spec plumbing: `docker.ServiceSpec` has no hosts field (`internal/docker/engine.go:47`,
     `buildSwarmSpec` in `internal/docker/spec.go:14`); the VIP on the app's network is
     known only after the sidecar joined it, so `EgressHook.Prepare`
     (`internal/deploy/deployer.go:91`, `Egress.Prepare` in
     `internal/link/egress_manager.go:174`) would have to return it to `buildSpec`
     (`internal/deploy/deployer.go:1234`), and `configFingerprint`
     (`internal/deploy/applied.go:193`) decide whether a VIP change counts as unapplied
     settings. A recreated sidecar (`removeSidecar`,
     `internal/link/egress_manager.go:389`, or by hand) changes every VIP; until the
     apps are redeployed their entries point at a dead address — fail closed, but egress
     is down for them.
   - Covers only resolution through `/etc/hosts` (getaddrinfo and resolvers that read
     it; musl measured, glibc and Go's resolver not); an app that sends DNS queries
     itself still gets the fallback answer. The DNS aliases would stay for those.
   - Rollback: the egress release's deployer (KRL-002) does not know the field, so its
     next deploy drops the entries — back to today's mitigation, not worse.

2. **`--internal` egress network.** Measured: a container on a normal overlay plus an
   `--internal` one keeps its default route through `docker_gwbridge` (`eth1`) and
   reached a public address on port 443 directly; only a container on internal networks
   alone had no default route and got SERVFAIL for external names. An app is always on its
   organization network too (`buildSpec`: `Networks = [org network, egress network]`),
   so making the egress network internal closes nothing. Making the app internal-only
   would cut all of its other internet access. The sidecar is on egress networks only
   (`sidecarSpec`, `Networks: nets`) and reaches Krill's listener through
   `docker_gwbridge` (the comment at `internal/link/sidecar.go:137`); on internal
   networks alone it would presumably lose that route (inferred from the probe, not run
   with the sidecar). Not applicable.

3. **A Krill-controlled upstream resolver** (`ContainerSpec.DNSConfig.Nameservers`).
   Measured: `--dns 203.0.113.1` sets the embedded DNS's upstream — service names still
   resolved, external names timed out after 5 s. A resolver that refuses the selected
   hosts and forwards everything else would make the fallback fail closed for every
   resolution path, `/etc/hosts`-ignoring apps included. Cost: every DNS query of every
   egress app then depends on a new component reachable from every node; where it runs
   and how it fails are not designed or measured. `docker.ServiceSpec` has no DNS
   config either.

4. **nftables/iptables.** The fallback traffic leaves the app's container through
   `docker_gwbridge` with the real destination address. nftables cannot match a TLS
   server name, so rules would have to match the addresses the selected hosts resolve
   to (CDNs, answers that change) and the app's per-task gateway-bridge address on each
   node. `internal/firewall` manages one host table (`table inet krill`) with a dead-man
   switch and leaves the FORWARD path out of scope (`internal/firewall/ruleset.go:49`).
   Judged fragile; not tested.

5. **Partial measures** (narrow the window, do not close it):
   - A global-mode sidecar on `node.role==manager`: measured, `docker service scale`
     refuses a global service ("scale can only be used with replicated or replicated-job
     mode"). It does not stop `docker service rm`, failing tasks or a drained manager,
     and on a single manager it runs one task instead of two.
   - Reacting to the sidecar's Docker events (a task dying) instead of only the one-minute
     ticker (`Egress.Run`, `internal/link/egress_manager.go:144`).

Sources: `tasks/KRL-002-link-egress.md` (the unticked scale-to-0 box and the
"Disagreement with this task and the design note" note), `docs/internals/networking.md`
([Egress](../docs/internals/networking.md#egress-krl-002) and
[A redeploy keeps every `krill-egress-*` attachment](../docs/internals/networking.md#a-redeploy-keeps-every-krill-egress--attachment)),
`docs/guides/link.md` ("What stays true when something fails", "Rollback"),
`TestEgressOnSwarm` in `internal/link/egress_swarm_integration_test.go:324` (its
scale-to-zero subtest checks only that a reconcile restores the tasks).
