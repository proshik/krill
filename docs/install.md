# Installing Krill

Krill installs on a Linux server as a host binary managed by systemd, next to its
own Postgres and a Docker Swarm. One command does all of it.

- [Requirements](#requirements)
- [Install](#install)
- [Installer options](#installer-options)
- [Use a managed / external Postgres](#use-a-managed--external-postgres)
- [After the install](#after-the-install)
- [Observability](#observability)
- [Upgrade](#upgrade)
- [Uninstall](#uninstall)
- [Run the container image instead](#run-the-container-image-instead)

## Requirements

- A Linux server, **amd64 or arm64**, with root access. Krill is built to fit a box as
  small as 2 vCPU / 2 GB RAM.
- Ports **80** and **443** free for app traffic and the UI's domain (Traefik), and **8080**
  for the Krill UI until it has a domain.
- Docker is installed for you if it is missing.

## Install

```sh
curl -sSL https://raw.githubusercontent.com/proshik/krill/master/install.sh | sudo sh
```

The installer:

1. installs Docker (via `get.docker.com`) if missing and initializes a single-node Swarm;
2. writes `/etc/krill/krill.env` with a generated admin password and encryption key
   (`KRILL_SECRET_KEY`), created once and kept on every re-run;
3. runs a loopback-only `postgres:17-alpine` container for Krill's own state, on its own
   `krill-state` Docker network rather than the default bridge — build containers also sit
   on that default bridge and could reach any container on it by IP, which a loopback-only
   port publish does nothing to stop;
4. downloads the `krill` binary from the latest GitHub Release and verifies its SHA-256
   against the release's `checksums.txt` (it refuses to continue without one);
5. installs and starts the `krill` systemd service;
6. prints the admin URL and a one-time login.

## Installer options

Prefix the command with any of these:

| Variable | Effect |
|----------|--------|
| `KRILL_VERSION=v0.1.1` | Install a specific release instead of the latest. |
| `KRILL_DOMAIN=apps.example.com` | Base domain for apps (`KRILL_BASE_DOMAIN`). |
| `KRILL_ACME_EMAIL=you@example.com` | Let's Encrypt contact. |
| `KRILL_ADVERTISE_ADDR=203.0.113.10` | Swarm advertise address. Auto-detected by default, and written to `krill.env` either way — worker nodes join at it. |
| `KRILL_DATABASE_URL=postgres://…` | Keep Krill's state in an external Postgres — see below. |
| `KRILL_BINARY=/path/to/krill` | Install a binary already on the host and skip the download — for an air-gapped host or a custom build (`scp` it up first). |
| `KRILL_SKIP_VERIFY=1` | Install a downloaded binary even when the release has no `checksums.txt`. By default the installer fails closed. |

Variables go **after** the pipe, and `sudo -E` passes them through:

```sh
curl -sSL https://raw.githubusercontent.com/proshik/krill/master/install.sh \
  | KRILL_DOMAIN=apps.example.com sudo -E sh
```

## Use a managed / external Postgres

By default Krill's state lives in the local `krill-postgres` container. To keep it off the
box — managed durability and backups — pass `KRILL_DATABASE_URL`, and the local container is
skipped:

```sh
curl -sSL https://raw.githubusercontent.com/proshik/krill/master/install.sh \
  | KRILL_DATABASE_URL='postgres://user:pass@db.example.com:5432/krill?sslmode=require' sudo -E sh
```

- Managed providers (Neon, Supabase, RDS, …) require TLS — include `sslmode=require` (or
  `verify-full`) in the DSN.
- Point it at an **empty** database created at the provider; Krill applies its schema on
  first start.
- The installer checks connectivity before writing any configuration and aborts on failure.
  The DSN password is never printed.
- Backups of the state database are then the provider's responsibility.
- The choice is made at **first install**. Re-running the installer on a local install with
  `KRILL_DATABASE_URL` set does **not** move state to the external database; switching
  backends needs a manual dump and restore. An install that already uses an external DSN keeps
  using it on upgrade.

## After the install

1. Open `http://<server-ip>:8080` and log in with the credentials the installer printed.
2. Point an `A` record at the server and set the base domain for apps (`KRILL_BASE_DOMAIN`
   in `/etc/krill/krill.env`).
3. Serve the Krill UI on its own domain over HTTPS: **Settings → Panel domain**. Until you
   do, the admin password crosses the network in clear text on every sign-in. The steps, the
   confirmation and how to back out are in
   [Serve the Krill UI on a domain](guides/domains.md#serve-the-krill-ui-on-a-domain).

Leave `KRILL_COOKIE_SECURE=false`. Requests that reach the UI through its domain over HTTPS
get secure cookies without it, and setting it to `true` breaks sign-in at
`http://<server-ip>:8080` — your way back in if the domain ever fails. It is only for a TLS
proxy of your own in front of Krill.

Every setting is listed in [Configuration](configuration.md). Logs:
`journalctl -u krill -f`.

## Observability

Krill can run a Grafana Alloy agent on every node to ship host metrics and container logs to
your own Prometheus-compatible storage and Loki — nothing is kept by Krill itself. It's opt-in
from **Settings → Observability** and needs no installer option or environment variable. See
[Observability](guides/observability.md) for requirements, setup and what it costs on a small
server.

## Upgrade

### Before manually replacing the binary on an active fixed-ingress client

If the client is using installed fixed application ingress (KRL-005), complete
`krill ingress return` with the **currently installed binary** before running the installer or
manually rolling back. Confirm that the legacy gateway is restored and relay admission is closed.
If return fails or either state is unconfirmed, stop: keep the current binary and recovery journal
in place. Do not force a binary swap, edit the journal, or restore the gateway by hand to bypass it.

Return closes access through the relay. Verify DNS points to the intended legacy endpoint and
verify the certificate served for the hostname there separately; successful return does not prove
that direct HTTPS is ready. See [installed ingress](internals/networking.md#krill-link).

### From the UI

**Settings → Updates**, instance admins only. Krill checks GitHub for a newer release once a
day (`KRILL_UPDATE_CHECK_INTERVAL`; `0` disables the background check, **Check now** always
works) and puts an "update" badge on the Settings tab of the top bar when one is found.

If an upgrade needs host changes, **Updates** shows the reason instead of the button and
refuses a direct install request. This applies even if you skipped the release that first
needed the change. On a recognized, idle `install.sh` host, the panel shows the
[installer command](#with-the-installer) for the **checked tag**, not the latest release at
execution time. For a fork, follow the installation instructions for that tag in your
`KRILL_UPDATE_REPO`. For a container, [change the image tag](#run-the-container-image-instead)
instead of creating a host service. If Krill cannot confirm the installation type, use the
original installation method and the instructions for the displayed release.

Once the installer has upgraded Krill to that version or later, the same change won't block
future UI updates. If the check fails, use **Check now** again before installing; a previously
shown version is not enough.

**Older versions can still show Update even when it is unsafe.** Support for the
`requirements.json` release asset ships at least one release before the first mandatory
installer change. Binaries without support ignore the asset. Read the release notes before
upgrading: if **"requires re-running install.sh"** applies to your host installation, use the
[installer](#with-the-installer), not the button. If a binary-only update already started,
**do not run the installer while the automatic rollback timer is armed**. Follow the checks
below before completing the host changes, even if the panel appears to be back.

Clicking **Update** downloads that release's binary and `checksums.txt`, verifies the SHA-256
— the same trust model as `install.sh`: TLS to GitHub plus the checksum file from the same
release, no separate signature — smoke-tests the download with `--version`, keeps the current
binary as `krill.prev`, replaces it, and restarts Krill. While it restarts, the UI answers a
"Krill is starting" page for a few seconds; the Updates page reloads itself and then shows
"Updated from X to Y".

The button is disabled, with the reason shown, unless Krill is running the way `install.sh`
installs it — Linux, systemd, root, with the binary's directory, `/etc/systemd/system` and
`/run` all writable — and it is offered only to a release build (a binary built from source
reports a development version and is never offered an update). It also refuses while a deploy,
a database or volume backup/restore, or a database instance's node move is running. That check
runs when you click and again once the download is verified, just before anything is replaced
and Krill restarts; work started in the last seconds before the restart can still be
interrupted. The container image never self-updates — pull a new tag instead (see
[Run the container image instead](#run-the-container-image-instead)).

If the new binary does not come up within 10 minutes, it is rolled back automatically — see
[Rollback](#rollback) below.

When a release changes the gateway's (Traefik's) own configuration, the first start after the
update redeploys the gateway once. Traefik holds ports 80 and 443 on the host, so the old task
stops before the new one starts: apps are unreachable for a few seconds and open connections —
WebSockets, long downloads — are dropped. The release that made the gateway's timeouts explicit
and added `KRILL_GATEWAY_ACCESS_LOG` is such a release, even with the access log left off.

### With the installer

**Agree a maintenance window with all operators first.** Prevent new updates and
rollbacks from the UI and API (including automation) until the installer finishes.
Check **Settings → Updates** or `krill-cli update status` on the intended instance.
Wait for any active phase (`downloading`, `verifying`, `backing_up`, `installing`,
`restarting`), rollback or recovery to finish. A job may already be running before
any marker or timer exists. Resolve any uncertain operation by ID and check the
host before proceeding. `install.sh` replaces the binary and removes `krill.prev`
without taking the managed update lock. If an old
updater installed only the binary, let the new process confirm startup or let the automatic
rollback complete (the timer can take 10 minutes). Do not stop the timer or remove markers
to make the installer run sooner.

On the server, check `systemctl list-units --all 'krill-update-*'` for pending or running
restart and revert timers and services. Confirm `/run/krill-update-pending`,
`/run/krill-update-rolledback`, `/run/krill-update-reverting`, `/run/krill-update-revert-failed`
and `/run/krill-update-reverted` are absent (see [recovery](#recover-a-stalled-update)). Reload **Updates**
and compare the running version with `/usr/local/bin/krill --version`. If the service is not
healthy, the versions differ or the outcome is unclear, stop and inspect `journalctl -u krill`
before proceeding. A binary-only upgrade may still need host changes even if its version is
already current.

For an active KRL-005 client, [complete ingress return first](#before-manually-replacing-the-binary-on-an-active-fixed-ingress-client).

For the checked upstream release, use the command shown in **Updates**: it pins both the
script and `KRILL_VERSION` to that tag. The command below is only for an intentional upgrade
to the **latest upstream release**, not a fork or a container.

```sh
curl -sSL https://raw.githubusercontent.com/proshik/krill/master/install.sh | sudo sh
```

It downloads the latest release binary and restarts the service; Postgres, its data and the
generated secrets are kept. Database migrations run automatically when the new binary starts.

Needed when a release changes something the running binary can't change about itself — the
systemd unit, the bundled Postgres container, `krill.env` — its release notes then say
"requires re-running install.sh". Otherwise it is just another valid way to upgrade. It keeps
the update drop-in from a prior UI update but removes `krill.prev`: that binary may be several
releases old by then, so the **Roll back** button disappears until the next update from the UI.

### Rollback

**Automatic:** UI and API updates require `flock` (util-linux) and arm a 10-minute
systemd timer before restarting. If the new binary has
not taken over serving the UI by the time the timer fires, the timer puts `krill.prev` back
and restarts Krill; the Updates page then reports the update as rolled back. Rebooting inside
that window clears the timer — the new binary then starts unguarded, and `krill.prev` stays in
place either way. Stopping Krill inside the window does not cancel the timer: when it fires, it
puts the previous binary back and starts Krill again. To keep Krill stopped, first run
`systemctl stop krill-update-revert.timer`. A unit hardened with `ProtectSystem=strict`
(`install.sh` does not set this) needs `ReadWritePaths=/usr/local/bin /etc/systemd/system /run`
added, or the Updates page reports the binary's directory as read-only and never offers an
update.

**Manual:** the Updates page offers **Roll back to vP** when `krill.prev` is a release older
than the running one, no timer involved. Before swapping binaries by SSH on an active KRL-005
client, [complete ingress return first](#before-manually-replacing-the-binary-on-an-active-fixed-ingress-client).
The SSH swap:

```sh
mv /usr/local/bin/krill.prev /usr/local/bin/krill && systemctl reset-failed krill && systemctl restart krill
```

`krill --version` prints the version of whichever binary is installed and needs no
environment at all, so it is safe to run first.

Neither kind of rollback undoes database changes made by the newer release — only the binary
goes back.

Rolling back to a release without the Valkey engine (v0.6.0 and earlier) keeps Valkey
instances listed, but that binary has no driver for them: do not deploy, start, stop, change
or delete a Valkey instance from it — on those releases the action crashes Krill (it restarts on
its own). Apps keep the connection values injected by their last deploy. Releases from this one
on refuse such an action with an error instead.

The same releases do not know bucket links (or buckets, systems and bucket backups, which they
simply do not show). A container keeps the bucket values it was started with, but redeploying a
bucket-linked app from such a release starts it **without** them. Do not redeploy those apps
until you upgrade again, or put the values into the app's environment by hand first (read them
on the bucket page; the secret key is shown to admins).

Rolling back to a release without the [observability agent](guides/observability.md) leaves
the agent running with nothing managing it; remove it with `docker service rm krill-alloy-node`
and its configs and secrets labelled `krill.observability=node-agent` (see
[Turning it off](guides/observability.md#7-turning-it-off--troubleshooting)).

Rolling back below the release that brought the [Krill link](guides/link.md) core (whose
deployer keeps every app's attachments to `krill-egress-*` networks on a redeploy) removes that
guarantee. An older deployer builds an app's spec with its organization's network only, so the
first redeploy there drops the app's egress network and its destination aliases: the app's
traffic to those destinations then leaves the host **directly**, from this host's own address,
instead of failing closed. A rollback by one release from the link's egress release is safe,
which is why the egress release ships after the core release. What decides it is the version a
rollback goes back to: the one in `krill.prev` (`krill.prev --version`) for **Roll back** and
for the automatic revert. An update that skips the core release — straight from a release
without the link to the egress release or later — leaves a `krill.prev` without the
guarantee. Confirming the update only ends the automatic revert; **Roll back** to that
`krill.prev` stays possible, and a redeploy after it sends link apps direct. So update through the
core release first, or do not route apps through the link while `krill.prev` predates it. If you must go further back on a link client, first remove the
app's link destinations and redeploy it on the newer release, or do not redeploy apps with link
destinations until you upgrade again. A relay loses nothing but
its link route: clients reconnect once it is back on a release with the link.

**A failed migration is not rolled back.** Migrations run when the new binary starts. If one
fails, or Krill is killed in the middle of one, the database is left marked "dirty" and no
binary starts against it — the previous one the timer puts back included. `journalctl -u krill`
then shows `database schema is dirty at version N`. (`systemctl stop` and the timer's restart
let a running migration finish, as long as it does within systemd's stop timeout — 90 seconds
by default; a `kill -9` or a crash does not.) Recovery is manual and careful:

1. Back up Krill's database first — for the bundled Postgres,
   `docker exec krill-postgres pg_dump -U krill krill > krill-backup.sql`. If
   [Krill backups](guides/krill-backups.md) are on, the newest snapshot under `pre-update/`
   was taken just before the update and is the safer starting point (see
   [Restore Krill's state from a backup](#restore-krills-state-from-a-backup), runbook B).
2. Read in `journalctl -u krill` which migration failed and why; its SQL is
   `internal/database/migrations/<N>_*.up.sql` in that release's source.
3. Fix the data or the schema by hand until it matches version N either fully applied or not
   applied at all.
4. Mark the version clean (`docker exec -it krill-postgres psql -U krill krill`): after
   verifying the schema matches version N, `UPDATE schema_migrations SET dirty = false;` — or,
   to have migration N run again, `UPDATE schema_migrations SET version = <N-1>, dirty = false;`.
5. `systemctl restart krill`.

### Recover a stalled update

Use independent host access. Pause changes through the panel, API and SSH. Do not
run the installer, submit a new UUID, clear markers or reboot. Check the running
version, the original operation ID (if any), `journalctl -u krill -u krill-update-revert
-u krill-update-restart`, `systemctl list-jobs` and `systemctl list-units --all 'krill-update-*'`.
Wait for both transient services to finish. **Do not interrupt an armed recovery.**
Only after the attempt has actually failed, stop any elapsed update timers still
loaded and verify no update timer, service or job can still run. Respect the
[ingress restrictions](#before-manually-replacing-the-binary-on-an-active-fixed-ingress-client).

For the default paths, use a root shell in a coordinated maintenance window. Hold
`flock -x /run/krill-update.lock` (for example, `flock -x /run/krill-update.lock sh`)
through inspection and any renames, **not** through restart. Under the lock recheck
the units, the single JSON marker in `/run`, its `operation_id`, `from` and `to`,
and the installed files. Verify regular non-symlink binaries against the trusted
release checksums before checking `--version`. If evidence conflicts, stop.

- `krill-update-rolledback`: if `krill` is already `to`, the manual swap happened.
  Fix the restart refusal; **do not swap again**. The receipt can be `unknown`
  after 30 seconds even though the source process still says `restarting`.
- `krill-update-revert-failed`: the automatic restore failed (`revert_failed`);
  no restart was requested by that attempt. `krill-update-reverting` left by a
  stopped service means the restore may have been interrupted. If `krill` is
  still `to`, restore write access and, if missing, stage a verified executable
  for `from` at `/usr/local/bin/krill.prev`. Move that file over `/usr/local/bin/krill`
  once. If `krill` already matches `from`, skip the move. **Only after verifying
  `from` in place**, rename the same marker to `/run/krill-update-reverted`.
  Preserve the JSON; do not recreate `pending`.
- `krill-update-reverted`: verify `krill` is `from`; only the restart remains.

Exit the locked shell. With the marker still in place, restart `krill.service`
from the host, check readiness and marker consumption, and reread the original
UUID. Expect `confirmed` for the manual rollback or `reverted` for the failed
install. An older binary may leave the outcome unknown; never infer success
from the version alone.

### Upgrading an install from before v0.1.0

An install built before the first release — from source or through `KRILL_BINARY` — gets
several one-time changes on its first start after the upgrade. Read this before upgrading
one:

- **Krill's Postgres container is recreated.** The installer removes `krill-postgres` and
  starts it again on the `krill-state` network — same volume, same data, a brief restart. A
  running container can't be moved to another network in place.
- **Every organization moves onto its own overlay network.** This runs in the background
  once the server is already listening. Moving a service means redeploying it, so a
  Dockerfile app is rebuilt (from the build cache). With several such apps, expect the first
  while after the upgrade to be slower than usual; nothing is down for the whole duration.
  Stopped apps and stopped database instances stay stopped.
  - An organization is recorded as moved only once every deploy of its pass succeeds. If the
    process restarts mid-pass, or one app's redeploy fails, the organization's **whole** pass
    runs again on the next start — including rebuilding its Dockerfile apps — until it
    completes.
- **Default resource limits start applying.** Because the network move redeploys everything,
  it is the first time `KRILL_DEFAULT_MEMORY_LIMIT` / `KRILL_DEFAULT_CPU_LIMIT` (`512m` /
  `1.0`) reach apps and database instances that have no limit of their own. Anything running
  above those values can be OOM-killed or throttled by this background pass. **Before
  upgrading**, set an explicit limit on anything that needs more (in the UI you are upgrading
  from: the app's **Advanced** tab; in the redesigned UI: the app's **Settings** tab,
  **Resources**; or the database instance's settings), or raise or empty the defaults.
- **Private Git hosts are blocked by the egress guard.** A Dockerfile app whose `git_url`
  points at a private address (a Git server on your LAN or on the host itself) now stops
  building on that forced rebuild. Set `KRILL_ALLOW_PRIVATE_EGRESS=true` before upgrading if
  you build from one.

## Restore Krill's state from a backup

This applies when [Krill backups](guides/krill-backups.md) were set up. The backup restores
Krill's **configuration**, not your workloads. After a restore:

- Swarm services must be redeployed.
- App volumes, app databases and buckets come back only from their own backups.
- Worker nodes belonged to the old swarm and must be removed and re-added **before** you redeploy.

You need the age private key (`krill-backup-key.txt`), the old `KRILL_SECRET_KEY` to read the
encrypted secrets, and, for a new host, a copy of `/etc/krill/krill.env` saved beforehand with the
other settings runbook A carries over. Keep all three somewhere other than the host; the copy of
`krill.env` holds `KRILL_SECRET_KEY` and the admin password, so store it like the key. Add a
lifecycle rule that aborts incomplete multipart uploads after one day to the backup bucket; a
Krill killed mid-backup would otherwise leave billed, invisible leftovers.

### Restoring the dump

Both runbooks use this procedure. Use `bash` (the `pipefail` option below is not in every `sh`).
Without it a wrong key or a damaged object can look like a successful restore: `psql` sees an
empty input, or only the beginning of the dump, and commits that.

1. **Verify the object first**, before touching any database. This decrypts and decompresses the
   whole object and throws the result away; every stage must succeed:
   ```sh
   set -o pipefail
   age -d -i krill-backup-key.txt <object> | gunzip > /dev/null && echo "object OK"
   ```
   Stop here if it does not print `object OK`.
2. Recreate the target database empty. For the bundled Postgres:
   ```sh
   docker exec krill-postgres psql -U krill -d postgres -c 'DROP DATABASE krill' -c 'CREATE DATABASE krill OWNER krill'
   ```
3. Restore from the same object, still with `pipefail` set:
   ```sh
   age -d -i krill-backup-key.txt <object> | gunzip | docker exec -i krill-postgres psql -v ON_ERROR_STOP=1 --single-transaction -U krill -d krill \
     && echo "restore OK"
   ```
   If this does not print `restore OK`, do not start Krill and do not retry on top of it: `psql`
   may already have committed part of the dump. Repeat step 2, then step 3.
4. **Check the result before starting Krill.** The schema must be clean and the data present:
   ```sh
   docker exec krill-postgres psql -U krill -d krill -c 'SELECT version, dirty FROM schema_migrations' -c 'SELECT count(*) FROM applications'
   ```
   `dirty` must be `f`, and the counts must look like your installation.

**Match the client to the dump.** Recent `pg_dump` releases write `\restrict` / `\unrestrict`
lines, and a `psql` that is too old for them rejects the dump. Check for the line and read the
header (the "Dumped by pg_dump version" line sits a few lines down, after `\restrict`):

```sh
age -d -i krill-backup-key.txt <object> | gunzip | grep -m1 '^\\restrict'
age -d -i krill-backup-key.txt <object> | gunzip | sed -n '1,12p'
docker exec krill-postgres psql --version   # an external database: the psql you restore with
```

If the dump contains `\restrict`, use a `psql` of at least 13.22, 14.19, 15.14, 16.10 or 17.6
within its own major, or any 18 or newer: a `psql` of a different major below its own threshold
(for example 17.5) rejects the dump even when its version number is larger. The simplest safe
choice is the `postgres:<dump major>-alpine` image (the same image Krill dumps with).

Check this before you reset anything: a restore that stops on the first line of the dump has
already lost the old data. If your `psql` is older, prefix every `psql` below with
`docker run --rm -i --network host -e PGHOST -e PGPORT -e PGUSER -e PGSSLMODE -e PGPASSFILE -v "$PGPASSFILE:$PGPASSFILE:ro" postgres:<major>-alpine`
(drop `--network host` and the SSL variables you do not need; a `verify-full` connection also
needs the CA file mounted and `PGSSLROOTCERT` set).

For an **external database**, do not put the connection string on the command line: it would be
visible to every process listing and audit log on the host. Use libpq's environment variables and
a password file readable only by you instead, and run the same `psql` command without
`docker exec`. First read the real database name, user and host from `KRILL_DATABASE_URL` in
`/etc/krill/krill.env` (the path is its database; `<db>` and `<owner>` below mean those values,
not necessarily `krill`) and use them in every command, including the checks:

```bash
export PGHOST=db.example.com PGPORT=5432 PGUSER=<owner> PGSSLMODE=verify-full
export PGPASSFILE="$HOME/.krill-pgpass"
# Type the password at the silent prompt (in bash); it never appears on a command line or in shell history.
# libpq's password file needs \\ for a backslash and \: for a colon, so escape them first.
( umask 077; read -rs -p 'Database password: ' PW && echo \
  && PW=$(printf '%s' "$PW" | sed 's/[\\:]/\\&/g') \
  && printf '%s:%s:*:%s:%s\n' "$PGHOST" "$PGPORT" "$PGUSER" "$PW" > "$PGPASSFILE" ); unset PW
```

(Or create the file with an editor under `umask 077`. Do not use a literal password in a command.)
Then run steps 2 to 4 with `<db>` in place of `krill` and without `docker exec`; step 2 becomes:

```sh
psql -d postgres -c 'DROP DATABASE "<db>"' -c 'CREATE DATABASE "<db>" OWNER "<owner>"'
```

A managed service may not let you drop the database, or your role may only own objects inside
it. Then reset the schemas instead, and do not assume they are only `public`. List what exists
and what the dump creates:

```sh
psql -d <db> -c '\dn'
age -d -i krill-backup-key.txt <object> | gunzip | grep '^CREATE SCHEMA'
```

Drop only schemas that Krill's role owns and that also appear in the dump's `CREATE SCHEMA`
list, plus `public` if Krill owns it, each with `DROP SCHEMA "<name>" CASCADE`; never drop a
schema owned by another role (a provider or an extension may keep its own). See the owners with
`psql -d <db> -c '\dn+'` (the Owner column), or list Krill's with
`SELECT nspname FROM pg_namespace WHERE nspowner = '<owner>'::regrole`. Then
`CREATE SCHEMA public` if it is gone (or use the provider's own reset). The dump has no
`CREATE DATABASE` and does not carry database-level settings, so a `search_path` set with
`ALTER DATABASE` or `ALTER ROLE` is not restored: if your installation had one, set it again
(`ALTER DATABASE "<db>" SET search_path = ...`) before step 3. For the check in step 4, connect
exactly as Krill does (same `KRILL_DATABASE_URL`, so its options apply) and read
`SHOW search_path` together with `SELECT version, dirty FROM schema_migrations`: it must find the
restored table without schema qualification. Finally `rm -f "$PGPASSFILE"`. To keep the private
key off the host, decrypt on your workstation and pipe the result over `ssh`.

### A. Lost host, new host

1. Run `install.sh` (for an external database, with the new `KRILL_DATABASE_URL`). Use a release
   equal to or newer than the snapshot's; `install.sh` installs the latest. Never use an older
   one.
2. `systemctl stop krill`. The first start already migrated and seeded an empty database.
3. In `/etc/krill/krill.env`, set the **original** `KRILL_ADMIN_EMAIL` and `KRILL_SECRET_KEY`
   (from your saved copy of the old `krill.env`).
   Setting `KRILL_ADMIN_EMAIL` when running `install.sh` does not carry over: the installer
   always writes `admin@krill.local` (or `admin@<KRILL_DOMAIN>`). Krill promotes the account named
   there to instance operator on every start and demotes every other one, so with a different
   address your restored operator loses access to Nodes, Firewall and the other pages the rest of
   this runbook needs. Without the old `KRILL_SECRET_KEY` the encrypted secrets are unreadable and
   the operations that need them fail visibly. Copy over from that copy every other line you had
   added or changed as well (for example `KRILL_ALLOW_PRIVATE_EGRESS`, `KRILL_PUBLIC_URL`,
   `KRILL_TELEGRAM_PROXY`): `install.sh` writes only its own lines, and backup storage on a
   private address needs `KRILL_ALLOW_PRIVATE_EGRESS=true` again.
4. Fetch the backup object with your storage's own tool, onto your workstation or the host.
5. Restore the dump as described in [Restoring the dump](#restoring-the-dump), including the
   checks. Then, with Krill still stopped (with an external database, use your `psql` setup and
   the real database name instead of `docker exec krill-postgres`, here and in step 7):
   - **Pause the restored backup schedules.** Against an empty database, volume or bucket a
     scheduled run uploads an empty backup and, through its retention count, deletes the last
     populated one you need. The scheduler reads these flags at start:
     ```sh
     docker exec -i krill-postgres psql -v ON_ERROR_STOP=1 -U krill -d krill -c 'UPDATE backups SET enabled = false' \
       -c 'UPDATE volume_backups SET enabled = false' -c 'UPDATE bucket_backups SET enabled = false'
     ```
     Resume them from the Backups pages only after every restore in step 8 has finished and been
     checked. Alternatively copy the objects you will restore from to a prefix no schedule
     writes to.
   - **Remove the old swarm's workers.** The restored `cluster_nodes` rows describe workers of
     the old swarm. The Nodes page lists only nodes the **live** swarm reports, so a restored
     worker that has not joined the new swarm has no row there and no Remove button, yet its
     name still blocks adding a worker with the same name. Remove them:
     ```sh
     docker exec -i krill-postgres psql -U krill -d krill -c 'SELECT id, name, swarm_node_id FROM cluster_nodes'
     docker exec -i krill-postgres psql -U krill -d krill -c "DELETE FROM node_labels WHERE swarm_node_id IN (SELECT swarm_node_id FROM cluster_nodes WHERE swarm_node_id <> '')" \
       -c "DELETE FROM firewall_checks WHERE node LIKE 'node-%'" -c 'DELETE FROM cluster_nodes'
     ```
     Nothing has a foreign key to `cluster_nodes`; `node_labels` and `firewall_checks` only hold
     display names and last-check times for the old IDs.
6. `systemctl start krill`. The admin password is the old one (the seeding step never overwrites
   an existing user). Migrations bring an older snapshot forward. If you restored a KRL-005
   client, leave `KRILL_LINK_INGRESS_PREPARE_HOST` unset until the next step is complete.
   **On the new host only**, after fencing the old installation and withdrawing its relay
   reservation, check that `krill ingress status` reports `gateway=legacy` and `admission=closed`.
   Confirm that `/var/lib/krill/ingress/trial` is absent (including dangling symlinks). If any
   journal exists or status cannot verify the stock gateway, stop here; do not clear the marker
   or move the journal out of the way. Otherwise stop the stock Krill unit and reset only the
   restored `via_relay` marker for the exact known exclusive app domain, using its restored
   domain ID, app ID and hostname:

   ```sh
   docker exec -i krill-postgres psql -v ON_ERROR_STOP=1 -U krill -d krill \
     -v domain_id='<restored domain ID>' -v app_id='<restored app ID>' -v host='hook.example.test' <<'SQL'
   UPDATE domains AS d SET via_relay = false
   WHERE d.id = :'domain_id'::bigint AND d.application_id = :'app_id'::bigint
     AND d.host = :'host' AND d.via_relay
     AND NOT EXISTS (SELECT 1 FROM domains AS other WHERE other.host = d.host AND other.id <> d.id)
   RETURNING d.id, d.host;
   SQL
   ```

   Expect exactly the selected row. Restart and check the stock panel. Re-pair as needed and
   prepare, deploy and confirm ingress afresh after recovering the workload; this database
   cleanup alone does not restore relay admission, DNS or certificates.
7. **Bring the cluster back before redeploying anything**, because the restored state refers to
   the old swarm:
   - On the Nodes page, add each worker again by SSH (a worker still in another swarm must
     leave it first: `docker swarm leave --force`). Every worker comes back with a **new** Swarm
     node ID. A worker whose firewall Krill had locked down keeps its persisted ruleset, which
     allows only the OLD cluster's addresses and can block the new swarm. Before re-adding such
     a worker, run on it, as root, what Krill's own node removal does:
     ```sh
     systemctl stop krill-fw-revert.timer 2>/dev/null; nft delete table inet krill 2>/dev/null; rm -f /etc/krill/firewall.nft; systemctl disable krill-firewall.service
     ```
     Re-apply a lockdown afterwards from the Firewall page if you want one.
   - Apps pinned to nodes (placement `pin` or `global`) store the old node IDs, and a deploy
     rejects an ID that no longer exists. Open each such app's **Settings** tab, **Placement**
     (the **Advanced** tab in releases before the redesigned UI), choose its nodes again from
     the list and save (or switch it to "Any node").
   - A database instance stores the **hostname** of the node it was pinned to. If that node is
     back under the same name, nothing to do. If it is gone, the instance cannot start and the
     usual "change node" action cannot help, because it tries to copy the volume from the old node.
     The data on a lost node is not recoverable from this backup anyway, so point the instance at
     a node that exists (empty means the control-plane node), and it will start empty:
     `UPDATE db_instances SET node_hostname = '<hostname>' WHERE id = <id>;` in Krill's database
     (`docker exec -i krill-postgres psql -U krill -d krill`).
8. Recover the workloads:
   - Point DNS at the new IP address.
   - Redeploy the database instances.
   - For each logical database, recreate its user and database by hand: a redeployed instance
     starts empty and Krill does not re-create them. Take the name, user and password from the
     database's page and run this in the instance's container as its superuser
     (`docker exec -i <instance container> psql -U <superuser>`):
     ```sql
     CREATE USER "<user>" PASSWORD '<password>';
     CREATE DATABASE "<db>" OWNER "<user>";
     REVOKE CONNECT ON DATABASE "<db>" FROM PUBLIC;
     ```
   - Restore the app database backups, then the volume and bucket backups. A bucket is restored
     into a **new** bucket, and each restore must finish first (see
     [Buckets](guides/buckets.md#back-up-and-restore-a-bucket)). Then relink each app to the
     restored bucket, and change any bucket name, endpoint or key written literally in the app's
     environment, before you redeploy: an app redeployed with its old bucket links points at a
     bucket that is gone or empty.
   - Redeploy the apps.
   - Resume the backup schedules you paused in step 5 (the Pause/Resume toggle on each backup).
   - Re-check Settings → Panel domain and the Firewall page.

### B. Failed upgrade on the same host

Use this for a dirty migration or broken data after an update.

1. **Cancel the update's rollback machinery first.** For ten minutes after an update, a timer
   restarts Krill (and may swap the binary) if the new one has not confirmed its start; a
   restart in the middle of a restore could hold a connection that blocks the drop, or run
   migrations on the empty database before the import finishes:
   ```sh
   systemctl stop krill-update-revert.timer krill-update-restart.timer 2>/dev/null
   systemctl stop krill-update-revert.service krill-update-restart.service 2>/dev/null
   rm -f /run/krill-update-pending
   systemctl list-timers 'krill-update-*'    # must list nothing
   ```
2. `systemctl stop krill`.
3. Put the old binary back (`mv /usr/local/bin/krill.prev /usr/local/bin/krill`, or download the
   release you updated from).
4. Restore the **pre-update** snapshot whose name ends in `_<from>_to_<to>.sql.gz.age`, as in
   [Restoring the dump](#restoring-the-dump), including the checks.
5. `systemctl start krill`. `KRILL_SECRET_KEY` has not changed.

The workloads kept running, so nothing needs redeploying except what the failed release touched.

### Test a restore regularly

Restore into a throwaway container, check it, and remove it. Use the image of your server's own
Postgres major version (`postgres:<major>-alpine`; the bundled install runs 17). Verify the object
first (step 1 of [Restoring the dump](#restoring-the-dump)), then, in `bash`:

```sh
docker run -d --rm --name krill-restore-test -e POSTGRES_PASSWORD=x postgres:<major>-alpine
until docker exec krill-restore-test pg_isready -h 127.0.0.1 -U postgres >/dev/null 2>&1; do sleep 1; done
set -o pipefail
age -d -i krill-backup-key.txt <object> | gunzip | docker exec -i krill-restore-test psql -v ON_ERROR_STOP=1 --single-transaction -U postgres \
  && echo "restore OK"
docker exec krill-restore-test psql -U postgres -c 'SELECT version, dirty FROM schema_migrations' -c 'SELECT count(*) FROM applications'
docker rm -f krill-restore-test
```

The wait matters: the image first initializes the database with a temporary server that does not
listen on TCP, and a restore that reaches it is cut off when it stops.

This proves both the object and the private key.

## Uninstall

On an active fixed-ingress client, first complete `krill ingress return` with the installed
binary and verify legacy gateway ownership, closed relay admission and stock panel readiness.
Stop if return is unverified; removing the binary or journal is not a recovery procedure.
After successful return, retain `/var/lib/krill/ingress` as private recovery evidence or remove
it as part of decommissioning only after the recovery unit is disabled and removed. It may
contain private keys; do not copy it to a new host or publish it.

```sh
systemctl stop krill-update-revert.timer krill-update-restart.timer 2>/dev/null   # first: a timer could restart krill
systemctl disable --now krill
if [ -f /etc/systemd/system/krill-ingress-recovery.service ]; then
  systemctl disable --now krill-ingress-recovery.service &&
    rm -f /etc/systemd/system/krill-ingress-recovery.service || exit 1
fi
rm -f /etc/systemd/system/krill.service /usr/local/bin/krill /usr/local/bin/krill.prev
rm -f /etc/systemd/system/krill.service.d/10-krill-update.conf
rmdir /etc/systemd/system/krill.service.d 2>/dev/null
systemctl daemon-reload
rm -rf /etc/krill
docker rm -f krill-postgres && docker volume rm krill-pg-data   # destroys Krill's state
docker network rm krill-state                                   # after the container is gone
```

This leaves behind what Krill created in Docker: the services for your apps, database
instances and Traefik (`krill-traefik`), their volumes and the overlay networks, and — if the
observability agent was ever turned on — the `krill-alloy-node` service, its configs and
secrets (labelled `krill.observability=node-agent`) and the `krill-alloy-node-data` volume on
every node. Delete apps and databases from the UI and turn observability off before
uninstalling, or remove the rest with `docker service rm`, `docker volume rm` and
`docker network rm` afterwards:

```sh
docker service rm krill-alloy-node 2>/dev/null || true
docker config ls -q --filter label=krill.observability=node-agent | xargs -r docker config rm
docker secret ls -q --filter label=krill.observability=node-agent | xargs -r docker secret rm
docker volume rm krill-alloy-node-data 2>/dev/null || true   # on every node, once the agent's task is gone
```

## Run the container image instead

The control plane is also published as a multi-arch image, `ghcr.io/proshik/krill`, tagged
with the release version without the leading `v` (`0.1.1`), the minor version (`0.1`) and
`latest`. It is a static binary on a distroless base, about 13 MB compressed and
under 45 MB unpacked, and needs only a reachable Postgres and a Swarm-enabled Docker daemon:

```sh
docker run -d --name krill -p 8080:8080 \
  -e KRILL_DATABASE_URL='postgres://krill:krill@db-host:5432/krill?sslmode=disable' \
  -e KRILL_ADMIN_EMAIL=admin@example.com \
  -e KRILL_ADMIN_PASSWORD=change-me \
  -e KRILL_SECRET_KEY=<a long random string> \
  -v /var/run/docker.sock:/var/run/docker.sock \
  --group-add "$(stat -c %g /var/run/docker.sock)" \
  ghcr.io/proshik/krill:latest
```

- **Keep `KRILL_SECRET_KEY` the same across restarts.** Stored credentials are encrypted with
  it; a new key makes every one of them unreadable.
- The image runs as a non-root user, so it needs the Docker socket's group (`--group-add`).

This path is not what the installer does and gets less testing: the supported install is the
host binary.
