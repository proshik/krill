---
id: KRL-106
title: Resolve every application reference to one tenant-owned target
kind: fix
status: backlog
priority: 3
component: krill
depends_on: [KRL-104]
touches:
  - tasks/KRL-106-app-references.md
  - internal/api/service.go
  - internal/api/apps.go
  - internal/api/config.go
  - internal/api/domain_settings.go
  - internal/api/runtime_config.go
  - internal/api/resources_write.go
  - internal/api/placement_access.go
  - internal/api/link.go
  - internal/api/apps_test.go
  - internal/api/actions_test.go
  - internal/server/api_handlers.go
  - internal/server/api_handlers_test.go
  - internal/server/api_diagnostics_test.go
  - internal/server/api_provision_test.go
  - internal/server/api_link_test.go
  - internal/server/api_resources_test.go
  - internal/server/api_resources_clients_test.go
  - internal/server/api_placement_clients_test.go
  - internal/server/api_coverage_test.go
  - internal/server/client_ingress_http_test.go
  - internal/server/krillcli_client_test.go
  - internal/krillcli/client/client.go
  - internal/krillcli/client/compat.go
  - internal/krillcli/client/api.go
  - internal/krillcli/client/domain_settings.go
  - internal/krillcli/client/release.go
  - internal/krillcli/client/runtime.go
  - internal/krillcli/client/resources.go
  - internal/krillcli/client/placement.go
  - internal/krillcli/client/client_test.go
  - internal/krillcli/client/diagnostics_test.go
  - internal/krillcli/cli/read.go
  - internal/krillcli/cli/init.go
  - internal/krillcli/cli/cli_test.go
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

Give every existing app operation the same numeric ID or exact, unambiguous
`project/environment/app` target, including backup filters and provision by app.

## Acceptance

- [x] WHEN a caller supplies a reference THEN check live capability and applicable Link grant
      before app lookup. Share parsing across ordinary and locking reads. Missing or foreign
      targets are `not_found` (404); invalid shapes are `invalid`; DB faults are internal.
- [x] WHEN two apps match one path in this org THEN return `invalid` (400) with a numeric ID
      hint before effects including Deploy and Stop. Replace first-match lookup with the exact
      SQL snapshot; retain locked target and rename checks. IDs still select each app separately.
- [x] WHEN any suffix is an app name THEN bare GET means status; only a complete ID or triple
      plus a suffix selects an action by method. Preserve trailing slashes and wrong-method
      denials. Decode REST path segments once, whether chi used RawPath or Path; reject encoded
      separators (`%2F`/`%2f`), not literal `%2F` sent as `%252F`. MCP names stay literal;
      do not path-decode the already parsed `backups?app=` query again.
- [x] WHEN CLI sends a path THEN escape each segment including literal `.` and `..` without
      cleaning or retargeting. Keep old-server detection distinct from ambiguity. Fix `apps`
      hints and `init` first-match selection; never save an ambiguous path for a chosen ID.
      Document ID fallback and escaping in the matrix, internals, both guides and skill.

## Checks

- Seed duplicate paths and a foreign lookalike in PostgreSQL. Compare REST, MCP and built CLI
  for ID, names, every verb collision, escaped ID, spaces, Unicode, `+`, `%`, `?`, `#`, dots,
  malformed paths, grant loss and DB failure. Assert unchanged tags, queue, service and drafts.
- Update KRL-104 `TestAgentSurface` wildcard and egress probes, not just the split unit test.
  Keep positive and negative methods in stock, fixed, return-only and API-off. `make test`;
  `taskmoor validate`.

## Limits / non-goals

No schema, naming bans, new routes, permissions or CLI commands. No `internal/api` import
in CLI production code. Keep fixed REST Deploy restricted; no new fixed tools or writes.

## Scope notes

- `internal/krillcli/deployflow/up.go:163` still prints legacy verb-name advice on a missing
  deployment target. That message and its dedicated test are outside `touches`; `apps` and
  `init` use the current rules.
- `internal/krillcli/cli/root.go:276` treats an empty positional argument like an omitted
  one when `krill.yaml` supplies a default. This happens before client validation and is
  outside `touches`; empty segments in a supplied path are rejected.
- `internal/server/api_diagnostics.go:186` uses `URL.Query().Get("app")`. An empty or
  undecodable query value can look like an omitted filter before the service receives it.
  That adapter is outside `touches`. The shared resolver checks every nonempty decoded app
  filter without a second unescape. CLI refuses an explicitly empty `--app`.

## Context

Static inspection at `35c6693`, no live run. `internal/api/service.go:119-173` passes false,
scans the list and masks ID read errors. `internal/api/actions.go:45,177` use that path;
`internal/api/link.go:291-298` resolves before checking write. Reuse `ApplicationsByExactPath`
and `LockResourceTargets` in `internal/database/queries/applications.sql:40-58` with the
selectors in `internal/api/resources_write.go:32-42` and `internal/api/placement_access.go:54-63`.
`internal/server/api_handlers.go:53-99,143-160,207-241` special-cases only some verbs and escapes.
`internal/krillcli/client/placement.go:39-49` alone escapes dot projects; see also
`internal/krillcli/cli/init.go:63-74,102-109`. KRL-104 supplies the test that references
`apiVerbs` and `postOnlyVerbs` (`internal/server/api_coverage_test.go:334-346,505-577`).
