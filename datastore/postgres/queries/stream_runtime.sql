-- name: GetReplicationStreamPipelineID :one
SELECT pipeline_id FROM replication_streams WHERE id = sqlc.arg(stream_id) AND tenant_id = sqlc.arg(tenant_id) AND generation = sqlc.arg(generation);
-- name: LockReplicationStreamGeneration :one
SELECT * FROM replication_streams WHERE id = sqlc.arg(stream_id) AND tenant_id = sqlc.arg(tenant_id) AND generation = sqlc.arg(generation) FOR UPDATE;
-- name: LoadRunRequest :one
SELECT r.request FROM runs r JOIN pipeline_versions v ON v.id = r.pipeline_version_id
WHERE r.id = sqlc.arg(run_id) AND r.tenant_id = sqlc.arg(tenant_id) AND r.pipeline_id = sqlc.arg(pipeline_id)
AND r.pipeline_version_id = sqlc.arg(pipeline_version_id) AND v.tenant_id = sqlc.arg(tenant_id);
-- name: InitializeStreamExecution :exec
UPDATE replication_streams SET current_run_id = sqlc.arg(run_id), desired_state = 'enabled',
 desired_revision = 1, run_spec = sqlc.arg(run_spec), updated_at = clock_timestamp()
WHERE id = sqlc.arg(stream_id) AND tenant_id = sqlc.arg(tenant_id) AND current_run_id IS NULL;
-- name: GetStreamExecution :one
SELECT coalesce(s.current_run_id::text, '')::text AS run_id,
 coalesce(s.run_spec->>'PipelineVersionID', '')::text AS pipeline_version_id,
 s.desired_state, s.desired_revision AS revision, s.run_spec, s.last_epoch
FROM replication_streams s
WHERE s.id = sqlc.arg(stream_id) AND s.tenant_id = sqlc.arg(tenant_id) AND s.current_run_id IS NOT NULL;
-- name: ChangeStreamDesiredState :execrows
UPDATE replication_streams SET desired_state = sqlc.arg(desired_state), desired_revision = desired_revision + 1, updated_at = clock_timestamp()
WHERE id = sqlc.arg(stream_id) AND tenant_id = sqlc.arg(tenant_id) AND desired_revision = sqlc.arg(revision) AND current_run_id IS NOT NULL;
-- name: GetStreamAttemptByExecutionID :one
SELECT * FROM stream_attempts WHERE tenant_id = sqlc.arg(tenant_id) AND execution_id = sqlc.arg(execution_id);
-- name: GetLatestRouteAttempt :one
SELECT a.* FROM stream_attempts a JOIN replication_streams s ON s.id = a.stream_id
WHERE s.pipeline_id = sqlc.arg(pipeline_id) AND s.route_key = sqlc.arg(route) AND s.tenant_id = sqlc.arg(tenant_id)
ORDER BY a.token DESC LIMIT 1;
-- name: GetLatestStreamAttempt :one
SELECT * FROM stream_attempts WHERE stream_id = sqlc.arg(stream_id) AND tenant_id = sqlc.arg(tenant_id) ORDER BY token DESC LIMIT 1;
-- name: CreateStreamAttempt :one
INSERT INTO stream_attempts(stream_id,tenant_id,execution_id,desired_revision,request_ttl_us,expires_at,run_spec,dispatch_version)
VALUES(sqlc.arg(stream_id),sqlc.arg(tenant_id),sqlc.arg(execution_id),sqlc.arg(desired_revision),sqlc.arg(ttl_us),clock_timestamp() + sqlc.arg(ttl_us)::bigint * interval '1 microsecond', (SELECT run_spec FROM replication_streams WHERE id=sqlc.arg(stream_id)), sqlc.arg(dispatch_version)) RETURNING *;
-- name: YieldStreamAttempt :execrows
UPDATE stream_attempts SET yield_requested_at = coalesce(yield_requested_at, clock_timestamp())
WHERE token = sqlc.arg(token) AND tenant_id = sqlc.arg(tenant_id) AND ended_at IS NULL;
-- name: Now :one
SELECT clock_timestamp()::timestamptz;
-- name: RenewStreamAttempt :execrows
UPDATE stream_attempts SET expires_at = GREATEST(expires_at, clock_timestamp() + sqlc.arg(ttl_us)::bigint * interval '1 microsecond')
WHERE token = sqlc.arg(token) AND tenant_id = sqlc.arg(tenant_id) AND ended_at IS NULL AND expires_at > clock_timestamp();
-- name: EndStreamAttempt :execrows
UPDATE stream_attempts SET ended_at = clock_timestamp(), termination = sqlc.arg(termination), reason = sqlc.arg(reason)
WHERE token = sqlc.arg(token) AND tenant_id = sqlc.arg(tenant_id) AND ended_at IS NULL AND (NOT sqlc.arg(require_live)::boolean OR expires_at > clock_timestamp());
-- name: ReapStreamAttempt :execrows
UPDATE stream_attempts SET ended_at = coalesce(ended_at, clock_timestamp()), termination = 'reaped',
 reason = CASE WHEN reason = '' THEN sqlc.arg(reason)::text ELSE reason END
