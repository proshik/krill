---
id: KRL-050
title: Сохранить читаемость карточек клиентов ретранслятора при отображении сервисов
kind: fix
status: backlog
priority: 2
component: krill
depends_on: []
touches:
  - tasks/KRL-050-relay-client-card.md
  - internal/web/templates/link.templ
  - internal/web/templates/link_templ.go
  - internal/web/styles/input.css
  - internal/web/static/app.css
  - docs/internals/ui.md
  - scripts/relay-client-card.browser.js
  - scripts/relay-client-card-fixture.go
harness: any
reviews: {spec: 0, code: 0}
created: "2026-11-29"
---

## Goal

Keep relay clients readable in Settings → Krill Link → Clients, with or
without services in the client's manifest.

## Acceptance

- [x] Each card has a header with the client name, status, and Remove action.
  Session or last-seen details, certificate expiry, and any refusal are below it.
- [x] Services and traffic counters use the full card width below the metadata.
  Long paths and destinations wrap without horizontal page scrolling at desktop,
  intermediate, and narrow widths. Clients without services and an empty list
  still render normally.
- [x] Remove still asks for confirmation; cancelling sends nothing and keeps the
  client. Confirming still submits the same POST. The client-side service list
  keeps its existing presentation.

## Checks

- Run `go run scripts/relay-client-card-fixture.go` with local Playwright and
  Chromium (see the fixture header). Red at `0115eab`: Remove left the name
  row at 1440px and 1000px; at 390px the status and Remove did not line up.
  Long paths or destinations did not wrap at any of those widths. Green after
  `make generate`: headers, metadata, full-width service rows, wrapping and
  traffic counters passed at all three widths, including clients without
  services. The narrow empty list, Cancel and Escape with restored focus and
  no POST, the confirmed POST to the original URL, and the desktop client
  service list also passed. This uses the generated Link template and embedded
  assets over loopback. Playwright intercepts the confirmed POST; no running
  relay or real Remove handler is involved.
- `make generate`, `make test` with both Colima socket settings from the
  Makefile, and `git diff --check` passed. `taskmoor validate` reported zero
  errors and one warning: this new task is not on `master`.
- `taskmoor --source worktree claim` refused KRL-050 as unknown even though
  `taskmoor --source worktree show KRL-050` finds it. No claim is registered.

## Limits / non-goals

Only the relay client card layout, its generated output, UI internals, and the
browser regression. No changes to relay state, authorization or Remove behavior,
shared list styles, client pages, or i18n keys. No shared environment, deployment,
or independent review.

## Context

At `0115eab`, `internal/web/templates/link.templ:279-315` renders a peer as a
`.links li`. `linkServices` (`:525`) adds a fifth direct child after the name,
details, and badge, before Remove. The four-column rule in
`internal/web/styles/input.css:542` sizes the nested list by its content and
squeezes the `minmax(0, 1fr)` details column; Remove moves to the next row.
The narrow rule at `:585` uses a different grid for the same shared list.
