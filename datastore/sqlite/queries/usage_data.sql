-- name: CreateUsageInstall :exec
INSERT INTO usage_data (install_id, created_at)
SELECT CAST(@install_id AS TEXT), CAST(@created_at AS INTEGER)
WHERE NOT EXISTS (SELECT 1 FROM usage_data);

-- name: LoadUsageInstall :one
SELECT install_id, created_at
FROM usage_data
ORDER BY created_at, install_id
LIMIT 1;

-- name: CountUsageTotals :one
SELECT
  (SELECT count(*) FROM tenants) AS tenants,
  (SELECT count(*) FROM users) AS members,
  (SELECT count(*) FROM webhook_endpoints WHERE enabled = 1) AS webhook_endpoints,
  (SELECT count(*) FROM pipelines
    WHERE created_at >= CAST(@day_start AS INTEGER) AND created_at < CAST(@day_end AS INTEGER)) AS pipelines_created,
  (SELECT count(*) FROM connections
    WHERE created_at >= CAST(@day_start AS INTEGER) AND created_at < CAST(@day_end AS INTEGER)) AS connections_created,
  (SELECT CAST(coalesce(sum(records), 0) AS INTEGER) FROM runs
    WHERE ended_at >= CAST(@day_start AS INTEGER) AND ended_at < CAST(@day_end AS INTEGER)) AS records,
  (SELECT CAST(coalesce(sum(bytes), 0) AS INTEGER) FROM runs
    WHERE ended_at >= CAST(@day_start AS INTEGER) AND ended_at < CAST(@day_end AS INTEGER)) AS bytes;

-- name: ListUsageConnections :many
SELECT id, kind, connector, is_deleted
FROM connections;

-- name: ListUsagePipelines :many
SELECT
  p.execution_mode,
  CAST(EXISTS (SELECT 1 FROM schedules s WHERE s.pipeline_id = p.id AND s.enabled = 1) AS INTEGER) AS scheduled,
  CAST(coalesce(v.graph, '{}') AS TEXT) AS graph
FROM pipelines p
LEFT JOIN pipeline_versions v ON v.id = p.current_version_id
WHERE p.is_deleted = 0;

-- name: CountUsageNotifiers :many
SELECT notification_type, count(*) AS notifiers
FROM notifier
WHERE is_deleted = 0 AND is_enabled = 1
GROUP BY notification_type;

-- name: CountUsageRuns :many
SELECT
  r.status,
  CAST(r.schedule_id IS NOT NULL AS INTEGER) AS scheduled,
  CAST(coalesce(v.graph, '{}') AS TEXT) AS graph,
  count(*) AS runs
FROM runs r
LEFT JOIN pipeline_versions v ON v.id = r.pipeline_version_id
WHERE r.ended_at >= CAST(@day_start AS INTEGER) AND r.ended_at < CAST(@day_end AS INTEGER)
GROUP BY r.status, scheduled, v.id;
