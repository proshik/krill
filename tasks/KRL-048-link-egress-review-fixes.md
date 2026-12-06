---
id: KRL-048
title: Устранить замечания третьего ревью исходящего трафика Krill Link до релиза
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
   current-spec and preparing selections seed safety records before interception.
   A re-selection or Prepare refreshes `deploy_floor`; observing the old applied
   selection or carrying a safety-held name does not. Retirement needs a successful
   later deploy without the name and no old task. Recheck floors under the app routing
   lock before changing DNS; a busy app keeps its aliases.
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

- [x] A replicated↔global placement change never drops DNS interception between removal
      of the old Swarm service and creation of the replacement. The concrete deploy
      attempt stays protected until its target generation/service is observed or that
      same attempt finishes/cancels, including a new service ID.
- [x] Relay PostgreSQL admission has a bounded deadline, is cancelled when its stream,
      session or service closes, and keeps the stream-handler slot until the handler
      actually returns. Reset streams cannot continue waiting on the shared pool or
      displace panel/other-client queries without bound.
- [x] A transient destination-list read error cannot leave a connected client on a
      stale list forever. Relay retries at a bounded frequency until success, keeps
      `hello` before every `lists`, and stops retrying with the session/service.
- [x] A Swarm service left after its application row was deleted causes no FK error,
      does not block reconciliation of other apps or sidecar recovery, and stays
      intercepted until it can safely detach or disappears.
- [x] Re-selecting a served name and Prepare of a deploy applying it both advance its
      `deploy_floor`. Retirement requires a later successful deploy without the name
      and the disappearance of old tasks; an older deployment can never authorize a
      later retirement.
- [x] Removing the final destination creates no new task without interception. Until a
      successful no-destination deploy converges and old tasks leave, every old and new
      task remains on the egress network and is denied there; only then is the network
      detached. A rollback remains fail closed.
- [x] Stopping a global app keeps aliases while any app task is still attached to the
      egress network, even after Swarm has removed the service record.

### Minor

- [x] The v0.17.0 compatibility test requires the expected read timeout and then proves
      the same session still works; closing the session is not success.
- [x] A test changes the list after relay session registration but before the first
      hello, and proves the first message is hello with the current list.
- [x] A stream-bound test goes through `serveConn`: an over-limit connection is refused
      without PostgreSQL, while an admitted connection releases its slot after the
      admission deadline or completion.
- [x] A `Store.Local`/certificate read failure from `DynamicConfig` reaches the HTTP
      handler as an error (500); empty 200 is limited to confirmed absence of routes or
      material.
- [x] Streams rejected before admission allocate no detailed metric entry. Rejections
      are bounded/aggregated, one client cannot occupy all 4096 entries, and successful
      new pairs of other clients stay visible.
- [x] The guide says the first deploy attaches the egress network, while saving another
      destination on an already attached app may enable interception after reconcile,
      before Deploy/Apply settings.
- [x] Internals describe the one-minute check interval without promising recovery in a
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

The RED selectors below were run against the old behavior or with just that guard removed
using a Go overlay. The targeted GREEN suites use `go test ./internal/link ./internal/deploy
./internal/docker ./internal/server -run <selector> -count=1` and the same selection with
`-tags=integration` for tagged cases; PostgreSQL and Swarm use the Colima variables from
`AGENTS.md`. A controlled boundary is not a live reproduction of the same ordering.

