-- name: LockPipelineForReplicationStream :one
SELECT id
FROM pipelines
WHERE id = @pipeline_id
  AND tenant_id = @tenant_id
  AND deleted_at IS NULL
FOR UPDATE;

-- name: GetActiveReplicationStream :one
SELECT *
FROM replication_streams
WHERE pipeline_id = @pipeline_id
  AND tenant_id = @tenant_id
  AND route_key = @route_key
  AND status = 0;

-- name: UpgradeStreamFingerprint :exec
UPDATE replication_streams SET continuity_fingerprint = @fingerprint
WHERE tenant_id = @tenant_id AND id = @stream_id AND status = 0;

-- name: GetReplicationStream :one
SELECT *
FROM replication_streams
WHERE id = @replication_stream_id;

-- name: ListRetiredReplicationStreamsForRoute :many
-- A retired stream that a run reaped without proof still holds is left until
-- that run reports, since its worker may still be reading the consumer.
SELECT *
FROM replication_streams s
WHERE s.pipeline_id = @pipeline_id
  AND s.route_key = @route_key
  AND s.status = 1
  AND NOT (s.consumer_config @> '{"_filament_cleanup_complete": true}'::jsonb)
  AND NOT EXISTS (
    SELECT 1 FROM runs r
    WHERE r.pipeline_id = s.pipeline_id AND r.tenant_id = s.tenant_id
      AND coalesce(nullif(r.request->'ReplicationStream'->>'ID', ''), r.request->>'ReplicationStreamID') = s.id::text
      AND r.reaped_unproven
  )
ORDER BY s.generation;

-- name: MarkReplicationStreamCleaned :exec
UPDATE replication_streams
SET consumer_config = consumer_config || '{"_filament_cleanup_complete": true}'::jsonb,
    updated_at = now()
WHERE id = @replication_stream_id
  AND status = 1;

-- name: NextReplicationStreamGeneration :one
SELECT (COALESCE(MAX(generation), 0) + 1)::bigint
FROM replication_streams
WHERE pipeline_id = @pipeline_id
  AND route_key = @route_key;

-- name: RetireReplicationStream :exec
UPDATE replication_streams
SET status = 1, retired_at = now(), error = NULL, updated_at = now()
WHERE id = @replication_stream_id
  AND status = 0;

-- name: CreateReplicationStream :one
INSERT INTO replication_streams (
  id, tenant_id, pipeline_id, route_key, generation,
  source_connection_id, sink_connection_id,
  consumer_name, consumer_config, continuity_fingerprint,
  status, created_from_pipeline_version_id
) VALUES (
  @replication_stream_id, @tenant_id, @pipeline_id, @route_key, @generation,
  @source_connection_id, @sink_connection_id,
  @consumer_name, @consumer_config, @continuity_fingerprint,
  0, @created_from_pipeline_version_id
)
RETURNING *;

-- name: LockReplicationStream :one
SELECT id
FROM replication_streams
WHERE id = @replication_stream_id
  AND tenant_id = @tenant_id
  AND status = 0
FOR UPDATE;

-- name: BumpReplicationStreamMembershipRevision :exec
UPDATE replication_streams
SET membership_revision = membership_revision + 1
WHERE id = @replication_stream_id
  AND tenant_id = @tenant_id;

-- name: UpsertReplicationStreamResource :exec
INSERT INTO replication_stream_resources (
  replication_stream_id, tenant_id, resource_name, status,
  bootstrap_mode, bootstrap_config
) VALUES (
  @replication_stream_id, @tenant_id, @resource_name, 0,
  @bootstrap_mode, @bootstrap_config
)
ON CONFLICT (replication_stream_id, resource_name) DO UPDATE
SET status = CASE
      WHEN replication_stream_resources.status = 3 THEN 0
      ELSE replication_stream_resources.status
    END,
    bootstrap_mode = EXCLUDED.bootstrap_mode,
    bootstrap_config = EXCLUDED.bootstrap_config,
    bootstrap_run_id = CASE
      WHEN replication_stream_resources.status = 3 THEN NULL
      ELSE replication_stream_resources.bootstrap_run_id
    END,
    bootstrap_started_at = CASE
      WHEN replication_stream_resources.status = 3 THEN NULL
      ELSE replication_stream_resources.bootstrap_started_at
    END,
    retired_at = CASE
      WHEN replication_stream_resources.status = 3 THEN NULL
      ELSE replication_stream_resources.retired_at
    END,
    activated_at = CASE
      WHEN replication_stream_resources.status = 3 THEN NULL
      ELSE replication_stream_resources.activated_at
    END,
    error = CASE
      WHEN replication_stream_resources.status = 3 THEN NULL
      ELSE replication_stream_resources.error
    END,
    updated_at = now();

-- name: RetireReplicationStreamResources :exec
UPDATE replication_stream_resources
SET status = 3, retired_at = now(), updated_at = now()
WHERE replication_stream_id = @replication_stream_id
  AND status <> 3
  AND NOT (resource_name = ANY(@resource_names::text[]));

-- name: ListReplicationStreamResources :many
SELECT *
FROM replication_stream_resources
WHERE replication_stream_id = @replication_stream_id
ORDER BY resource_name;

-- name: LockPipelineForReplicationStreamRelease :one
-- The same row lock run admission takes, including deleted pipelines.
SELECT id
FROM pipelines
WHERE id = @pipeline_id
  AND tenant_id = @tenant_id
FOR UPDATE;

