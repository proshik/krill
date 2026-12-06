---
id: KRL-049
title: Сохранить доступность меню в шапке при открытой панели ресурса
kind: fix
status: backlog
priority: 1
component: krill
depends_on: []
touches:
  - tasks/KRL-049-navigation-menu-layer.md
  - internal/web/styles/input.css
  - internal/web/static/app.css
  - docs/internals/ui.md
  - scripts/navigation-menu-layer.browser.js
harness: any
reviews: {spec: 0, code: 0}
created: "2026-11-28"
---

## Goal

Make the header menus usable while a resource sheet is open. Keep the sheet
above the page behind it, but below the header navigation. Real modal overlays
must still cover the header.

## Acceptance

- [x] With a wide app Settings sheet open on desktop, the organization and
  environment menus accept clicks where they overlap the second row or sheet.
- [x] On a database server page with a wide sheet and no second row, the
  organization menu accepts clicks over the sheet.
- [x] At 961–1200 CSS px, when the sheet is fixed but the second row is hidden,
  the header menus and the collapsed navigation accept clicks over the sheet.
- [x] On a narrow screen with an in-flow sheet, the environment picker and the
  collapsed navigation still work.
- [x] The palette and confirm dialog still cover the header; Escape and focus
  keep their existing behavior.

## Checks

- Run `scripts/navigation-menu-layer.browser.js` in Chromium against generated
  CSS and the app Settings and database server templates. With the original
  CSS, clicks hit the second row or sheet at 1440px and the sheet at 961px
  and 1200px. After `make css`, the same check passed at all those widths
  and at 390px, including the palette and native confirm checks. This used
  generated templ output, fixture data and real assets served over loopback
  HTTP; it did not exercise a running Krill control plane.
- `make test` passed with the Makefile's Colima settings; `git diff --check`
  passed. `taskmoor validate` reported zero errors and one warning: this new
  task is not on `master`. `taskmoor --source worktree claim` refused the
  task as unknown even though `--source worktree show` can see it.

## Limits / non-goals

Only change CSS layer ordering, its generated asset, documentation, and the
browser regression. No redesign, template or JavaScript changes; no shared
stand, deployment, or independent review.

## Context

`internal/web/templates/shell.templ:113` puts both pickers inside `.bar` and
renders the desktop `.orgrow` as a later sibling. At the base revision, both
sticky siblings used `--z-sticky-nav` in `internal/web/styles/input.css:147` and `:166`;
`.sheet` at `:254` used `--z-modal` alongside the palette and scrim. Raising
`.envmenu` at `:856` cannot lift it out of the bar's stacking context. The app
sheet comes from `internal/web/templates/app_detail.templ:183`; the database
server sheet uses the organization-only frame in
`internal/web/templates/db_servers.templ:67`.