| # | RED evidence or coverage gap | GREEN / final targeted evidence |
|---|---|---|
| 1 | `TestPreparedTracksAttemptAndServiceGeneration` with the old settlement: the old generation settled Prepare and the replacement gap dropped DNS. A cancelled worker did not settle its guard when the Stop request timed out first. | `TestCancelledPrepareSettlesAfterStopRequestReturns` PASS; controlled gap, old completion and new generation PASS. `TestPrefixNetworksTracksModeReplacement` on Swarm: new service IDs and retained aliases in both directions. The reconcile in the exact remove/create interval is controlled, not observed live. |
| 2 | `TestRelayAdmissionEndsWhenItsOwnerCloses`: blocked PostgreSQL call outlived stream and session close by more than one second. | PostgreSQL stream/session/service cancellation and 5 s timeout PASS. `TestStreamLimitPerPeer` PASS; relay handler slot is released by the handler's defer. |
| 3 | `TestRelayListDeliveryRecoversAfterDatabaseReadTimeout`: client timed out waiting for the latest list without another edit. | Same PostgreSQL lock times out; after unlock the original session gets the list without another edit. |
| 4 | `TestReconcileDeletedApplicationKeepsAliasesWithoutServedWrite`: SQLSTATE 23503 on a deleted app. | PostgreSQL orphan reconcile passes the write boundary; `TestEgressOnSwarm` retains the orphan's alias and routes a second app. The same suite restores a sidecar scaled to zero. |
| 5 | `TestRecordServedAdvancesFloor`: Prepare left floor 1 instead of deployment 2. `TestReconcileRetirementDefersWhileAppRoutingIsHeld`: stale plan removed the alias while routing held the lock. | Both regressions PASS. `TestReselectionAdvancesFloorWithoutReconcile` checks save/remove plus stale-plan and stale-row rejection; `TestPlanSidecarServedNames` waits for later success and old task/endpoint drain. |
| 6 | `TestBuildSpecEgressNetwork`: empty selection set no preservation prefix. | Spec and `TestEgressOnSwarm` PASS: newly rolled no-name tasks still resolve to the sidecar; later detach produces public DNS. `TestPlanSidecarLastDestinationDetach` and `TestPlanSidecarHoldsNetworkDuringDetachRollbackWindow` PASS; a forced Swarm rollback during detach was not exercised live. |
| 7 | `TestPlanSidecarKeepsCurrentAliasesForDeletedApp/endpoint_after_global_stop` without the endpoint hold: aliases disappeared. | Controlled alias retention PASS; `TestNetworkInspectorSeesGlobalStopDrain` observed the live endpoint after both manager records disappeared and then observed it clear. |
| 8 | Previous test accepted any read error, including a disconnected session. | `TestRelayHelloWithoutEgress` requires `yamux.ErrTimeout`, then pings the same session. |
| 9 | No test exercised a save during registration before hello. | `TestRelayHelloPrecedesListsDuringRegistration`: a real PostgreSQL row lock holds registration; nothing precedes hello and hello carries the new list. |
| 10 | Previous client test exercised counters only. | `TestEgressServeConnBoundsAdmission` sees a blocked PostgreSQL admission, immediate refusal of the next connection, and slot reuse after timeout and normal completion. |
| 11 | `TestEgressConfigEndpoint`: decryption failure returned `200 {}`. | Live HTTP handler plus PostgreSQL: decryption and storage errors return 500; missing grant/routes or key material return empty 200. |
| 12 | `TestTrafficOnePeerCannotConsumeDetailBudget`: after exhausting the global map, a second peer lost detail. | Peer quota test and `TestEgressStreamThroughTheLink` PASS: pre-admission refusals aggregate, successful admitted pairs keep detail. |
| 13 | Prose: interception described as starting at the next deploy only. | Guide and internals distinguish first attach from reconcile of a new save on an attached app. |
| 14 | Prose: next periodic pass described as an at-most-one-minute recovery. | Internals distinguish a one-minute check from task/DNS recovery and a three-minute wait that can fail. |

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
- The initial stop probe saw the manager forget both task and service immediately. A
  follow-up `TestNetworkInspectorSeesGlobalStopDrain` on the local Swarm observed a
  live endpoint past that point and at least until the next inspection; it disappeared
  after drain. The controlled test proves the reconcile action on that observation.
  Multi-node gossip visibility is not established by this single-node test.
- `taskmoor claim` (v0.2.0) refused `KRL-048: no such task` because the contract exists
  only on its task branch. Neither the main checkout nor taskmoor's claim state was changed.
- The initial suite invocation without the in-VM Colima socket override failed in Ryuk;
  the repository's documented environment resolved it. One intermediate integration run
  picked up the stale-retirement RED test before its fix. Another overlapping Swarm run
  returned `update out of sequence` from the unchanged `TestServiceDeployKeepsPrefixedAttachments`
  test and a sidecar rollback followed by a cleanup timeout in `TestEgressOnSwarm`.
  The dedicated Swarm run subsequently passed; the cause of the intermittent Swarm errors
  was not established.
- On the commit candidate, `make test` passed. A full `make test-integration` run
  passed the affected Link, Deploy and Server packages but failed the unchanged
  `TestOverlayNetworkMTU` (`krill-it-mtu-default` was absent from Docker's list).
  No MTU code or fixtures were changed to mask this failure.
- The locally observed global Stop drain and both mode transitions are on Docker
  29.5.2. See the evidence table for the exact boundaries not reproduced live.
- The full `make test-integration` repeat passed (52 packages), including the overlay
  MTU and prefixed-attachment checks. The earlier Swarm failures remain recorded above.
- `go test -race ./internal/link ./internal/deploy ./internal/docker ./internal/server`
  failed twice on the final source in the unchanged Docker log tests. The race is between
  the test's timeout write (`servicelogs_test.go:151`) and a previous test's reader
  (`servicelogs.go:203`). The exact same stack reproduced on base `596a9fb` with
  `go test -race ./internal/docker -run 'TestTaskLogsStream(StopsWithItsContextAndReader|EachFailureIsIncomplete)$' -count=30`.
  The targeted race checks for the changed Link, Deploy, Docker and Server paths and
  the tagged relay protocol tests passed. The unrelated log test race is not fixed here.
- `make generate` left no committed-file drift; `go vet ./...`, `make build`, and
  `taskmoor validate` passed. Validation reported one warning: this task is not on
  `master` yet. No migration or dependency changed.