WHERE token = sqlc.arg(token) AND tenant_id = sqlc.arg(tenant_id) AND claimed_at IS NOT NULL
AND expires_at <= clock_timestamp() AND (ended_at IS NULL OR termination = 'unproven');
-- name: ListReconcilableStreamIDs :many
SELECT id FROM replication_streams
WHERE tenant_id = sqlc.arg(tenant_id) AND status = 0 AND current_run_id IS NOT NULL AND run_spec #>> '{Options,Execution}' = 'continuous' AND id::text > sqlc.arg(after_id)::text
ORDER BY id::text LIMIT sqlc.arg(page_limit);
-- name: ReplaceLatestStreamPositions :exec
UPDATE stream_epochs e SET positions = sqlc.arg(positions) FROM replication_streams s
WHERE s.id = sqlc.arg(stream_id) AND s.tenant_id = sqlc.arg(tenant_id) AND e.stream_id = s.id AND e.epoch = s.last_epoch;
-- name: LatestStreamPositions :one
SELECT e.positions FROM replication_streams s JOIN stream_epochs e ON e.stream_id = s.id AND e.epoch = s.last_epoch
WHERE s.id = sqlc.arg(stream_id) AND s.tenant_id = sqlc.arg(tenant_id);
-- name: DropLatestStreamEvidence :exec
UPDATE stream_epochs e SET evidence = e.evidence - sqlc.arg(resource_names)::text[] FROM replication_streams s
WHERE s.id = sqlc.arg(stream_id) AND s.tenant_id = sqlc.arg(tenant_id) AND e.stream_id = s.id AND e.epoch = s.last_epoch;
-- name: LatestStreamEvidence :one
SELECT e.evidence FROM replication_streams s JOIN stream_epochs e ON e.stream_id = s.id AND e.epoch = s.last_epoch
WHERE s.id = sqlc.arg(stream_id) AND s.tenant_id = sqlc.arg(tenant_id);

-- name: ClaimStreamAttempt :execrows
UPDATE stream_attempts a SET claimed_at=clock_timestamp()
FROM replication_streams s
WHERE a.stream_id=s.id AND a.token=sqlc.arg(token) AND a.tenant_id=sqlc.arg(tenant_id)
AND a.execution_id=sqlc.arg(execution_id) AND s.current_run_id=sqlc.arg(run_id)
AND s.status=0 AND s.desired_state='enabled' AND a.claimed_at IS NULL
AND a.ended_at IS NULL AND a.expires_at>clock_timestamp();

-- name: RetireUnclaimedAttempt :execrows
UPDATE stream_attempts a SET ended_at=clock_timestamp(),termination='clean',reason='dispatch retired before worker claim'
WHERE a.token=sqlc.arg(token) AND a.tenant_id=sqlc.arg(tenant_id) AND a.claimed_at IS NULL
AND a.ended_at IS NULL AND (a.expires_at<=clock_timestamp() OR EXISTS (SELECT 1 FROM replication_streams s WHERE s.id=a.stream_id AND s.desired_state<>'enabled'));

