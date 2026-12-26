---
id: KRL-062
title: Separate service health from deployment failures and improve panel readability
kind: feature
status: backlog
priority: 2
component: krill
depends_on: []
touches:
  - tasks/KRL-062-ui-signals.md
  - docs/internals/ui.md
  - docs/internals/cluster.md
  - internal/database/queries/deployments.sql
  - internal/database/gen/deployments.sql.go
  - internal/database/gen/querier.go
  - internal/server/env_pages.go
  - internal/server/deployment_handlers_test.go
  - internal/topology/canvas*.go
  - internal/web/styles/input.css
  - internal/web/static/app.css
  - internal/web/static/app.js
  - internal/web/i18n/*.go
  - internal/web/templates/canvas*
  - internal/web/templates/app_sheet.go
  - internal/web/templates/app_detail*
  - internal/web/templates/deployments_list_test.go
  - internal/web/templates/ui/*
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-26"
---

## Goal

Make the entire control panel readable in both themes. Distinguish a failed deployment from a service outage on the environment map and application sheet.

## Acceptance

- [x] WHEN the newest attempt fails THEN the environment marks every affected app, links one recent failure unless cloning takes precedence, and exposes no error details. A newer attempt clears the warning on refresh.
- [x] WHEN viewing deployments THEN live tasks, configured image, last successful deployment if available, latest attempt and remaining history are distinct. Refresh keeps stable form targets, permissions and confirmations.
- [x] WHEN navigating the panel THEN shared controls, active navigation, text and status shapes use the same readable hierarchy in both themes. Normal text reaches 4.5:1 on its surface.
- [x] WHEN using the canvas or sheet on wide and narrow screens THEN cards, stacks, creation preview, wires and controls remain usable, including compact sheets and both locales.

## Checks

Run make generate, targeted template, server and topology tests, make test, taskmoor validate and git diff --check. Exercise both polls with isolated PostgreSQL and a controlled engine in a browser. Inspect projects, applications, databases, monitoring, nodes/topology, settings, logs, login and dialogs.

## Limits / non-goals

No schema, deployer, API, landing page or operation changes. Do not infer an active image or automatic rollback. No real cluster acceptance.

## Context

At 6438d1e internal/server/env_pages.go:365 and internal/web/templates/app_sheet.go:116 gate failures on application status. internal/web/templates/canvas.templ:195 refreshes placement but not failures. internal/topology/canvas.go:15 and internal/web/styles/input.css share card geometry. Contrast and layout need browser verification, not just template assertions.
