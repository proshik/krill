---
id: KRL-064
title: Discard late app and canvas poll responses after navigation
kind: fix
status: backlog
priority: 2
component: krill
depends_on: []
touches:
  - tasks/KRL-064-stale-polls.md
  - internal/web/static/app.js
  - docs/internals/ui.md
  - scripts/stale-polls.browser.js
harness: any
reviews: {spec: 0, code: 0}
created: "2026-12-26"
---

## Goal

Keep a response for a discarded app sheet or environment canvas from attempting
out-of-band swaps after a boosted navigation.

## Acceptance

- [x] WHEN the deployments, app state or canvas poll is still on the current page THEN its out-of-band markers update normally.
- [x] WHEN navigation removes the requesting element before its poll returns THEN the response neither changes the new page nor raises `htmx:oobErrorNoTarget`.
- [x] WHEN a current poll has a missing target THEN HTMX still reports the error.

## Checks

Run `node scripts/stale-polls.browser.js` with Playwright and Chromium, `make test`,
`taskmoor validate` and `git diff --check`.

## Limits / non-goals

No change to form requests, navigation semantics, polling intervals, HTMX itself,
server responses or deployment. No live server required.

## Context

At 2bf4bf9 `internal/web/templates/app_detail.templ:310,325` and
`internal/web/templates/canvas.templ:219` emit `cp-s-app-<id>` out of band.
HTMX resolves that selector in the request source's root; after closing the sheet
that root can be a detached subtree, even if the new canvas has the same id.
Server-rendered markup tests cannot reproduce a browser response racing navigation.
