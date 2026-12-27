---
id: KRL-065
title: Reduce panel transfer and rendering work on navigation and live polls
kind: fix
status: backlog
priority: 2
component: krill
depends_on: []
touches:
  - tasks/KRL-065-panel-performance.md
  - docs/internals/ui.md
  - docs/internals/cluster.md
  - internal/server/static*.go
  - internal/server/render.go
  - internal/server/compression*.go
  - internal/server/app_handlers.go
  - internal/server/deployment_handlers.go
  - internal/server/project_handlers.go
  - internal/server/env_pages.go
  - internal/server/org_handlers.go
  - internal/server/topology_handlers.go
  - internal/server/panel_performance*.go
  - internal/web/templates/app_detail*
  - internal/web/templates/canvas*
  - internal/web/templates/poll*.go
  - internal/web/static/app.js
  - scripts/ui-shell.browser.js
harness: any
reviews: {spec: 0, code: 2}
created: "2026-12-26"
---

## Goal

Speed up boosted panel navigation and live updates without changing presentation or polling intervals.

## Acceptance

- [x] WHEN a client accepts gzip THEN compress substantial text assets and explicitly safe HTML, respecting negotiation, validators, ranges and HEAD; exclude credential views, upgrades, streams, downloads, API and providers.
- [x] WHEN the shown deployments and live state are unchanged THEN even the first 3s poll can return 204. A live-only change must not replace history. Missing hints fall back to full authorized fragments. Preserve role, locale, rollback, pending, age, failure, retry and Swarm recovery behavior.
- [x] WHEN a poll or boosted navigation settles THEN avoid repeated global passes and unnecessary synchronous layouts. Skip unchanged canvas updates at the existing 10s cadence. Keep navigation, controls, focus, scrolling, zoom and filters working.

## Checks

Use router regressions and isolated Chrome with disposable Postgres and synthetic services; compare bytes and render work on the same 42 releases. Run make generate, make test, git diff --check and taskmoor validate. Independent verification belongs to the integration owner.

## Limits / non-goals

No schema, public API, visual, translation, vendor, stale-poll cancellation or infrastructure changes. Keep the asset gate and installed ingress. No shared response cache for private HTML.

## Context

At 2bf4bf9 internal/server/static.go:53 serves raw files, internal/server/deployment_handlers.go:44 sends the whole history and internal/web/static/app.js:903 enhances the entire document per settle target. A reported 42-row panel sent 75,778 bytes on open and 54,413 per poll; the reported multi-second Chrome frames need local profiling, not an assumed cause.