-- name: ReplicationStreamAbandoned :one
-- A bounded stream that has had time to save a position, never did, and that
-- no run holds, so nothing will read the log its consumer retains. A run the
-- reaper failed without proof that its worker stopped still holds it.
SELECT EXISTS (
  SELECT 1 FROM replication_streams s
  WHERE s.id = @replication_stream_id
    AND s.current_run_id IS NULL
    AND s.created_at < now() - sqlc.arg(age_us)::bigint * interval '1 microsecond'
    AND NOT EXISTS (
      SELECT 1
      FROM replication_stream_resources m
      JOIN pipeline_resource_checkpoints k ON k.replication_stream_resource_id = m.id
      WHERE m.replication_stream_id = s.id AND m.status = 2
    )
    AND NOT EXISTS (
      SELECT 1 FROM runs r
      WHERE r.pipeline_id = s.pipeline_id AND r.tenant_id = s.tenant_id
        AND coalesce(nullif(r.request->'ReplicationStream'->>'ID', ''), r.request->>'ReplicationStreamID') = s.id::text
        AND (r.status IN (0, 1, 5, 6) OR r.reaped_unproven)
    )
);

-- name: ListReleasableReplicationStreams :many
-- Active bounded streams that no run can continue from: the pipeline or the
-- source connection is deleted, or no table has a saved position. With
-- source_connection_id set, every idle stream on that connection is
-- releasable, since the connection is going away. A stream with a run that may
-- still execute, or one that ran within the quiet period, is never listed. A
-- paused or partial run holds its stream only while it can still be resumed,
-- and so does a run the reaper failed without proof that its worker stopped.
SELECT s.id, s.tenant_id, s.pipeline_id
FROM replication_streams s
JOIN pipelines p ON p.id = s.pipeline_id AND p.tenant_id = s.tenant_id
JOIN connections c ON c.id = s.source_connection_id AND c.tenant_id = s.tenant_id
WHERE s.status = 0
  AND s.current_run_id IS NULL
  AND (sqlc.narg(replication_stream_id)::uuid IS NULL OR s.id = sqlc.narg(replication_stream_id))
  AND CASE
    WHEN sqlc.narg(source_connection_id)::uuid IS NOT NULL THEN
      s.tenant_id = sqlc.narg(tenant_id)::uuid AND s.source_connection_id = sqlc.narg(source_connection_id)
    ELSE p.is_deleted OR c.is_deleted OR NOT EXISTS (
      SELECT 1
      FROM replication_stream_resources m
      JOIN pipeline_resource_checkpoints k ON k.replication_stream_resource_id = m.id
      WHERE m.replication_stream_id = s.id AND m.status = 2
    )
  END
  AND NOT EXISTS (
    SELECT 1 FROM runs r
    WHERE r.pipeline_id = s.pipeline_id AND r.tenant_id = s.tenant_id
      AND coalesce(nullif(r.request->'ReplicationStream'->>'ID', ''), r.request->>'ReplicationStreamID') = s.id::text
      AND (r.status IN (0, 1)
        OR ((r.status IN (5, 6) OR r.reaped_unproven) AND NOT (p.is_deleted OR c.is_deleted OR sqlc.narg(source_connection_id)::uuid IS NOT NULL))
        OR r.updated_at > now() - sqlc.arg(quiet_us)::bigint * interval '1 microsecond')
  )
ORDER BY s.id;

-- name: ListUnreleasedReplicationStreams :many
-- Retired streams whose consumer is still on the source. One that a run or a
-- live attempt may still be reading is left out. A retired stream cannot be
-- bound again, so a paused or partial run does not hold it. A run reaped
-- without proof that its worker stopped does, until its pipeline or source
-- connection is deleted, or the connection is being deleted.
SELECT *
FROM replication_streams s
WHERE s.status = 1
  AND NOT (s.consumer_config @> '{"_filament_cleanup_complete": true}'::jsonb)
  AND (sqlc.narg(source_connection_id)::uuid IS NULL
       OR (s.tenant_id = sqlc.narg(tenant_id)::uuid AND s.source_connection_id = sqlc.narg(source_connection_id)))
  AND NOT EXISTS (
    SELECT 1 FROM runs r
    WHERE r.pipeline_id = s.pipeline_id AND r.tenant_id = s.tenant_id
      AND coalesce(nullif(r.request->'ReplicationStream'->>'ID', ''), r.request->>'ReplicationStreamID') = s.id::text
      AND (r.status IN (0, 1)
        OR (r.reaped_unproven
          AND sqlc.narg(source_connection_id)::uuid IS NULL
          AND NOT EXISTS (SELECT 1 FROM pipelines p WHERE p.id = s.pipeline_id AND p.tenant_id = s.tenant_id AND p.is_deleted)
          AND NOT EXISTS (SELECT 1 FROM connections c WHERE c.id = s.source_connection_id AND c.tenant_id = s.tenant_id AND c.is_deleted)))
  )
  AND NOT EXISTS (
    SELECT 1 FROM stream_attempts a
    WHERE a.stream_id = s.id AND (a.ended_at IS NULL OR a.termination = 'unproven')
  )
ORDER BY s.retired_at, s.id;

-- name: ListConnectionReplicationStreams :many
-- Every stream on a source connection whose consumer is not released, in any
-- state.
SELECT *
FROM replication_streams
WHERE tenant_id = @tenant_id
  AND source_connection_id = @source_connection_id
  AND NOT (consumer_config @> '{"_filament_cleanup_complete": true}'::jsonb)
ORDER BY pipeline_id, route_key, generation;
