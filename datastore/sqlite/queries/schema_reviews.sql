-- name: HourlySchemaChecks :many
SELECT p.tenant_id, p.id, v.id AS version_id
FROM pipelines p JOIN pipeline_versions v ON p.tenant_id = v.tenant_id AND p.current_version_id = v.id
WHERE p.is_deleted = 0 AND EXISTS (
  SELECT 1 FROM json_each(v.graph, '$.edges') e WHERE json_extract(e.value, '$.hourlySchemaCheck') = 1 OR json_extract(e.value, '$.hourly_schema_check') = 1
);

-- name: SchemaRunScope :one
SELECT p.id AS pipeline_id, v.id AS version_id, v.version,
  CAST(coalesce(json_extract(r.request, '$.CheckpointRoute'), '') AS TEXT) AS route,
  CAST(coalesce(json_extract(r.request, '$.SourceConnectionID'), '') AS TEXT) AS source_id,
  CAST(coalesce(json_extract(r.request, '$.SinkConnectionID'), '') AS TEXT) AS sink_id
FROM runs r JOIN pipelines p ON r.tenant_id = p.tenant_id AND r.pipeline_id = p.id
JOIN pipeline_versions v ON v.tenant_id = p.tenant_id AND v.id = p.current_version_id
WHERE r.tenant_id = @tenant_id AND r.id = @run_id AND r.pipeline_version_id = p.current_version_id AND p.is_deleted = 0;

-- name: LockSchemaVersion :one
SELECT v.id, v.version, v.graph FROM pipelines p JOIN pipeline_versions v ON v.id = p.current_version_id AND v.tenant_id = p.tenant_id
WHERE p.tenant_id = @tenant_id AND p.id = @pipeline_id AND p.is_deleted = 0;

-- name: GetSchemaObservation :one
SELECT event_seq, opened_seq, fingerprint, lifecycle, snapshot, observation_id, is_check FROM schema_reviews WHERE tenant_id = @tenant_id AND pipeline_id = @pipeline_id AND route = @route AND source_id = @source_id AND sink_id = @sink_id AND resource_name = @resource_name;

-- name: SaveSchemaObservation :exec
INSERT INTO schema_reviews (tenant_id, pipeline_id, route, source_id, sink_id, resource_name, observation_id, is_check, event_seq, opened_seq, fingerprint, snapshot, lifecycle)
VALUES (@tenant_id, @pipeline_id, @route, @source_id, @sink_id, @resource_name, @observation_id, @is_check, @event_seq, @opened_seq, @fingerprint, @snapshot, @lifecycle)
ON CONFLICT (tenant_id, pipeline_id, route, source_id, sink_id, resource_name) DO UPDATE SET
  observation_id = excluded.observation_id,
  is_check = excluded.is_check,
  event_seq = excluded.event_seq,
  opened_seq = excluded.opened_seq,
  fingerprint = excluded.fingerprint,
  snapshot = excluded.snapshot,
  lifecycle = excluded.lifecycle;

-- name: RecordSchemaTransition :exec
INSERT INTO schema_proposal_events (tenant_id, pipeline_id, transition_data) VALUES (@tenant_id, @pipeline_id, @transition_data);

-- name: ListSchemaTransitions :many
SELECT transition_data FROM schema_proposal_events WHERE tenant_id = @tenant_id AND pipeline_id = @pipeline_id ORDER BY id DESC LIMIT 500;

-- name: PipelineSchemaReviews :many
SELECT route, source_id, sink_id, resource_name, observation_id, is_check, snapshot, lifecycle, event_seq, opened_seq, fingerprint
FROM schema_reviews WHERE tenant_id = @tenant_id AND pipeline_id = @pipeline_id
AND (sqlc.arg(pending_only) = 0 OR fingerprint <> '')
ORDER BY resource_name, route;
