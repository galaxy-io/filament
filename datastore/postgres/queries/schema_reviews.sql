-- name: HourlySchemaChecks :many
SELECT p.tenant_id, p.id, v.id AS version_id
FROM pipelines p JOIN pipeline_versions v ON p.tenant_id = v.tenant_id AND p.current_version_id = v.id
WHERE NOT p.is_deleted AND EXISTS (
  SELECT 1 FROM jsonb_array_elements(v.graph->'edges') e WHERE e->>'hourlySchemaCheck' = 'true' OR e->>'hourly_schema_check' = 'true'
);

-- name: SchemaRunScope :one
SELECT p.id AS pipeline_id, v.id AS version_id, v.version,
  coalesce(r.request->>'CheckpointRoute', '')::text AS route,
  coalesce(r.request->>'SourceConnectionID', '')::text AS source_id,
  coalesce(r.request->>'SinkConnectionID', '')::text AS sink_id
FROM runs r JOIN pipelines p ON r.tenant_id = p.tenant_id AND r.pipeline_id = p.id
JOIN pipeline_versions v ON v.tenant_id = p.tenant_id AND v.id = p.current_version_id
WHERE r.tenant_id = @tenant_id AND r.id = @run_id AND r.pipeline_version_id = p.current_version_id AND NOT p.is_deleted FOR UPDATE OF p;

-- name: LockSchemaVersion :one
SELECT v.id, v.version, v.graph FROM pipelines p JOIN pipeline_versions v ON v.id = p.current_version_id AND v.tenant_id = p.tenant_id
WHERE p.tenant_id = @tenant_id AND p.id = @pipeline_id AND NOT p.is_deleted FOR UPDATE OF p;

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
AND (sqlc.arg(pending_only)::boolean = false OR fingerprint <> '')
ORDER BY resource_name, route;
