-- name: CreateUsageInstall :exec
INSERT INTO usage_data (install_id)
SELECT @install_id::text
WHERE NOT EXISTS (SELECT 1 FROM usage_data);

-- name: LoadUsageInstall :one
SELECT install_id, created_at
FROM usage_data
ORDER BY created_at, install_id
LIMIT 1;

-- name: CountUsageTotals :one
SELECT
  (SELECT count(*) FROM tenants)::bigint AS tenants,
  (SELECT count(*) FROM users)::bigint AS members,
  (SELECT count(*) FROM webhook_endpoints WHERE enabled)::bigint AS webhook_endpoints,
  (SELECT count(*) FROM pipelines
    WHERE created_at >= @day_start::timestamptz AND created_at < @day_end::timestamptz)::bigint AS pipelines_created,
  (SELECT count(*) FROM connections
    WHERE created_at >= @day_start::timestamptz AND created_at < @day_end::timestamptz)::bigint AS connections_created,
  (SELECT coalesce(sum(records), 0) FROM runs
    WHERE ended_at >= @day_start::timestamptz AND ended_at < @day_end::timestamptz)::bigint AS records,
  (SELECT coalesce(sum(bytes), 0) FROM runs
    WHERE ended_at >= @day_start::timestamptz AND ended_at < @day_end::timestamptz)::bigint AS bytes;

-- name: ListUsageConnections :many
SELECT id, kind::text AS kind, connector, is_deleted
FROM connections;

-- name: ListUsagePipelines :many
SELECT
  p.execution_mode,
  EXISTS (SELECT 1 FROM schedules s WHERE s.pipeline_id = p.id AND s.enabled)::boolean AS scheduled,
  coalesce(v.graph, '{}'::jsonb)::jsonb AS graph
FROM pipelines p
LEFT JOIN pipeline_versions v ON v.id = p.current_version_id
WHERE NOT p.is_deleted;

-- name: CountUsageNotifiers :many
SELECT notification_type::text AS notification_type, count(*)::bigint AS notifiers
FROM notifier
WHERE NOT is_deleted AND is_enabled
GROUP BY notification_type;

-- name: CountUsageRuns :many
SELECT
  r.status,
  (r.schedule_id IS NOT NULL)::boolean AS scheduled,
  coalesce(v.graph, '{}'::jsonb)::jsonb AS graph,
  count(*)::bigint AS runs
FROM runs r
LEFT JOIN pipeline_versions v ON v.id = r.pipeline_version_id
WHERE r.ended_at >= @day_start::timestamptz AND r.ended_at < @day_end::timestamptz
GROUP BY r.status, (r.schedule_id IS NOT NULL), v.id;
