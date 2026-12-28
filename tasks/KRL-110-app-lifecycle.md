---
id: KRL-110
title: Share stock application lifecycle decisions between the panel and Agent API
kind: chore
status: backlog
priority: 3
component: krill
depends_on: []
touches:
  - tasks/KRL-110-app-lifecycle.md
  - internal/deploy/app_lifecycle.go
  - internal/deploy/app_lifecycle_test.go
  - internal/api/actions.go
  - internal/api/actions_test.go
  - internal/server/app_handlers.go
  - internal/server/deploy_handlers_test.go
  - internal/server/stop_cancel_test.go
  - internal/server/app_rbac_test.go
  - internal/server/fakes_test.go
  - internal/server/api_handlers_test.go
  - internal/server/krillcli_client_test.go
  - internal/server/client_ingress_http_test.go
  - internal/mcpsrv/server_test.go
  - internal/web/i18n/en.go
  - internal/web/i18n/ru.go
  - docs/internals/deploy.md
  - docs/internals/agent-api.md
  - docs/internals/agent-api-coverage.md
  - docs/guides/deployments.md
  - docs/guides/agent-api.md
  - docs/guides/krill-cli.md
  - skills/krill-deploy/SKILL.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Move repeated stock Deploy, Reload and Stop decisions into small Go operations on an
already authorized app. Keep authorization, transport responses and presentation separate.

## Acceptance

- [x] WHEN Reload reads live state THEN restart the current spec only if found with desired
      tasks; missing or zero desired queues one ordinary deploy. A failed read does neither.
      Preserve the action, status and deployment ID when queued, panel redirects and flashes.
- [x] WHEN stopping THEN use `Deployer.StopApp` for cancellation and serialized scale-down,
      preserving actor and cancelled IDs. Record idle only after successful scale. Distinguish
      cancellation, engine and status-write failures, including partial success, without leaking
      internals or reporting a failed stop as clean. Keep global service removal semantics.
- [x] WHEN admitting a deployment THEN preserve manual versus API triggers, panel image/tag
      and Git form behavior, API image-only tag validation and job-carried tags. Preserve typed
      refusals, UI messages, REST 409 or 503 with `Retry-After`, MCP codes and audit context.
      Admission is not convergence. Compare Rebuild: no-cache Dockerfile, API image refusal,
      existing direct panel image POST distinct from the visible button.
- [x] WHEN adapters call shared code THEN keep cookie admin/owner and tenant chain independent
      of API enablement, live bearer write and org checks before effects. Fixed Deploy stays
      on the selected-image REST handoff, not the stock queue; no fixed MCP Deploy, Reload or
      Stop. Document differences in internals, matrix, guides and skill without closing KRL-103.

## Checks

- Exercise panel, REST and MCP against disposable PostgreSQL and controlled service states;
  compare actual rows, triggers, tags, calls and errors. Cover global zero desired, unavailable
  engine, busy/full queue, Stop racing queued/preparing/applying jobs and failed idle write.
- Check denial, demotion, API-off panel, fixed and return-only routes; retain client regression
  coverage. Verify changed flashes in a local browser. `make test`; `taskmoor validate`.

## Limits / non-goals

No CLI changes (remote Deploy and Reload output belong to KRL-103), UI-to-REST calls,
new actions, queue rewrite, source editing API, Apply/Rollback or ingress redesign.

## Context

`35c6693`, static comparison, not a Swarm run. Compare `internal/server/app_handlers.go:793-932`
with `internal/api/actions.go:38-198,338-349`; share operations in new `internal/deploy/app_lifecycle.go`
around `internal/deploy/stop.go:286`. The panel logs an idle-write failure then flashes
success; nil-engine fixtures are not evidence of a successful stop. Git source saves precede
admission, unlike retagging. `internal/web/templates/app_detail.templ:484-500` hides Rebuild
for images but `internal/server/app_handlers.go:839-851` does not reject the POST. Global
zero desired can mean no matching tasks (`internal/docker/client.go:471-476,1055-1063`), not
an intentional stop; retain the current branch, record any policy disagreement before changing it.
Fixed checks start at `cmd/krill/ingress_handoff.go:380-401`.

## Verification boundary

The adapters report the outcome returned by `StopApp`, including cancellation errors
reported after successful scale. They cannot recover an earlier persistence failure
masked by a later scale or wait error. In particular, two simultaneous Stops are not
a single transaction: `internal/deploy/stop.go:416` skips an in-progress cancellation
write. The second Stop can finish before the first write fails. Changing this protocol
or the existing low-level persistence log in `stop.go:342` is outside `touches`.
The idle write is not atomic with admission of a new ordinary deploy. No live Swarm
acceptance: global removal was checked with the Docker client against a loopback fixture.
