---
id: KRL-067
title: Build Git applications with a read-only service home
kind: fix
status: backlog
priority: 2
component: krill
depends_on: []
touches:
  - tasks/KRL-067-rebuild-read-only-home.md
  - internal/builder/git.go
  - internal/builder/git_test.go
  - docs/internals/deploy.md
harness: any
reviews: {spec: 0, code: 2}
created: "2026-12-27"
---

## Goal

Make Git/Dockerfile builds work after a binary-only upgrade under the installed systemd sandbox, without requiring operator configuration.

## Acceptance

- [x] WHEN the service has `ProtectHome=read-only` and no `/root/.docker` THEN a local Git app builds on ordinary deploy and `krill-cli rebuild --watch` exits 0 with a fresh `--no-cache` deployment, status `done` and the new task running at 1/1. The home stays clean.
- [x] WHEN Docker settings are supplied THEN preserve Docker config, context, auth and plugin lookup, explicit Buildx settings, Docker host selection and BuildKit secret delivery.
- [x] WHEN a build succeeds, fails or is cancelled THEN private per-build state stays outside the clone and is removed; operator files are not removed or copied into the build context.

## Checks

- Reproduce on the base revision and run the regression before and after the fix. Compare `BUILDX_CONFIG` alone with the default on a disposable Linux/systemd Docker Swarm. Check the final server through the built CLI, local Git, a clean protected home without overrides, and explicit test settings.
- `go test -race ./internal/builder ./internal/deploy`, `make test` with Colima and Ryuk, `go vet ./...`, `git diff --check`, `taskmoor validate`.

## Limits / non-goals

No installer, unit, CLI, image inspection or unrelated Docker changes. No shared Swarm, real credentials, external pushes or production infrastructure.

## Context

At `47d2be9`, `install.sh:387` protects the home. `internal/builder/git.go:176-183` starts `docker build` with BuildKit enabled after cloning. CLI acceptance twice saw `mkdir /root/.docker: read-only file system` and exit 1; a writable `DOCKER_CONFIG` worked. On a disposable Linux arm64 VM (systemd 255, Docker 28.5.2, Buildx 0.29.1), `BUILDX_CONFIG` alone sufficed. With the same unit, CLI and local Git revision, the original server failed after cloning; replacing just the server binary gave `done` and 1/1 on both deploy and rebuild without overrides. Separate runs checked private base image pulls and plugin discovery with default and explicit Docker configuration, a required BuildKit secret, failure and Stop during a build.
