---
id: KRL-108
title: Share conditional application saves and safe CLI draft handling
kind: fix
status: backlog
priority: 3
component: krill
depends_on: [KRL-106]
touches:
  - tasks/KRL-108-conditional-app-saves.md
  - internal/api/runtime_config.go
  - internal/api/runtime_config_input.go
  - internal/api/runtime_config_fields.go
  - internal/api/resources.go
  - internal/api/resources_write.go
  - internal/api/placement.go
  - internal/api/placement_access.go
  - internal/server/api_runtime_settings.go
  - internal/server/api_resources.go
  - internal/server/api_placement.go
  - internal/server/api_runtime_settings_test.go
  - internal/server/api_runtime_settings_guards_test.go
  - internal/server/api_runtime_settings_clients_test.go
  - internal/server/api_resources_test.go
  - internal/server/api_resources_clients_test.go
  - internal/server/api_placement_test.go
  - internal/server/api_placement_clients_test.go
  - internal/server/api_placement_integration_test.go
  - internal/server/volume_handlers_test.go
  - internal/krillcli/cli/runtime.go
  - internal/krillcli/cli/resources.go
  - internal/krillcli/cli/placement.go
  - internal/krillcli/cli/cli_test.go
  - internal/krillcli/client/runtime.go
  - internal/krillcli/client/resources.go
  - internal/krillcli/client/placement.go
  - internal/krillcli/client/client.go
  - internal/krillcli/client/errors.go
  - internal/krillcli/client/client_test.go
  - docs/internals/agent-api.md
  - docs/internals/agent-api-coverage.md
  - docs/internals/deploy.md
  - docs/internals/cluster.md
  - docs/guides/agent-api.md
  - docs/guides/krill-cli.md
  - skills/krill-deploy/SKILL.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Give KRL-060/069/070 one guarded save path with section-specific validation and effects.
Share the REST client's protected stdin and error handling, not server business logic.

## Acceptance

- [x] WHEN saving THEN check capability before REST body and lookup (write for env batch,
      live operator otherwise), bound original JSON and recheck in Go. Use KRL-106's selector,
      lock the live token/user/membership and tenant chain in `WithConfigTx`, recheck expiry,
      unique name and same ID after waits. Reject ingress ownership, `via_relay` or missing
      transactions. Compare and recompute revision inside the transaction; preserve omissions.
- [x] WHEN contended THEN try applicable placement, env or container-port then global port
      reservations before the gateway fence; no row locks across fence acquisition. Lock
      volumes, ports, domains in order; retain runtime `FOR UPDATE` on volumes/ports for FK
      safety, shared reads elsewhere. Keep schedule, link, metrics and port conflict checks.
- [x] WHEN adding or setting a volume owner THEN use the panel's multi-node rule (all live
      Swarm members or registered workers), not just DB or eligible count. Require explicit
      placement on multi-node; fail closed on failed discovery. Clearing remains possible.
- [x] WHEN reading or saving placement THEN retain runtime plus sorted ready/active IDs as
      its distinct revision, settling guard and full selection. Only after commit reconcile
      labels under the fences; return honest complete/partial `label_sync`. No implicit deploy.
- [x] WHEN CLI sends these drafts THEN share interruptible 64 KiB JSON input, preserve duplicate
      keys for server rejection and validate receipts. Keep HTTP status, safe known `code`,
      validated `request_id` and `Retry-After` when supplied. Never echo proxy text, body,
      redirect or untrusted metadata; no automatic retry. Update matrix, internals, guides and skill.

## Checks

- Race REST/MCP saves on PostgreSQL: one winner, stale 409; rename, expiry/demotion during
  waits, busy locks, ingress 423 and rollback without labels. Test unregistered Swarm workers,
  discovery failure, owner clear and partial labels. Run `TestPlacementSwarm` with
  `-tags=integration` and `KRILL_PLACEMENT_FIXTURE=isolated-dind` on disposable DinD only.
- Exercise built CLI with blocked stdin, interrupt, oversize, duplicate, malformed success,
  409/429/503 and reflected canaries. Compare exits and receipts. `make test`; `taskmoor validate`.

## Limits / non-goals

No generic mutation framework, wire/CLI format, grant, mode or schema changes. No panel
form revisions, single-key env rewrite or merging placement into the config precondition.

## Verification

- `TestConditionalSavesRESTAndMCP` races the two transports on PostgreSQL and repeats
  the stale request after both finish. `TestRuntimeSettingsDetachWaitsForSchedule`
  catches a concurrent FK insert: a temporary `FOR SHARE` mutation allowed detach.
  A deferred constraint in `TestPlacementCommitFailure` rejects COMMIT before labels.
- `TestPlacementSwarm` ran on two isolated DinD daemons. The unregistered worker
  blocked an owner on `any`; a failed node update returned `partial`, then repaired.
- The built CLI rejected malformed receipts, preserved safe refusal metadata and
  exited on the first interrupt with stdin still open. All six commands were also
  checked with an open pipe and 65,537 bytes, with no request sent.

## Scope notes

- The error contract above covers responses to the draft itself. For an exact path
  such as `./production/app`, KRL-106 first probes `GET /api/v1/whoami`.
  `internal/krillcli/client/compat.go:48` (outside `touches`) discards the probe's
  code, request ID and retry hint. A 429 there produced exit 2 and a static message;
  no draft was sent. The compatibility check is unchanged, not duplicated or bypassed.

## Context

`35c6693`, static only. Compare `internal/api/runtime_config.go:130-224` (grant after children),
`internal/api/resources_write.go:45-104` and `internal/api/placement_access.go:64-171` (grant
first). `internal/api/runtime_config_fields.go:42-58` counts stored nodes only; compare
`internal/api/placement.go:48-93` and `internal/server/volume_handlers.go:25`. Input loops:
`internal/krillcli/cli/runtime.go:26-43`, `internal/krillcli/cli/resources.go:29-43`,
`internal/krillcli/cli/placement.go:31-45`. `internal/krillcli/client/runtime.go:37-61`,
`internal/krillcli/client/resources.go:22-37` and `internal/krillcli/client/placement.go:51-66`
discard error fields available in `internal/krillcli/client/client.go:193-215`.
