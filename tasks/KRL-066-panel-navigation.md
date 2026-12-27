---
id: KRL-066
title: Make panel navigation unambiguous and give feedback for user actions
kind: fix
status: backlog
priority: 2
component: krill
depends_on: []
touches:
  - tasks/KRL-066-panel-navigation.md
  - docs/internals/ui.md
  - docs/internals/cluster.md
  - docs/internals/databases.md
  - internal/server/org_handlers.go
  - internal/server/project_handlers.go
  - internal/server/app_handlers.go
  - internal/server/webhook_handlers.go
  - internal/server/volume_handlers.go
  - internal/server/volume_backup_handlers.go
  - internal/server/port_handlers.go
  - internal/server/backup_handlers.go
  - internal/server/bucket_backup_handlers.go
  - docs/internals/deploy.md
  - internal/server/env_pages.go
  - internal/server/db_handlers.go
  - internal/server/db_instance_handlers.go
  - internal/server/bucket_handlers.go
  - internal/server/environment_clone_test.go
  - internal/server/search_handlers.go
  - internal/server/topology_handlers.go
  - internal/server/firewall_state.go
  - internal/server/node_metrics_test.go
  - internal/server/panel_navigation*.go
  - internal/web/templates/*
  - internal/web/i18n/*.go
  - internal/web/styles/input.css
  - internal/web/static/app.css
  - internal/web/static/app.js
  - scripts/panel-navigation.browser.js
  - scripts/panel-history.browser.js
  - scripts/canvas-history.browser.js
harness: any
reviews: {spec: 0, code: 2}
created: "2026-12-27"
---

## Goal

Remove duplicate, misleading and dead actions across the control panel while keeping Signals and existing routes.

## Acceptance

- [x] WHEN an operator views Projects THEN the cluster is a compact responsive table, with one all-nodes link, aligned CPU and memory, unavailable values distinct from zero, and icon plus text states. Other viewers see no cluster.
- [x] WHEN choosing a project, environment or creation action THEN keep one clear entry per destination including zero environments, no implicit switch from a project crumb, and no duplicate search results. Preserve useful close and section links.
- [x] WHEN following topology or firewall links THEN target the actual Swarm ID, scroll and mark the right lane on navigation, reload and history changes. Do not guess absent, ambiguous or unauthorized targets. Support unambiguous legacy names. Verify backup, environment and sheet anchors.
- [x] WHEN copying or waiting for navigation THEN provide localized, truthful, accessible feedback without secrets, including failure and cancellation; background polls must stay quiet. Check other panel controls, keyboard, roles and Back.
- [x] WHEN returning from a system target or superseding a slow boosted GET with another link or Back THEN the selected page, canvas position and history match the latest choice.
- [x] WHEN a canvas has no cards THEN the page and full status refresh omit node filters together. Keep clone status for members without the settings action, and link resource users to a tab they can open.

## Checks

Router tests and isolated Chrome over disposable PostgreSQL with synthetic engine only. Compare light/dark, en/ru, desktop and phone; record coverage and before/after evidence locally. Run make generate, make test, gofmt, node --check, taskmoor validate and git diff --check. Code review belongs to the integration owner.

## Limits / non-goals

No new screens, business logic, role, API, database, vendor, dependency or infrastructure changes. Keep direct URLs, HTMX, confirmation, double-submit and unsaved-edit guards. No live cluster operations.

## Context

At 64f73bd internal/web/templates/org_dashboard.templ:52,87 links a project to its first environment and each sample to Nodes. internal/web/templates/shell.templ:122 repeats that implicit choice. internal/server/topology_handlers.go:198 and internal/web/templates/firewall.templ:118 identify lanes by mutable names. internal/server/search_handlers.go:134,143 emits the same app twice; internal/web/static/app.js:685 ignores a failed copy. Other controls need browser verification.
