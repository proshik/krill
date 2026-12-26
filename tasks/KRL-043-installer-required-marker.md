---
id: KRL-043
title: Добавить к релизу файл, указывающий на необходимость запуска install.sh, и учитывать его на странице обновлений
kind: feature
status: backlog
priority: 3
component: krill
depends_on: []
touches:
  - .github/workflows/release.yml
  - internal/selfupdate/**
  - internal/server/update_handlers.go
  - internal/server/update_handlers_test.go
  - internal/web/**
  - docs/install.md
  - docs/internals/operations.md
  - CONTRIBUTING.md
harness: any
reviews: {spec: 0, code: 1}
created: "2026-11-27"
---

## Goal

CONTRIBUTING.md says a release that cannot avoid requiring the installer must say
"requires re-running install.sh" in its release notes. The Updates page cannot read
release notes, so it would offer such a release and the update would leave the host
half-upgraded. A machine-readable asset lets the page refuse it and point at the
installer.

## Acceptance

- [x] WHEN a release needs the installer THEN its assets include a small file (for
      example `requirements.json` with `{"installer_required": true, "reason": "…"}`)
      that the release job adds when a marker in the repository says so, and that is
      covered by `checksums.txt`.
- [x] WHEN the Updates page offers that release THEN it shows the reason instead of
      the install button, and the endpoint refuses it too. Show the pinned install.sh
      command only for an idle, confirmed upstream host. Wait during updates, rollbacks,
      restarts and recovery. Direct containers to image tags and other installations
      (including forks) to their own repository and checked release.
- [x] WHEN a bounded install-time recheck discovers a requirement or fails THEN a
      retry cannot use stale permission, and no newer discovery is overwritten.
- [x] WHEN the asset is missing (every release so far) THEN behavior is unchanged.
- [x] WHEN a host runs a release older than the marker-aware one THEN its updater
      ignores the marker (`internal/selfupdate/checker.go:243-284`, `updater.go:314-330`
      accept any newer latest tag), so the first release that needs the installer
      comes at least one release after the marker-aware one, the release notes still say
      "requires re-running install.sh", and the docs say what an older host sees. Both an
      older and a marker-aware binary are checked against the first marked release.
- [x] WHEN several releases are skipped THEN a marker on any release between the
      running one and the target blocks the update (the checker reads the markers of
      the releases in between, or the marker is cumulative — the spec decides).
- [x] WHEN the docs are updated THEN CONTRIBUTING.md's rule names the marker, and
      `docs/install.md` / `docs/internals/operations.md` describe the refusal.

## Checks

- Unit: checker with and without the asset, distinct localized reasons, skipped releases,
  changed or stalled metadata, concurrent refresh and recovery markers.
- HTTP and browser: pinned upstream command, container, fork, unknown host, busy and
  restarting instances, escaped release text and direct install refusal.
- Local release fixtures: run the packaging step with no marker, at the first mandatory
  tag and later; verify `sha256sum -c`, the upload list and the warning. Do not publish.
- `make generate`, `make test`.

## Implementation notes

- The last mandatory tag is cumulative. No marker ships with this change. Keep it in every
  release once added; see [the contributor rule](../CONTRIBUTING.md#conventions).
- The pre-change and marker-aware selfupdate test binaries ran against the same local
  first-marked fixture. The former proceeded to a simulated restart; the latter refused
  before taking the host lock. No system service was updated.
- `touches` adds only `internal/server/update_handlers_test.go` for the authenticated
  page and direct POST checks, using the existing operator fixture.

## Limits / non-goals

- The asset carries no executable steps.

## Context

- `internal/selfupdate/checker.go` (discovery through the `releases/latest` redirect,
  no GitHub API), `install.go`; `internal/server/update_handlers.go`.
- CONTRIBUTING.md ("Host-side upgrade steps must be idempotent startup code").
