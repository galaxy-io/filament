-- name: SaveRun :execrows
INSERT INTO runs (id, tenant_id, pipeline_id, pipeline_version_id, schedule_id, status, request, records, bytes, scheduled_at, requested_at, started_at, ended_at, error, cpu_seconds, memory_peak_bytes, refused_outcome_seq, updated_at)
VALUES (@run_id, @tenant_id, nullif(@pipeline_id::text, '')::uuid, nullif(@pipeline_version_id::text, '')::uuid, nullif(@schedule_id::text, '')::uuid, @status, @request, @records, @bytes, @scheduled_at, @requested_at, @started_at, @ended_at, nullif(@error::text, ''), @cpu_seconds, @memory_peak_bytes, @refused_outcome_seq, now())
ON CONFLICT (id) DO UPDATE SET
    pipeline_id = EXCLUDED.pipeline_id,
    pipeline_version_id = EXCLUDED.pipeline_version_id,
    schedule_id = EXCLUDED.schedule_id,
    status = EXCLUDED.status,
    request = EXCLUDED.request,
    -- Certified continuous totals belong exclusively to CommitEpoch.
    records = CASE WHEN runs.last_committed_at IS NOT NULL OR runs.request #>> '{Options,Execution}' = 'continuous' THEN runs.records ELSE EXCLUDED.records END,
    bytes = CASE WHEN runs.last_committed_at IS NOT NULL OR runs.request #>> '{Options,Execution}' = 'continuous' THEN runs.bytes ELSE EXCLUDED.bytes END,
    -- Lifecycle stamps are first-write-wins. Each is owned by exactly one
    -- module, so a save from any other must not roll it back — that makes the
    -- ordering guarantee a property of the store rather than of every caller
    -- remembering to check. created_at is absent by design: it is birth.
    scheduled_at = coalesce(runs.scheduled_at, EXCLUDED.scheduled_at),
    requested_at = coalesce(runs.requested_at, EXCLUDED.requested_at),
    started_at = coalesce(runs.started_at, EXCLUDED.started_at),
    ended_at = coalesce(runs.ended_at, EXCLUDED.ended_at),
    error = EXCLUDED.error,
    cpu_seconds = EXCLUDED.cpu_seconds,
    memory_peak_bytes = EXCLUDED.memory_peak_bytes,
    refused_outcome_seq = EXCLUDED.refused_outcome_seq,
    updated_at = now()
WHERE runs.tenant_id = EXCLUDED.tenant_id;

-- CreateRun inserts a run or promotes a pre-created scheduled row. The update
-- arm only fires while the existing row is still at @from_status, so a racing
-- intake cannot roll a live run back; 0 rows reports the conflict.
-- name: CreateRun :execrows
INSERT INTO runs (id, tenant_id, pipeline_id, pipeline_version_id, schedule_id, status, request, records, bytes, scheduled_at, requested_at, started_at, ended_at, error, cpu_seconds, memory_peak_bytes, updated_at)
VALUES (@run_id, @tenant_id, nullif(@pipeline_id::text, '')::uuid, nullif(@pipeline_version_id::text, '')::uuid, nullif(@schedule_id::text, '')::uuid, @status, @request, @records, @bytes, @scheduled_at, @requested_at, @started_at, @ended_at, nullif(@error::text, ''), @cpu_seconds, @memory_peak_bytes, now())
ON CONFLICT (id) DO UPDATE SET
    pipeline_id = EXCLUDED.pipeline_id,
    pipeline_version_id = EXCLUDED.pipeline_version_id,
    schedule_id = EXCLUDED.schedule_id,
    status = EXCLUDED.status,
    request = EXCLUDED.request,
    -- Certified continuous totals belong exclusively to CommitEpoch.
    records = CASE WHEN runs.last_committed_at IS NOT NULL OR runs.request #>> '{Options,Execution}' = 'continuous' THEN runs.records ELSE EXCLUDED.records END,
    bytes = CASE WHEN runs.last_committed_at IS NOT NULL OR runs.request #>> '{Options,Execution}' = 'continuous' THEN runs.bytes ELSE EXCLUDED.bytes END,
    scheduled_at = coalesce(runs.scheduled_at, EXCLUDED.scheduled_at),
    requested_at = coalesce(runs.requested_at, EXCLUDED.requested_at),
    started_at = coalesce(runs.started_at, EXCLUDED.started_at),
    ended_at = coalesce(runs.ended_at, EXCLUDED.ended_at),
    error = EXCLUDED.error,
    cpu_seconds = EXCLUDED.cpu_seconds,
    memory_peak_bytes = EXCLUDED.memory_peak_bytes,
    updated_at = now()
WHERE runs.tenant_id = EXCLUDED.tenant_id AND runs.status = @from_status;

-- name: DeleteRun :exec
DELETE FROM runs WHERE tenant_id = @tenant_id AND id = @run_id;

-- name: LockRunStatus :one
SELECT status FROM runs WHERE tenant_id = @tenant_id AND id = @run_id FOR UPDATE;

-- name: TransitionRun :exec
UPDATE runs SET
    status = @status,
    ended_at = CASE WHEN @stamp_ended::boolean THEN coalesce(ended_at, now()) ELSE ended_at END,
    resume_command_seq = 0,
    updated_at = now()
WHERE tenant_id = @tenant_id AND id = @run_id;

-- name: ResetRunExecution :exec
UPDATE runs SET
    status = @status,
    records = CASE WHEN @preserve_progress::boolean OR runs.last_committed_at IS NOT NULL OR runs.request #>> '{Options,Execution}' = 'continuous' THEN records ELSE 0 END,
    bytes = CASE WHEN @preserve_progress::boolean OR runs.last_committed_at IS NOT NULL OR runs.request #>> '{Options,Execution}' = 'continuous' THEN bytes ELSE 0 END,
    cpu_seconds = 0,
    memory_peak_bytes = 0,
    requested_at = now(),
    started_at = NULL,
    ended_at = NULL,
    error = NULL,
    resume_command_seq = @resume_command_seq,
    refused_outcome_seq = 0,
    updated_at = now()
WHERE tenant_id = @tenant_id AND id = @run_id;

-- Reaps a pipeline's pre-created scheduled runs by the pipeline_id column:
-- deleting the schedules row SET-NULLs runs.schedule_id, so schedule-scoped
-- lookups cannot find these rows once the delete tx is underway.
-- name: DeletePipelineScheduledRuns :exec
DELETE FROM runs WHERE tenant_id = @tenant_id AND pipeline_id = @pipeline_id AND status = @status;

-- Reaps a schedule's pre-created scheduled runs; must run before the schedules
-- row is deleted, since that delete SET-NULLs runs.schedule_id.
-- name: DeleteScheduleScheduledRuns :exec
DELETE FROM runs WHERE tenant_id = @tenant_id AND schedule_id = @schedule_id AND status = @status;

-- name: LoadRun :one
SELECT id, tenant_id, coalesce(schedule_id::text, '')::text AS schedule_id, status, request, records, bytes, created_at, scheduled_at, requested_at, started_at, ended_at, updated_at, coalesce(error, '')::text AS error, cpu_seconds, memory_peak_bytes, resume_command_seq, refused_outcome_seq
FROM runs WHERE tenant_id = @tenant_id AND id = @run_id;

-- name: SetRunReapedUnproven :exec
-- Leaves updated_at alone: the stream release sweep reads it as the time of
-- the run's last change.
-- A run that already has the value is not written.
UPDATE runs SET reaped_unproven = @reaped_unproven
WHERE tenant_id = @tenant_id AND id = @run_id AND reaped_unproven <> @reaped_unproven;
