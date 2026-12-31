# Backups

Krill backs up **Postgres databases** and **app volumes** to S3-compatible storage — AWS S3,
MinIO, or any other service that speaks the S3 API. Both use the same form and the same
scheduling.

Buckets on an S3 server have their own snapshots: see [Buckets](buckets.md#back-up-and-restore-a-bucket).

Not covered: Redis, Valkey, DragonFly and MinIO instances as a whole, and **Krill's own state database**. Back
that one up yourself, or install Krill against a managed Postgres — see
[Installing Krill](../install.md#use-a-managed--external-postgres).

## 1. Add storage

Open **Settings → Storage** and add a bucket: a name, the endpoint (blank for AWS, a URL for
MinIO and others), bucket, region, and access keys. The backup form also offers this inline
when the organization has no storage yet.

Organization admins and owners can add storage. Protect the panel with HTTPS or a trusted
local tunnel before entering credentials. A new pair is stored only when `KRILL_SECRET_KEY`
is configured and encryption succeeds. For a private address (such as MinIO on your LAN),
`KRILL_ALLOW_PRIVATE_EGRESS=true` is required. S3 requests do not follow redirects; enter
the actual endpoint and region. The bucket check (`HeadBucket`) does not verify object
upload, download or deletion permissions, or the ability to restore a backup. Removing
an unused destination removes only its configuration, never its stored objects. Even a
paused schedule prevents removal.

## 2. Create a backup

On a database's or bucket's page open **Backups**; for a volume, open the app's **Settings** tab, **Volumes**, and the volume's **Backups**. Add one there:

- **Storage** — where the files go.
- **Schedule** — On-demand, Hourly, Daily, Weekly, Monthly, or Custom. A custom cron
  expression and an S3 key prefix are under **Advanced**.
- **Keep last N backups** — after a successful write, including a manual run, Krill
  attempts to prune older verified copies owned by the schedule. Automatic cleanup
  requires versioned S3 storage and permission to delete specific object versions.
  Legacy schedules still write backups but do not automatically prune them.

## 3. Run and restore

- Backups run on their schedule, or at any time with **Backup now**. **Pause** stops the
  schedule without deleting anything.
- A database backup is `pg_dump --clean --if-exists`, run inside the database's container and
  streamed gzipped to `s3://<bucket>/<prefix>/.krill-<operation-id>/<instance>/<database>/<timestamp>.sql.gz`
  for new schedules. Krill generates the `.krill-<operation-id>` segment when it previews the
  schedule. Legacy copies stay at `s3://<bucket>/<prefix>/<instance>/<database>/<timestamp>.sql.gz`.
  If the prefix is empty, omit `<prefix>/` in either path. A volume backup is a tar archive
  of the volume made by a short-lived sidecar container.
- **Restore** (databases and volumes) streams a file back through `psql`, or unpacks it into
  the volume. It **replaces** the current contents — files created after the backup are
  removed — so it asks for confirmation, naming the archive by its time and file name, and it
  stops the app before restoring a volume. The database must be running.
- **Download** (databases and volumes) streams a backup file through Krill.
- A **bucket** snapshot is neither downloaded nor restored over the bucket: it is restored into
  a new bucket, checked against its manifest, and the apps are then switched to the new bucket
  by changing their links — see [Buckets](buckets.md#back-up-and-restore-a-bucket).

## Review a schedule

The panel first shows the exact effective storage area and retention; confirm to
save, pause, resume or remove only that schedule. Manual-only (`off`) is separate
from pause. Manual backups still apply retention after a successful write; read
the retention count before starting, even when the schedule is paused. New
schedules use a non-reusable scope. Use isolated, versioned storage with the
needed read/write and version deletion permissions. Krill leaves legacy copies
in place and does not prune a scope it cannot verify. If the scheduler reports
an unconfirmed change, the settings were saved: reload the page, not the write.
