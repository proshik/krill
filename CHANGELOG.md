# Changelog

## v0.23.0

### Manage more of Krill from the command line

- `krill-cli remote-deploy APP` queues the saved source without local Docker. Follow the returned ID with `deployment ID --watch`, then check `status APP`. A lost receipt is not a reason to repeat the write.
- Stock REST, MCP and `krill-cli` now cover workspace discovery, projects and environments, systems, app sources and auto-deploy, runtime settings, placement, and domain paths. You can also manage database instances and links, backup schedules, notification policy and organization membership, and inspect cluster and Link activity. Sensitive setup still requires a human operator.

### Before upgrading from v0.22.0

- **Check CI deploy hooks.** Send `Authorization: Bearer <hook-secret>`; a bare secret no longer works. Hook credentials are write-only. To replace one, disable the hook, use HTTPS with `KRILL_SECRET_KEY` configured, and arrange secure transfer to the recipient before re-enabling it.
- **Review existing operator tokens.** They gain new operations where the holder is both an organization admin/owner and an instance admin. Membership access is separate: only an owner can opt a new, expiring `read` token into it. Changing an organization role revokes that user's `write`, `provision`, `operator` and membership tokens in that organization. Removal revokes all their tokens there. Plan for affected CI jobs.
- **Check storage capacity.** Existing tenant backup schedules no longer prune old copies automatically. New schedules use isolated paths; automatic cleanup needs S3 versioning and permission to delete specific versions. Successful manual backups can also prune copies, even while paused.
- **Back up Krill's state.** Migrations 000071–000075 run at startup. Rolling back the binary does not revert the schema, restore data or undo token revocation. The membership revocation triggers remain active on rollback.
- **Refresh open forms and update scripts.** Use exact `project/environment/app` paths or verified numeric IDs. Ambiguous paths and malformed app writes are rejected. For conditional edits read the current revision and review conflicts rather than retrying automatically.

## v0.19.0

### Experimental: Krill Link ingress

Route HTTPS for one explicitly selected app through a paired Krill Link relay. The relay passes TLS through without decrypting it; the client's Traefik terminates TLS. Ingress is off by default. Use the updated `install.sh` to install the recovery unit, then follow the operator procedure (`krill ingress start`, `krill ingress confirm`). **Settings → Updates alone does not install the recovery unit.** Use `krill ingress return` to restore stock routing before replacing or removing an active installation.

For eligible Pacer deployments, updates to a local named `/data` volume run serially: the previous writer stops before the replacement starts. A failed candidate can restore the previous image on that same volume; this does not roll back data or make incompatible schema changes safe. The experimental scope covers the tested single-app path, not arbitrary sites or browsers.

See [installed fixed application ingress](docs/internals/networking.md#installed-fixed-application-ingress) for prerequisites and limitations.
