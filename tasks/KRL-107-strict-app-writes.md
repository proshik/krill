---
id: KRL-107
title: Decode legacy application writes strictly across REST and MCP
kind: fix
status: backlog
priority: 3
component: krill
depends_on: []
touches:
  - tasks/KRL-107-strict-app-writes.md
  - internal/api/actions.go
  - internal/api/actions_release.go
  - internal/api/actions_input.go
  - internal/api/actions_test.go
  - internal/api/runtime_config_input.go
  - internal/server/api_handlers.go
  - internal/server/api_app_deploy.go
  - internal/server/api_handlers_test.go
  - internal/server/api_app_deploy_test.go
  - internal/server/mcp_mount_test.go
  - internal/server/client_ingress_http_test.go
  - internal/server/krillcli_client_test.go
  - internal/mcpsrv/tools.go
  - internal/mcpsrv/release_tools.go
  - internal/mcpsrv/server.go
  - internal/mcpsrv/server_test.go
  - internal/mcpsrv/release_tools_test.go
  - docs/internals/agent-api.md
  - docs/internals/agent-api-coverage.md
  - docs/guides/agent-api.md
  - docs/guides/krill-cli.md
  - skills/krill-deploy/SKILL.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Reject malformed app writes before a typo can clear a variable or start an unintended job.
Use one exact decoder per request shape on original REST bodies and MCP arguments.

## Acceptance

- [x] WHEN setting one env key THEN require `key` and an explicit string `value` (including
      `""`) or `remove:true` without a value. Neither, both, or `remove:false` alone is invalid.
      Keep valid single-line edits, comments, order, classification and draft-only behavior.
- [x] WHEN deploying THEN empty REST body, `{}` and optional string `tag` retain their meaning.
      Rebuild, Reload and Stop accept no fields (empty body or `{}`). Apply and Rollback keep
      exact integer `expected_latest_deployment_id` (zero allowed), Rollback also requires a
      positive `source_deployment_id`. Only MCP adds required `app`; preserve flat schemas.
- [x] WHEN input has a typo, case variant, duplicate (including escaped keys), null, wrong type,
      invalid Unicode or trailing JSON THEN refuse without mutation. Bound reads; do not accept
      prefixes. Return safe `invalid` errors for bad arguments, not SDK, driver or input text.
      Keep malformed RPC frames redacted. No secrets in logs, audit, responses or diagnostics.
- [x] WHEN credentials or mode forbid a call THEN preserve bearer gates before lookup, live
      MCP identity and ingress denials before dispatch. Reject read-only callers before body
      processing in REST. Fixed still allows single env and only its special REST Deploy.
      Record accepted bodies in internals, matrix, both guides and skill.

## Checks

- Send raw HTTP and `tools/call` bytes, not re-marshaled maps. Check canaries in JSON/SSE and
  logs, slow/truncated bodies, large IDs, demotion, no env/tag/history/engine change on failure.
  Use valid env bodies for foreign-org 404 tests, not `{}`. Keep read-token `{}` refusals 403.
- Replay the existing REST client and built CLI set/empty/remove and lifecycle requests on
  disposable fixtures. Run `make test` and `taskmoor validate`.

## Limits / non-goals

No global decoder replacement, provisioning changes, new preconditions, access changes,
CLI features or deployment policy changes. Strictness concerns the wire, not internal callers.

## Verification

`TestAppWriteBodies` sends raw REST and MCP requests over HTTP, checks JSON, SSE and
logs for a canary, and verifies the draft, classification, tag, history and engine effects.
A valid `krill_set_env` followed by `{}` and a legacy batch followed by `null` now get
redacted HTTP 400 without writing. The same session accepts legacy JSON and SSE batches
and a 4 MiB `krill_whoami` POST; a write one byte over the limit gets 413.
`TestAppWriteBodyGuards` checks the REST read gate, connection closure on 403 and
truncated and stalled TCP bodies on both transports. `TestAppWriteExactDeploymentIDs`
uses real PostgreSQL IDs above 2^53. `TestKrillCLISurface/application_writes` exercises
the REST client and built CLI on a disposable server with an offline manifest probe and
test engine. The original matrix, installed-ingress, live demotion and MCP disconnect
checks pass.

## Scope notes

- `internal/mcpsrv/server.go` is the only approved addition to `touches`. A raw POST
  with a valid `krill_set_env` call followed by a second `{}` after the frame returned
  HTTP 200 and wrote the draft. go-sdk v1.8.0 `mcp/transport.go:739` calls
  `internal/json/json.go:40`, which decodes one value without checking EOF. The suffix
  never reaches `params.arguments`, so the handler must check the complete POST before
  SDK dispatch, keeping the SDK's 4 MiB limit separate from the 64 KiB argument limit.

## Context

`35c6693`, source only. `internal/server/api_handlers.go:39-49,429-528` decodes one value or
ignores the body; `internal/server/api_app_deploy.go:16,36` shares that helper with provision.
`internal/mcpsrv/tools.go:103-108,467-553` loses value presence; see also
`internal/mcpsrv/release_tools.go:27-65`. Use the exact JSON and raw argument patterns in
`internal/api/runtime_config_input.go:24-79` and `internal/mcpsrv/runtime_settings.go:33-43`
for the new `actions_input.go`. `internal/krillcli/client/api.go:206-242` already separates
set and remove. `internal/api/actions_test.go:617` tests a direct Go call, not wire validity.
