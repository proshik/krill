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

- [ ] WHEN setting one env key THEN require `key` and an explicit string `value` (including
      `""`) or `remove:true` without a value. Neither, both, or `remove:false` alone is invalid.
      Keep valid single-line edits, comments, order, classification and draft-only behavior.
- [ ] WHEN deploying THEN empty REST body, `{}` and optional string `tag` retain their meaning.
      Rebuild, Reload and Stop accept no fields (empty body or `{}`). Apply and Rollback keep
      exact integer `expected_latest_deployment_id` (zero allowed), Rollback also requires a
      positive `source_deployment_id`. Only MCP adds required `app`; preserve flat schemas.
- [ ] WHEN input has a typo, case variant, duplicate (including escaped keys), null, wrong type,
      invalid Unicode or trailing JSON THEN refuse without mutation. Bound reads; do not accept
      prefixes. Return safe `invalid` errors for bad arguments, not SDK, driver or input text.
      Keep malformed RPC frames redacted. No secrets in logs, audit, responses or diagnostics.
- [ ] WHEN credentials or mode forbid a call THEN preserve bearer gates before lookup, live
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

## Context

`35c6693`, source only. `internal/server/api_handlers.go:39-49,429-528` decodes one value or
ignores the body; `internal/server/api_app_deploy.go:16,36` shares that helper with provision.
`internal/mcpsrv/tools.go:103-108,467-553` loses value presence; see also
`internal/mcpsrv/release_tools.go:27-65`. Use the exact JSON and raw argument patterns in
`internal/api/runtime_config_input.go:24-79` and `internal/mcpsrv/runtime_settings.go:33-43`
for the new `actions_input.go`. `internal/krillcli/client/api.go:206-242` already separates
set and remove. `internal/api/actions_test.go:617` tests a direct Go call, not wire validity.