-- name: PendingContinuousRuns :many
SELECT r.id,r.tenant_id FROM runs r JOIN replication_streams s ON s.current_run_id=r.id
JOIN pipelines p ON p.id=s.pipeline_id AND p.tenant_id=s.tenant_id
WHERE p.deleted_at IS NULL AND s.status=0 AND r.request #>> '{Options,Execution}' = 'continuous' AND r.ended_at IS NULL AND r.id::text>sqlc.arg(after_id)::text
ORDER BY r.id::text LIMIT sqlc.arg(page_limit);

-- name: ActivateStreamResource :exec
INSERT INTO replication_stream_resources(replication_stream_id,tenant_id,resource_name,status,bootstrap_mode,bootstrap_config)
VALUES(sqlc.arg(stream_id),sqlc.arg(tenant_id),sqlc.arg(resource_name),2,'none','{}')
ON CONFLICT (replication_stream_id,resource_name) DO NOTHING;

-- name: ReplaceStoppedActivation :execrows
UPDATE replication_streams SET current_run_id=sqlc.arg(run_id),run_spec=sqlc.arg(run_spec),desired_state='enabled',
 desired_revision=desired_revision+1,updated_at=clock_timestamp()
WHERE id=sqlc.arg(stream_id) AND tenant_id=sqlc.arg(tenant_id) AND desired_state='stopped';

-- name: FinishStoppedContinuousRun :exec
UPDATE runs r SET status=2,ended_at=clock_timestamp(),updated_at=clock_timestamp()
FROM replication_streams s WHERE s.current_run_id=r.id AND s.id=sqlc.arg(stream_id) AND s.tenant_id=sqlc.arg(tenant_id)
AND r.request #>> '{Options,Execution}' = 'continuous' AND r.ended_at IS NULL AND s.desired_state='stopped' AND NOT EXISTS (SELECT 1 FROM stream_attempts a WHERE a.stream_id=s.id AND (a.ended_at IS NULL OR a.termination NOT IN ('clean','reaped')));

-- name: MarkContinuousRunStarted :exec
UPDATE runs SET status=1,started_at=coalesce(started_at,clock_timestamp()),updated_at=clock_timestamp()
WHERE id=sqlc.arg(run_id) AND tenant_id=sqlc.arg(tenant_id) AND ended_at IS NULL;

-- name: SyncContinuousRunPhase :exec
UPDATE runs r SET status=CASE
 WHEN EXISTS (SELECT 1 FROM stream_attempts a WHERE a.stream_id=s.id AND a.ended_at IS NULL AND a.claimed_at IS NOT NULL) THEN 1
 WHEN s.desired_state='paused' THEN 5
 ELSE 0 END,updated_at=clock_timestamp()
FROM replication_streams s WHERE s.current_run_id=r.id AND s.id=sqlc.arg(stream_id) AND s.tenant_id=sqlc.arg(tenant_id)
AND r.request #>> '{Options,Execution}' = 'continuous' AND r.ended_at IS NULL AND s.desired_state<>'stopped';

-- name: StreamHasLiveRun :one
SELECT EXISTS (SELECT 1 FROM replication_streams s JOIN runs r ON r.id = s.current_run_id AND r.tenant_id = s.tenant_id
WHERE s.id = sqlc.arg(stream_id) AND s.tenant_id = sqlc.arg(tenant_id) AND r.ended_at IS NULL)::boolean;

-- name: StreamSuccessor :one
SELECT r.id, r.request FROM runs r
WHERE r.tenant_id = sqlc.arg(tenant_id) AND r.status = 7
 AND r.request->'ReplicationStream'->>'ID' = sqlc.arg(stream_id)::text
 AND r.request->'ReplicationStream'->>'Generation' = sqlc.arg(generation)::text
ORDER BY r.created_at DESC LIMIT 1;

-- name: StopStreamForSuccessor :execrows
UPDATE replication_streams SET desired_state = 'stopped', desired_revision = desired_revision + 1, updated_at = clock_timestamp()
WHERE id = sqlc.arg(stream_id) AND tenant_id = sqlc.arg(tenant_id) AND current_run_id IS NOT NULL;

