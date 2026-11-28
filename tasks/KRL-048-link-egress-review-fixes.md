---
id: KRL-048
title: Close the third-review gaps in Krill link egress before release
kind: fix
status: backlog
priority: 1
component: krill
depends_on: [KRL-002]
touches:
  - tasks/KRL-048-link-egress-review-fixes.md
  - internal/link/**
  - internal/docker/**
  - internal/deploy/**
  - internal/database/queries/link*.sql
  - internal/database/gen/**
  - internal/server/**
  - docs/guides/link.md
  - docs/internals/networking.md
harness: any
reviews: {spec: 0, code: 0}
created: "2026-11-28"
---

## Goal

Close every confirmed finding from the third review of KRL-002 before link egress can
ship in v0.18.0. The change must preserve the fail-closed boundary through Swarm
service replacement, destination retirement and network detach; bound and cancel
admission/list work; preserve last-known-good sidecar configuration on read failures;
and make the tests and documentation state the behavior that actually holds.

This is a correction to the merged, unreleased KRL-002 implementation. It does not
release, publish or deploy anything. KRL-047 remains the separate task that closes the
residual direct-egress window while the sidecar has zero tasks.

## Root invariants

1. **A deploy attempt owns its protection.** A Prepare guard is identified by the
   deployment attempt and remains until the target service generation is observed
   (same service ID with a newer `ForceUpdate`, or a replacement service ID), or that
   same attempt is confirmed finished/cancelled. An old service or an older attempt's
   callback cannot settle it.
2. **Active names and safety-held names are different state.** Saved, applied,
   current-spec and preparing selections refresh a served name's `deploy_floor`;
   a name retained only to protect old tasks does not. Retirement needs a successful
   later deploy without the name and no old task.
3. **An attachment leaves in two phases.** A deploy removing the last destination
   keeps the app on its egress network, with old and new tasks intercepted and denied.
   Only after that no-destination deploy converges may Krill detach the service; aliases
   remain until no app task still uses the network. A failed update or rollback never
   opens a direct path.
4. **Swarm cleanup does not depend on the application row.** The snapshot retains the
   current sidecar aliases and every live task attachment even if the service or DB row
   disappeared. Such an orphan cannot write a served-row FK, cannot stop reconciliation
   for other apps, and stays intercepted until its tasks disappear.
5. **Every asynchronous operation has an owner.** Admission uses a bounded context
   cancelled by service/session/stream closure; active-handler counts, not yamux's
   already-removed stream objects, own slots. Relay list retry is one service-owned,
   coalesced worker that exits with the service.
6. **Detailed metrics are earned after admission.** Pre-admission refusals use bounded
   aggregate accounting, and each peer has a bounded share of detailed keys so one
   client cannot hide successful pairs of another.
7. **A failed configuration read is not an empty configuration.** Confirmed absence of
   routes or key material may produce an empty 200; a storage/decryption failure reaches
   the HTTP handler and produces 500 so Traefik keeps its last-known-good config.

## Acceptance

### Major

- [ ] A replicated↔global placement change never drops DNS interception between removal
      of the old Swarm service and creation of the replacement. The concrete deploy
      attempt stays protected until its target generation/service is observed or that
      same attempt finishes/cancels, including a new service ID.
- [ ] Relay PostgreSQL admission has a bounded deadline, is cancelled when its stream,
      session or service closes, and keeps the stream-handler slot until the handler
      actually returns. Reset streams cannot continue waiting on the shared pool or
      displace panel/other-client queries without bound.
- [ ] A transient destination-list read error cannot leave a connected client on a
      stale list forever. Relay retries at a bounded frequency until success, keeps
      `hello` before every `lists`, and stops retrying with the session/service.
- [ ] A Swarm service left after its application row was deleted causes no FK error,
      does not block reconciliation of other apps or sidecar recovery, and stays
      intercepted until it can safely detach or disappears.
- [ ] Re-selecting a served name and Prepare of a deploy applying it both advance its
      `deploy_floor`. Retirement requires a later successful deploy without the name
      and the disappearance of old tasks; an older deployment can never authorize a
      later retirement.
- [ ] Removing the final destination creates no new task without interception. Until a
      successful no-destination deploy converges and old tasks leave, every old and new
      task remains on the egress network and is denied there; only then is the network
      detached. A rollback remains fail closed.
- [ ] Stopping a global app keeps aliases while any app task is still attached to the
      egress network, even after Swarm has removed the service record.

### Minor

- [ ] The v0.17.0 compatibility test requires the expected read timeout and then proves
      the same session still works; closing the session is not success.
- [ ] A test changes the list after relay session registration but before the first
      hello, and proves the first message is hello with the current list.
- [ ] A stream-bound test goes through `serveConn`: an over-limit connection is refused
      without PostgreSQL, while an admitted connection releases its slot after the
      admission deadline or completion.
- [ ] A `Store.Local`/certificate read failure from `DynamicConfig` reaches the HTTP
      handler as an error (500); empty 200 is limited to confirmed absence of routes or
      material.
- [ ] Streams rejected before admission allocate no detailed metric entry. Rejections
      are bounded/aggregated, one client cannot occupy all 4096 entries, and successful
      new pairs of other clients stay visible.
- [ ] The guide says the first deploy attaches the egress network, while saving another
      destination on an already attached app may enable interception after reconcile,
      before Deploy/Apply settings.
- [ ] Internals describe the one-minute check interval without promising recovery in a
      minute; the direct-egress window closes only after tasks and aliases are actually
      restored, and `waitService` may wait up to three minutes.

## Implementation plan

### Task 1: Swarm snapshot and attempt-scoped Prepare

- Add focused unit tests that fail because `PrefixNetworks` drops a live task after its
  service record disappears, does not expose current network aliases, and settles a
  Prepare against the old service generation.
- Add service ID/current aliases to the neutral snapshot and retain unknown live task
  attachments conservatively. Search and check every `PrefixNetwork(s)` caller.
- Pass deployment ID through `deploy.EgressHook.Prepare/Changed`; store the attempt plus
  its first observed service ID/`ForceUpdate`, and settle only on a changed generation or
  the matching completion. Check all interface implementations and callers.
- Extend the real Swarm test with `krl048-` objects for mode recreation and removal of a
  global service record while its task still drains. If Docker timing cannot be forced,
  keep the controlled boundary test and record the live race as UNVERIFIED.

### Task 2: Served floors, orphan handling and two-phase detach

- Add PostgreSQL RED tests for re-selecting an existing served name and Prepare advancing
  the floor, plus deletion of the application row while the Swarm snapshot still needs
  its aliases.
- Split the plan output into active names to upsert and safety-held names to keep. Upsert
  `deploy_floor` with the current deployment floor only for active names; generate sqlc.
- Add planning RED tests for the last-destination sequence: first rollout keeps the
  attachment, safe convergence requests detach, old tasks keep aliases, and only an
  unused network retires the rows. Cover rollback and a stale older deploy.
- Preserve the current egress attachment in no-destination app deploy specs. Add the
  narrow Docker operation that removes one network from the current service spec and
  waits through the existing progress boundary; run it only after retirement is safe.
  Keep aliases/served rows until the refreshed snapshot has no app task.
- Extend `TestEgressOnSwarm` to prove a no-destination rollout starts while attached,
  detaches only after convergence, and an orphan service/task does not block another
  app or sidecar repair.

### Task 3: Relay/client admission lifecycle and metrics

- Add integration RED tests with real PostgreSQL pool pressure: relay admission times
  out and is cancelled by stream/session/service closure; active handler slots remain
  occupied until return. Add the required client `serveConn` bound/deadline test.
- Give relay sessions a cancellation context, derive a bounded per-stream admission
  context, and explicitly join the stream-close watcher before forwarding. Gate accepted
  handlers with the active counter rather than `yamux.NumStreams()`.
- Add metric RED tests for rejected arbitrary pairs and one peer exhausting its quota;
  allocate detailed cells only after admission, aggregate earlier refusals, and enforce
  a per-peer detailed-key cap under the existing global bound.

### Task 4: Destination-list recovery and ordering

- Strengthen the old-client test to require `yamux.ErrTimeout` and a successful ping on
  the same session.
- Add a PostgreSQL integration test that row-locks `markConnected`, changes the list
  after registry admission and before hello, then proves hello is first and current.
- Add a transient list-read failure test. Replace per-change fire-and-forget sends with
  one coalescing relay worker, a bounded retry timer and service cancellation; serialize
  pushes so a later change cannot be overwritten by an older read.

### Task 5: Dynamic config and documentation

- Add RED tests for missing material (empty config) versus storage/decryption failure
  (error), and for the HTTP handler preserving the 500 contract.
- Propagate every `Store.Local` error except confirmed missing material.
- Correct `docs/guides/link.md` and `docs/internals/networking.md` for the actual timing
  and reconcile behavior; verify links and consistency with this task and KRL-047.

### Task 6: Final verification and lasting rules

- Run targeted RED/GREEN commands after each group and record the exact commands and
  outcomes below. Run `make generate` after SQL changes and check generated drift.
- Run `go test -race ./internal/link ./internal/deploy ./internal/docker ./internal/server`,
  real PostgreSQL integration tests, targeted real Swarm tests, `make test-integration`,
  `go vet ./...`, `make build`, `make test`, and `taskmoor validate`.
- Inspect the final diff and every changed shared-interface caller. No paid/wide review
  is run (`reviews: {spec: 0, code: 0}`). Commit only this task's named paths.
- Lasting rules: update `docs/internals/networking.md` for behavior that must survive the
  task. If no additional rule emerges, record that in Notes.

## Checks and evidence

Populate each row only after observing the named command; acceptance boxes stay open
until the corresponding GREEN evidence exists.

| Group | RED evidence | GREEN evidence | Final evidence |
|---|---|---|---|
| Prepare / mode replacement | `go test ./internal/docker ... TestPrefixNetworks` and `go test ./internal/link ... TestPreparedDoesNotSettleOnExistingService` failed on the dropped orphan task and premature settlement | focused unit suites PASS; real Swarm `TestPrefixNetworksTracksModeReplacement` PASS (replicated→global changed ServiceID and kept aliases) | pending |
| Admission / lifecycle / limits | pending | pending | pending |
| List retry / hello ordering / v0.17 | pending | pending | pending |
| Orphan service / global stop | pending | pending | pending |
| Served floors / retirement | pending | pending | pending |
| Last destination / detach / rollback | pending | pending | pending |
| Dynamic config / metrics | pending | pending | pending |
| Guide / internals | n/a (prose correction) | pending | pending |

## Limits / non-goals

- Do not implement KRL-047. Two replicas and periodic repair remain mitigation, not a
  proof of fail-closed behavior while zero sidecar tasks exist.
- Do not reopen the documented v0.17.0 rollback plus stop/start-global limitation, the
  pre-deploy-command decision, or KRL-002 round-two documented-only decisions.
- No migration, new dependency, public API or user-visible behavior beyond the fourteen
  corrections. A migration or any tracked path outside `touches` requires owner approval.
- No revust/fourth wide review, push, merge, tag, release, deploy or worktree removal.

## Notes

- Third-review report rechecked against local `596a9fb` on 2026-11-28: all fourteen
  findings are reproducible from the current control/data flow; none is rejected.
- A 2026-11-28 real-Swarm probe with private `krl048-probe-*` objects did not observe
  a live task after the service record disappeared: the manager returned no tasks from
  the first snapshot after removal. The exact removal/task-drain race is UNVERIFIED live;
  the controlled `prefixNetworks` boundary test proves conservative handling when Docker
  does return that state. Mode replacement identity is verified on real Swarm by
  `TestPrefixNetworksTracksModeReplacement`.
