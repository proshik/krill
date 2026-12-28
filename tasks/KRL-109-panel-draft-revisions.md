---
id: KRL-109
title: Prevent stale Advanced and environment forms from replacing newer drafts
kind: fix
status: backlog
priority: 3
component: krill
depends_on: [KRL-108]
touches:
  - tasks/KRL-109-panel-draft-revisions.md
  - cmd/krill/main.go
  - internal/api/service.go
  - internal/api/runtime_config.go
  - internal/api/runtime_config_fields.go
  - internal/api/resources.go
  - internal/api/env_batch.go
  - internal/api/env_classification_test.go
  - internal/api/fixture_test.go
  - internal/deploy/runtime_config.go
  - internal/server/server.go
  - internal/server/mcp_mount_test.go
  - internal/server/client_ingress_provider.go
  - internal/server/app_handlers.go
  - internal/server/api_runtime_settings.go
  - internal/server/org_handlers_test.go
  - internal/server/fakes_test.go
  - internal/server/advanced_handlers_test.go
  - internal/server/app_rbac_test.go
  - internal/server/env_classification_test.go
  - internal/server/env_browser_test.go
  - internal/server/metrics_handlers_test.go
  - internal/server/api_runtime_settings_test.go
  - internal/server/api_resources_test.go
  - internal/server/client_ingress_http_test.go
  - internal/web/templates/app_detail.templ
  - internal/web/templates/app_detail_templ.go
  - internal/web/templates/app_settings.templ
  - internal/web/templates/app_settings_templ.go
  - internal/web/templates/app_vars.templ
  - internal/web/templates/app_vars_templ.go
  - internal/web/i18n/en.go
  - internal/web/i18n/ru.go
  - scripts/env-editor.browser.js
  - scripts/environment-clone.browser.js
  - scripts/environment-clone-live.browser.js
  - scripts/e2e.sh
  - test/acceptance/selfupdate_test.go
  - test/acceptance/statebackup_test.go
  - docs/internals/agent-api.md
  - docs/internals/agent-api-coverage.md
  - docs/internals/deploy.md
  - docs/internals/security.md
  - docs/internals/ui.md
  - docs/guides/agent-api.md
  - docs/guides/krill-cli.md
  - docs/guides/deployments.md
  - skills/krill-deploy/SKILL.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-28"
---

## Goal

Make full Advanced and Variables submissions conditional on what the editor actually saw.
Use KRL-108's Go save rules directly, not REST or a synthetic bearer identity.

## Acceptance

- [x] WHEN rendering either form THEN take fields and opaque runtime revision from one DB
      snapshot. On POST compare under lock before writing. Missing, malformed, wrong-app or
      stale revisions save nothing and show a localized reload-and-review message, never an
      automatic retry. An older conditional REST/MCP write after a panel save still gets 409.
- [x] WHEN current THEN share resource and healthcheck validation, preserve full-form command,
      predeploy and clear semantics versus API patch omissions. Reserve env names and recheck
      duplicates, link collisions and metrics names under lock. Preserve raw text, comments,
      order and public-key pruning. Only the panel can classify; new keys default secret.
      Never deploy or expose values to agents.
- [x] WHEN legacy single-key env writes race THEN edit the latest locked text, not an earlier
      copy. They invalidate open forms but carry no precondition: a later explicit same-key
      edit cannot detect stale intent. Keep fixed env drafts safe even without a deployer.
- [x] WHEN Agent API is off THEN cookie admin/owner forms still work with CSRF and tenant
      checks, without REST/MCP. Keep Advanced's `via_relay` refusal and gateway lock where
      wired. Fixed allows env only, not Advanced; return-only has neither. No secrets in
      revisions, errors, history, logs or member views. Update internals, matrix, guides and skill.

## Checks

- On isolated PostgreSQL race both orders and concurrent saves. Test stale healthcheck,
  resources, env batch, single edits, classification and missing revisions. Update direct
  POST fixtures, browser scripts and acceptance clients to read the form, not bypass the guard.
- `make generate`; `make test`; `taskmoor validate`. In a local browser use two tabs and
  competing API edits, then API-off panel edits. Check HTMX conflict feedback in English and
  Russian, reload, deliberate resubmit and persisted values. Check fixed mode with HTTP fixtures.

## Limits / non-goals

Only these full forms. No new token, public API field, revision table, automatic merge,
placement change or live acceptance run. Keep API secrets redacted and editor pages uncompressed.

## Scope notes

- The history guarantee covers pages served by this version. HTMX may still
  restore HTML cached by an older release in the same tab. The old form has no
  revision and cannot save. Purging pre-upgrade session storage globally would
  require changing the shell or app.js, outside this task. Close old tabs when
  upgrading, especially before switching accounts.
- A legacy single-key call still selects an app ID at lookup, not at commit.
  A concurrent rename can change what the original path means. Rechecking the
  original selector requires passing it from `internal/api/actions.go`, outside
  `touches`. This task protects the text and classification on the selected app,
  not stale intent. Use a numeric ID or a conditional batch in stock.
- A router with neither a pooled deployer nor explicit draft transactions cannot
  offer an editable form. It still serves the surrounding uncompressed page
  (including the reduced compression fixture). Both production modes wire a pool.

## Context

`35c6693`, not browser-tested. `internal/server/app_handlers.go:372-386,947-1070` renders
and saves without a precondition; `internal/web/templates/app_settings.templ:35` and
`internal/web/templates/app_vars.templ:104-132` post full state. Reuse
`internal/api/runtime_config.go:33-73` (status writes can invalidate it). Stock has a pooled
store at `cmd/krill/main.go:313`, but the file fence comes through `newStockAPI` only when
wired (`cmd/krill/main.go:135-146,764-768`). Fixed has a pool but nil deployer
(`internal/server/client_ingress_provider.go:56-71,148-155`); `internal/api/env_batch.go:28-44`
then falls back to an unlocked save. Do not rely on a fixed `config.revision` being present.
