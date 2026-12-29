-- name: InsertMetricSample :exec
INSERT INTO metric_samples (node, component, cpu_pct, mem_bytes, mem_limit_bytes)
VALUES ($1, $2, $3, $4, $5);

-- name: MetricSamplesSince :many
SELECT node, component, ts, cpu_pct, mem_bytes, mem_limit_bytes
FROM metric_samples
WHERE ts >= $1
ORDER BY node, component, ts;

-- name: MetricSamplesSinceForComponents :many
SELECT node, component, ts, cpu_pct, mem_bytes, mem_limit_bytes
FROM metric_samples
WHERE ts >= $1 AND component = ANY(@components::text[])
ORDER BY node, component, ts;

-- name: LatestMetricSamples :many
SELECT DISTINCT ON (node, component) node, component, ts, cpu_pct, mem_bytes, mem_limit_bytes
FROM metric_samples
WHERE ts >= $1
ORDER BY node, component, ts DESC;

-- name: MonitoringInventory :one
-- Use the sampler's database clock and only the keys needed for classification.
SELECT now()::timestamptz AS as_of,
       ARRAY(SELECT name FROM cluster_nodes)::text[] AS workers,
       ARRAY(SELECT id FROM applications)::bigint[] AS app_ids,
       ARRAY(SELECT app_name FROM db_instances)::text[] AS db_keys;

-- name: MonitoringLatest :many
SELECT DISTINCT ON (node, component) node, component, ts, cpu_pct, mem_bytes
FROM metric_samples
WHERE ts >= @fresh_since AND ts < @as_of
ORDER BY node, component, ts DESC, id DESC
LIMIT @row_limit;

-- name: MonitoringBuckets :many
-- Average each component before summing: their sample counts may differ.
SELECT node, component,
       floor(extract(epoch FROM (ts - sqlc.arg(start_at)::timestamptz)) * sqlc.arg(buckets)::int
             / extract(epoch FROM (sqlc.arg(as_of)::timestamptz - sqlc.arg(start_at)::timestamptz)))::int AS bucket,
       max(ts)::timestamptz AS last_sample_at,
       avg(cpu_pct)::float8 AS cpu_pct, avg(mem_bytes)::float8 AS mem_bytes
FROM metric_samples
WHERE ts >= sqlc.arg(start_at) AND ts < sqlc.arg(as_of)
GROUP BY node, component, bucket
ORDER BY node, component, bucket
LIMIT sqlc.arg(row_limit);

-- name: PruneMetricSamples :exec
DELETE FROM metric_samples WHERE ts < $1;

-- name: UpsertNodeCapacity :exec
INSERT INTO node_capacity (node, ncpu, mem_total_bytes, sampled_at)
VALUES ($1, $2, $3, now())
ON CONFLICT (node) DO UPDATE
  SET ncpu = EXCLUDED.ncpu, mem_total_bytes = EXCLUDED.mem_total_bytes, sampled_at = now();

-- name: ListNodeCapacity :many
SELECT node, ncpu, mem_total_bytes, sampled_at FROM node_capacity;

-- name: PruneNodeCapacity :exec
DELETE FROM node_capacity WHERE sampled_at < $1;

-- name: PruneNodeCapacityExcept :exec
DELETE FROM node_capacity WHERE node <> ALL($1::text[]);

-- name: UpsertNodeDisk :exec
INSERT INTO node_disks (node, mount, filesystem, total_bytes, used_bytes, avail_bytes, sampled_at)
VALUES ($1, $2, $3, $4, $5, $6, now())
ON CONFLICT (node, mount) DO UPDATE
  SET filesystem = EXCLUDED.filesystem, total_bytes = EXCLUDED.total_bytes,
      used_bytes = EXCLUDED.used_bytes, avail_bytes = EXCLUDED.avail_bytes, sampled_at = now();

-- name: ListNodeDisks :many
SELECT node, mount, filesystem, total_bytes, used_bytes, avail_bytes, sampled_at
FROM node_disks ORDER BY node, mount;

-- name: PruneNodeDisksExcept :exec
-- Drops disks of nodes no longer in the cluster.
DELETE FROM node_disks WHERE node <> ALL($1::text[]);

-- name: PruneNodeDiskMounts :exec
-- Drops a node's mounts that its latest snapshot no longer reports.
DELETE FROM node_disks WHERE node = $1 AND mount <> ALL(sqlc.arg(mounts)::text[]);

-- name: PruneNodeDisks :exec
DELETE FROM node_disks WHERE sampled_at < $1;