-- name: StreamSettled :one
SELECT (NOT EXISTS (SELECT 1 FROM runs c WHERE c.id = s.current_run_id AND c.tenant_id = s.tenant_id AND c.ended_at IS NULL)
 AND NOT EXISTS (SELECT 1 FROM stream_attempts a WHERE a.stream_id = s.id AND a.ended_at IS NULL))::boolean
FROM replication_streams s WHERE s.id = sqlc.arg(stream_id) AND s.tenant_id = sqlc.arg(tenant_id);

-- name: PromoteStreamSuccessor :execrows
UPDATE replication_streams SET current_run_id = sqlc.arg(run_id), run_spec = sqlc.arg(run_spec),
 desired_state = 'enabled', desired_revision = desired_revision + 1, updated_at = clock_timestamp()
WHERE id = sqlc.arg(stream_id) AND tenant_id = sqlc.arg(tenant_id) AND current_run_id IS NOT NULL;

-- name: RequestSuccessorRun :execrows
UPDATE runs SET status = 0, requested_at = coalesce(requested_at, clock_timestamp()), updated_at = clock_timestamp()
WHERE id = sqlc.arg(run_id) AND tenant_id = sqlc.arg(tenant_id) AND status = 7;

-- name: CancelSuccessorRun :exec
UPDATE runs SET status = 4, ended_at = coalesce(ended_at, clock_timestamp()), updated_at = clock_timestamp()
WHERE id = sqlc.arg(run_id) AND tenant_id = sqlc.arg(tenant_id) AND status = 7;

-- name: ActivateStreamMembers :execrows
UPDATE replication_stream_resources SET status = 2, activated_at = coalesce(activated_at, now()), error = NULL, updated_at = now()
WHERE replication_stream_id = sqlc.arg(stream_id) AND tenant_id = sqlc.arg(tenant_id)
 AND resource_name = ANY(sqlc.arg(resource_names)::text[]) AND status IN (0, 1, 4);

-- name: ResetStreamMembers :execrows
UPDATE replication_stream_resources SET status = 0, activated_at = NULL, error = NULL, updated_at = now()
WHERE replication_stream_id = sqlc.arg(stream_id) AND tenant_id = sqlc.arg(tenant_id)
 AND resource_name = ANY(sqlc.arg(resource_names)::text[]) AND status = 2;

-- Deprecated(legacy-cdc): Remove after checkpoint migration.
-- name: LegacyCDC :one
-- An existing slot or route cursor cannot be treated as a fresh epoch stream.
SELECT coalesce((
 SELECT current_run_id IS NULL FROM replication_streams s
 WHERE s.tenant_id = @tenant_id AND s.pipeline_id = @pipeline_id AND s.route_key = @route_key AND status = 0
), EXISTS (
 SELECT 1 FROM pipeline_resource_checkpoints c
 WHERE c.tenant_id = @tenant_id AND c.pipeline_id = @pipeline_id AND c.route_key = @route_key
))::boolean;

-- name: LockDrainRequest :one
SELECT resume_command_seq FROM runs
WHERE tenant_id = @tenant_id AND id = @run_id AND status = @requested_status
 AND request #>> '{Options,DrainToHead}' = 'true'
FOR UPDATE;

-- name: ExpiredDrainRuns :many
-- Terminal facts can arrive even when attempt cleanup failed. Inspect only
-- current activations with an expired owner that still blocks takeover.
SELECT r.id, r.tenant_id
FROM replication_streams s
JOIN runs r ON r.id = s.current_run_id AND r.tenant_id = s.tenant_id
JOIN LATERAL (
 SELECT a.ended_at, a.termination, a.expires_at
 FROM stream_attempts a
 WHERE a.stream_id = s.id AND a.tenant_id = s.tenant_id
 ORDER BY a.token DESC LIMIT 1
) latest ON true
WHERE r.ended_at IS NOT NULL AND r.request #>> '{Options,DrainToHead}' = 'true'
 AND latest.expires_at <= now() AND (latest.ended_at IS NULL OR latest.termination = 'unproven');
