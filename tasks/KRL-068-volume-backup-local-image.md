---
id: KRL-068
title: Reuse the exact local volume helper image without a registry pull
kind: fix
status: backlog
priority: 2
component: krill
depends_on: []
touches:
  - tasks/KRL-068-volume-backup-local-image.md
  - internal/docker/client.go
  - internal/docker/volume_cleanup_test.go
  - internal/docker/oneoff_test.go
  - internal/docker/sidecar_image_test.go
  - docs/internals/deploy.md
  - docs/internals/operations.md
harness: any
reviews: {spec: 0, code: 0}
created: "2026-12-27"
---

## Goal

Let volume backups use the pinned image already on the selected Docker node even when the registry is unreachable.

## Acceptance

- [x] WHEN the exact reference is local THEN archive, restore, chown and one-off jobs reuse it on their selected daemon without pulling.
- [x] WHEN inspection reports not found THEN pull on that daemon, preserve the digest, consume the response and require the requested image to be available before creating the container.
- [x] WHEN inspection fails otherwise, the context is cancelled or the pull fails THEN propagate failure without falling back to a tag or starting the helper.
- [x] WHEN the built CLI runs `backups run volume <id> --wait` offline on Docker 28.5.2 with the pinned image cached THEN the run succeeds without a pull and the S3 archive contains the original file.
- [x] WHEN only a different image has the tag THEN an offline run fails and a real pull from a local mirror restores the pinned image and produces a valid backup.

## Checks

- Reproduce before and after. Use a disposable isolated Linux Swarm, PostgreSQL and S3; check Docker requests and read the uploaded tar.gz. Exercise restore, chown and state backup where possible.
- Run `make test` with Colima and Ryuk, targeted `go test -race` for Docker, volume and state backup, `go vet ./...`, `git diff --check` and `taskmoor validate`.

## Local verification

On a disposable single-node Linux Swarm (Docker 28.5.2, PostgreSQL 16, Silo), the same CLI failed offline before the fix and succeeded afterwards. Docker requests changed from list and pull to exact inspect and create. A different digest under the same tag failed offline before container creation. The local mirror then served the pinned manifest and layers; both successful backups passed a fresh file-content check after downloading from S3. Restore, chown and a decrypted state dump passed offline. Remote worker selection was covered by transport tests, not a live multi-node cluster.

## Limits / non-goals

No changes to Docker or image versions, CLI, deployment image policy, system settings or shared infrastructure. Only document sidecar image lookup. No external registry writes.

## Context

At `47d2be9`, Docker 28.5.2 can inspect `busybox:1.37.0@sha256:…` while the reference filter in `internal/docker/client.go:651` returns no rows. The CLI acceptance run then failed offline but succeeded with a mirror. `VolumeArchive`, `VolumeRestore` and `VolumeChown` call the helper at lines 677, 726 and 788; `internal/docker/oneoff.go:70` also uses it for the tagged PostgreSQL client (`internal/statebackup/service.go:669`). `internal/docker/predeploy.go:94` and `release.go:113` distinguish not found and verify after pulling. The original observation did not establish behavior on other Docker versions or remote workers.
