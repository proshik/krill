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
- **Keep last N backups** — older files are deleted after each run.

## 3. Run and restore

- Backups run on their schedule, or at any time with **Backup now**. **Pause** stops the
  schedule without deleting anything.
- A database backup is `pg_dump --clean --if-exists`, run inside the database's container and
  streamed gzipped to `s3://<bucket>/<prefix>/<instance>/<database>/<timestamp>.sql.gz`. A
  volume backup is a tar archive of the volume made by a short-lived sidecar container.
- **Restore** (databases and volumes) streams a file back through `psql`, or unpacks it into
  the volume. It **replaces** the current contents — files created after the backup are
  removed — so it asks for confirmation, naming the archive by its time and file name, and it
  stops the app before restoring a volume. The database must be running.
- **Download** (databases and volumes) streams a backup file through Krill.
- A **bucket** snapshot is neither downloaded nor restored over the bucket: it is restored into
  a new bucket, checked against its manifest, and the apps are then switched to the new bucket
  by changing their links — see [Buckets](buckets.md#back-up-and-restore-a-bucket).
