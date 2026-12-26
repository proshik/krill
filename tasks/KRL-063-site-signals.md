---
id: KRL-063
title: Align the landing page and README gallery with the Signals panel
kind: feature
status: backlog
priority: 2
component: site
depends_on: []
touches:
  - tasks/KRL-063-site-signals.md
  - site/**
  - docs/images/overview-*.png
  - docs/images/app-*.png
  - docs/images/topology-*.png
  - docs/development.md
  - README.md
harness: any
reviews: {spec: 1, code: 2}
created: "2026-12-26"
---

## Goal

Show the current panel with sample data on the existing English landing page, including its six walkthroughs. Match the panel's hierarchy, contrast and controls without replacing Hextra.

## Acceptance

- [x] WHEN opening the site or README in either theme THEN the gallery and descriptions match the captured UI and the site has an updated 1200×630 preview.
- [x] WHEN reading the landing page on desktop or mobile THEN text, tabs, focus and actions are distinct and a failed deployment is explained separately from service health.
- [x] WHEN viewing any phase THEN both themes have accurate silent WebM and MP4 clips and posters, retaining the masked terminal installation but no previous panel footage.
- [x] WHEN visiting a Pages subpath THEN navigation, keyboard selection, fallback without scripts, reduced motion, FAQ and the original quick start still work.

## Checks

Build with the pinned Hugo (`make site`, including a Pages base path); check both themes and mobile in a browser, probe media, run `taskmoor validate` and `git diff --check`.

## Limits / non-goals

No application, CI, release or installer changes, live installation, deployment or publishing. Use existing local captures; the demonstration data is not a live infrastructure test.

## Context

`site/content/_index.md:7–12,60–160` describes the hero and six phases; `site/layouts/_shortcodes/landing/phase.html:25–33` emits the themed media. `site/hugo.yaml:43–50` mounts the same gallery as `README.md:20–21,97–104`. Use an independent snapshot of the updated panel, not a runtime dependency on its source.
