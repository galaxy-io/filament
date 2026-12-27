-- name: RecordSchemaHistory :exec
INSERT INTO run_schema_history (tenant_id, run_id, resource_name, event_seq, snapshot)
SELECT r.tenant_id, r.id, @resource_name, @event_seq, @snapshot FROM runs AS r
WHERE r.tenant_id = @tenant_id AND r.id = @run_id
ON CONFLICT (tenant_id, run_id, event_seq) DO NOTHING;

-- name: RunSchemaHistory :many
SELECT snapshot FROM run_schema_history
WHERE tenant_id = @tenant_id AND run_id = @run_id
ORDER BY event_seq;

-- name: PreviousSchemaHistory :many
SELECT h.snapshot FROM run_schema_history h
JOIN runs current_run ON current_run.id = @run_id AND current_run.tenant_id = @tenant_id
WHERE h.tenant_id = current_run.tenant_id AND h.run_id = (
    SELECT prior.id FROM runs prior
    WHERE prior.tenant_id = current_run.tenant_id AND prior.pipeline_id = current_run.pipeline_id
      AND (prior.created_at, prior.rowid) < (current_run.created_at, current_run.rowid)
      AND json_extract(prior.request, '$.CheckpointRoute') = json_extract(current_run.request, '$.CheckpointRoute')
      AND json_extract(prior.request, '$.SourceConnectionID') = json_extract(current_run.request, '$.SourceConnectionID')
      AND json_extract(prior.request, '$.SinkConnectionID') = json_extract(current_run.request, '$.SinkConnectionID')
      AND EXISTS (SELECT 1 FROM run_schema_history seen WHERE seen.tenant_id = prior.tenant_id AND seen.run_id = prior.id)
    ORDER BY prior.created_at DESC, prior.rowid DESC LIMIT 1
)
ORDER BY h.event_seq;
