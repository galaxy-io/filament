-- name: UpsertResource :execrows
INSERT INTO run_resource_states (run_id, resource_name, tenant_id, status, records, bytes, error, conformance, updated_at)
VALUES (@run_id, @resource_name, @tenant_id, @status, @records, @bytes, nullif(@error::text, ''), nullif(@conformance::text, '')::jsonb, now())
ON CONFLICT (run_id, resource_name) DO UPDATE SET
    status = EXCLUDED.status,
    records = CASE WHEN @preserve_progress::boolean THEN run_resource_states.records ELSE EXCLUDED.records END,
    bytes = CASE WHEN @preserve_progress::boolean THEN run_resource_states.bytes ELSE EXCLUDED.bytes END,
    error = EXCLUDED.error,
    conformance = CASE WHEN @preserve_progress::boolean THEN run_resource_states.conformance ELSE EXCLUDED.conformance END,
    updated_at = now()
WHERE run_resource_states.tenant_id = EXCLUDED.tenant_id;

-- name: ListResources :many
SELECT run_id, resource_name, tenant_id, status, records, bytes, coalesce(error, '')::text AS error, coalesce(conformance::text, '')::text AS conformance
FROM run_resource_states WHERE tenant_id = @tenant_id AND run_id = @run_id ORDER BY resource_name;

-- name: ResetRunResources :exec
UPDATE run_resource_states SET
    status = @status,
    records = CASE WHEN @preserve_progress::boolean THEN records ELSE 0 END,
    bytes = CASE WHEN @preserve_progress::boolean THEN bytes ELSE 0 END,
    error = NULL,
    conformance = CASE WHEN @preserve_progress::boolean THEN conformance ELSE NULL END,
    updated_at = now()
WHERE tenant_id = @tenant_id AND run_id = @run_id;

-- name: AddResourceProgress :exec
INSERT INTO run_resource_states (run_id, resource_name, tenant_id, status, records, bytes, updated_at)
VALUES (@run_id, @resource_name, @tenant_id, @status, @records, @bytes, now())
ON CONFLICT (run_id, resource_name) DO UPDATE SET
    records = run_resource_states.records + EXCLUDED.records,
    bytes = run_resource_states.bytes + EXCLUDED.bytes,
    updated_at = now()
WHERE run_resource_states.tenant_id = EXCLUDED.tenant_id;
