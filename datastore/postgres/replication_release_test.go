package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/datastore/postgres"
)

type releaseFixture struct {
	store   *postgres.Store
	stream  filament.ReplicationStream
	version string
	run     filament.RunState
}

// newReleaseFixture admits one run bound to a new stream, in the given status.
func newReleaseFixture(t *testing.T, status filament.RunStatus) releaseFixture {
	t.Helper()
	s, desired, versions := admissionFixture(t)
	run := admissionRun(versions[0], desired.Route, status)
	if err := s.CreateRunWithReplicationStream(context.Background(), run, desired); err != nil {
		t.Fatal(err)
	}
	return releaseFixture{store: s, stream: desired, version: versions[0], run: run}
}

// savePosition commits a CDC position for one table of the stream.
func (f releaseFixture) savePosition(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.store.ReconcileReplicationStreamResources(ctx, f.stream.ID, tenantA, []string{"events"}, "snapshot"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SaveResourceCheckpoint(ctx, tenantA, filament.ResourceCheckpointState{
		Key: filament.ResourceCheckpointKey{
			PipelineID: pipelineOne, PipelineVersionID: f.version, Route: f.stream.Route,
			Resource: "events", ReplicationStreamID: f.stream.ID,
		},
		Run: f.run.Run, Checkpoint: checkpoint.NewStreamDelta("events", "0/10", 1),
	}); err != nil {
		t.Fatal(err)
	}
}

func (f releaseFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.store.Pool().Exec(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

// expect retires with filter and checks how many streams were retired and are
// left for release.
func (f releaseFixture) expect(t *testing.T, filter filament.ReplicationStreamReleaseFilter, retired, unreleased int) {
	t.Helper()
	ctx := context.Background()
	got, err := f.store.RetireReleasableReplicationStreams(ctx, filter)
	if err != nil {
		t.Fatal(err)
	}
	streams, err := f.store.ListUnreleasedReplicationStreams(ctx, filter)
	if err != nil {
		t.Fatal(err)
	}
	if got != retired || len(streams) != unreleased {
		t.Fatalf("retired %d and left %d to release, want %d and %d", got, len(streams), retired, unreleased)
	}
}

func TestStore_ReleaseStreamWithoutPosition(t *testing.T) {
	for _, status := range []filament.RunStatus{filament.RunFailed, filament.RunCanceled, filament.RunCompleted} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			f := newReleaseFixture(t, status)
			f.expect(t, filament.ReplicationStreamReleaseFilter{}, 1, 1)
			if err := f.store.MarkReplicationStreamCleaned(context.Background(), f.stream.ID); err != nil {
				t.Fatal(err)
			}
			f.expect(t, filament.ReplicationStreamReleaseFilter{}, 0, 0)
		})
	}
}

func TestStore_KeepStreamWithUnfinishedRun(t *testing.T) {
	for _, status := range []filament.RunStatus{filament.RunRequested, filament.RunRunning, filament.RunPaused, filament.RunPartial} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			f := newReleaseFixture(t, status)
			f.expect(t, filament.ReplicationStreamReleaseFilter{}, 0, 0)
		})
	}
}

// Deleting the pipeline or the source connection ends any chance to resume, so
// only a run that may still execute holds the stream.
func TestStore_PausedRunHoldsStreamOnlyWhileResumable(t *testing.T) {
	ctx := context.Background()
	connection := filament.ReplicationStreamReleaseFilter{Tenant: tenantA, SourceConnectionID: connectionOne}
	for _, status := range []filament.RunStatus{filament.RunRequested, filament.RunRunning, filament.RunPaused, filament.RunPartial} {
		want := 0
		if status == filament.RunPaused || status == filament.RunPartial {
			want = 1
		}
		t.Run(fmt.Sprintf("pipeline deleted %v", status), func(t *testing.T) {
			f := newReleaseFixture(t, status)
			if err := f.store.DeletePipeline(ctx, tenantA, pipelineOne); err != nil {
				t.Fatal(err)
			}
			f.expect(t, filament.ReplicationStreamReleaseFilter{}, want, want)
		})
		t.Run(fmt.Sprintf("connection going away %v", status), func(t *testing.T) {
			f := newReleaseFixture(t, status)
			f.expect(t, connection, want, want)
		})
	}
}

// The reaper can fail a run whose worker it cannot prove stopped. That worker
// may still commit, so the run holds its stream until it reports its own
// outcome, or until deleting the pipeline or the connection ends any chance of
// resuming.
func TestStore_UnprovenReapHoldsStream(t *testing.T) {
	ctx := context.Background()
	unproven := func(t *testing.T) releaseFixture {
		t.Helper()
		f := newReleaseFixture(t, filament.RunFailed)
		if err := f.store.SetRunReapedUnproven(ctx, tenantA, f.run.Run, true); err != nil {
			t.Fatal(err)
		}
		return f
	}
	t.Run("held", func(t *testing.T) {
		unproven(t).expect(t, filament.ReplicationStreamReleaseFilter{}, 0, 0)
	})
	t.Run("the run reported", func(t *testing.T) {
		f := unproven(t)
		if err := f.store.SetRunReapedUnproven(ctx, tenantA, f.run.Run, false); err != nil {
			t.Fatal(err)
		}
		f.expect(t, filament.ReplicationStreamReleaseFilter{}, 1, 1)
	})
	t.Run("pipeline deleted", func(t *testing.T) {
		f := unproven(t)
		if err := f.store.DeletePipeline(ctx, tenantA, pipelineOne); err != nil {
			t.Fatal(err)
		}
		f.expect(t, filament.ReplicationStreamReleaseFilter{}, 1, 1)
	})
	t.Run("connection going away", func(t *testing.T) {
		unproven(t).expect(t, filament.ReplicationStreamReleaseFilter{Tenant: tenantA, SourceConnectionID: connectionOne}, 1, 1)
	})
	// A configuration change can retire the stream while the run holds it.
	// Its consumer stays until the run reports.
	retired := func(t *testing.T) releaseFixture {
		t.Helper()
		f := unproven(t)
		f.exec(t, "UPDATE replication_streams SET status = 1, retired_at = now() WHERE id = $1", f.stream.ID)
		return f
	}
	t.Run("retired while held", func(t *testing.T) {
		f := retired(t)
		f.expect(t, filament.ReplicationStreamReleaseFilter{}, 0, 0)
		predecessors, err := f.store.ListRetiredReplicationStreams(ctx, pipelineOne, f.stream.Route)
		if err != nil || len(predecessors) != 0 {
			t.Fatalf("a successor would release %d held stream(s), %v", len(predecessors), err)
		}
		if err := f.store.SetRunReapedUnproven(ctx, tenantA, f.run.Run, false); err != nil {
			t.Fatal(err)
		}
		f.expect(t, filament.ReplicationStreamReleaseFilter{}, 0, 1)
	})
	t.Run("retired while held, pipeline deleted", func(t *testing.T) {
		f := retired(t)
		if err := f.store.DeletePipeline(ctx, tenantA, pipelineOne); err != nil {
			t.Fatal(err)
		}
		f.expect(t, filament.ReplicationStreamReleaseFilter{}, 0, 1)
	})
	t.Run("retired while held, connection going away", func(t *testing.T) {
		retired(t).expect(t, filament.ReplicationStreamReleaseFilter{Tenant: tenantA, SourceConnectionID: connectionOne}, 0, 1)
	})
}

// A connection can be deleted while a run is still reading one of its streams.
// The stream is released once that run ends.
func TestStore_ReleaseStreamOfADeletedConnection(t *testing.T) {
	ctx := context.Background()
	f := newReleaseFixture(t, filament.RunRunning)
	f.savePosition(t)
	left, err := f.store.ListConnectionReplicationStreams(ctx, tenantA, connectionOne)
	if err != nil || len(left) != 1 || left[0].ID != f.stream.ID {
		t.Fatalf("streams on the connection = %+v, %v", left, err)
	}
	if err := f.store.DeleteConnection(ctx, tenantA, connectionOne); err != nil {
		t.Fatal(err)
	}
	f.expect(t, filament.ReplicationStreamReleaseFilter{}, 0, 0)
	f.exec(t, "UPDATE runs SET status = $1", int16(filament.RunCompleted))
	f.expect(t, filament.ReplicationStreamReleaseFilter{}, 1, 1)
	if err := f.store.MarkReplicationStreamCleaned(ctx, f.stream.ID); err != nil {
		t.Fatal(err)
	}
	left, err = f.store.ListConnectionReplicationStreams(ctx, tenantA, connectionOne)
	if err != nil || len(left) != 0 {
		t.Fatalf("streams on the connection = %+v, %v", left, err)
	}
}

// A run that ended a moment ago may still have a worker winding down, or be
// retried at once on the same stream.
func TestStore_KeepStreamDuringQuietPeriod(t *testing.T) {
	f := newReleaseFixture(t, filament.RunFailed)
	f.expect(t, filament.ReplicationStreamReleaseFilter{Quiet: time.Hour}, 0, 0)
	f.exec(t, "UPDATE runs SET updated_at = now() - interval '2 hours'")
	f.expect(t, filament.ReplicationStreamReleaseFilter{Quiet: time.Hour}, 1, 1)
}

func TestStore_SavedPositionKeepsStreamUntilPipelineOrConnectionGoes(t *testing.T) {
	ctx := context.Background()
	t.Run("kept", func(t *testing.T) {
		f := newReleaseFixture(t, filament.RunFailed)
		f.savePosition(t)
		f.expect(t, filament.ReplicationStreamReleaseFilter{}, 0, 0)
		// Another connection, or another tenant's view of this one, releases nothing.
		f.expect(t, filament.ReplicationStreamReleaseFilter{Tenant: tenantA, SourceConnectionID: connectionTwo}, 0, 0)
		f.expect(t, filament.ReplicationStreamReleaseFilter{Tenant: filament.TenantID(uuid.NewString()), SourceConnectionID: connectionOne}, 0, 0)
	})
	t.Run("pipeline deleted", func(t *testing.T) {
		f := newReleaseFixture(t, filament.RunCompleted)
		f.savePosition(t)
		if err := f.store.DeletePipeline(ctx, tenantA, pipelineOne); err != nil {
			t.Fatal(err)
		}
		f.expect(t, filament.ReplicationStreamReleaseFilter{}, 1, 1)
	})
	t.Run("connection going away", func(t *testing.T) {
		f := newReleaseFixture(t, filament.RunCompleted)
		f.savePosition(t)
		f.expect(t, filament.ReplicationStreamReleaseFilter{Tenant: tenantA, SourceConnectionID: connectionOne}, 1, 1)
	})
}

// A stream a config change retired is released once nothing is reading it.
func TestStore_ReleaseRetiredStreamWaitsForItsRuns(t *testing.T) {
	f := newReleaseFixture(t, filament.RunRunning)
	f.exec(t, "UPDATE replication_streams SET status = 1, retired_at = now() WHERE id = $1", f.stream.ID)
	f.expect(t, filament.ReplicationStreamReleaseFilter{}, 0, 0)
	f.exec(t, "UPDATE runs SET status = $1", int16(filament.RunCompleted))
	f.expect(t, filament.ReplicationStreamReleaseFilter{}, 0, 1)
}

func TestStore_KeepContinuousStream(t *testing.T) {
	f := newRuntimeFixture(t)
	release := releaseFixture{store: f.store}
	release.exec(t, "UPDATE runs SET status = $1", int16(filament.RunFailed))
	release.exec(t, "UPDATE replication_stream_resources SET status = 0")
	release.expect(t, filament.ReplicationStreamReleaseFilter{}, 0, 0)

	// A retired generation is left alone while an attempt may still be live.
	f.start(t)
	release.exec(t, "UPDATE replication_streams SET status = 1, retired_at = now(), current_run_id = NULL, run_spec = NULL, desired_revision = 0, desired_state = 'stopped', last_epoch = 0")
	release.expect(t, filament.ReplicationStreamReleaseFilter{}, 0, 0)
	release.exec(t, "UPDATE stream_attempts SET ended_at = now(), termination = 'clean'")
	release.expect(t, filament.ReplicationStreamReleaseFilter{}, 0, 1)
}

// A route whose runs keep failing may never be quiet, so the next run admitted
// takes a new stream and leaves the old one to be released.
func TestStore_AdmissionReplacesAnAbandonedStream(t *testing.T) {
	for _, tt := range []struct {
		name     string
		age      string
		position bool
		unproven bool
		replaced bool
	}{
		{name: "old without a position", age: "11 minutes", replaced: true},
		{name: "young without a position", age: "9 minutes"},
		{name: "old with a position", age: "11 minutes", position: true},
		{name: "old, reaped without proof its worker stopped", age: "11 minutes", unproven: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			f := newReleaseFixture(t, filament.RunFailed)
			if tt.position {
				f.savePosition(t)
			}
			if err := f.store.SetRunReapedUnproven(ctx, tenantA, f.run.Run, tt.unproven); err != nil {
				t.Fatal(err)
			}
			f.exec(t, "UPDATE replication_streams SET created_at = now() - $1::interval", tt.age)

			candidate := f.stream
			candidate.ID, candidate.ConsumerName = uuid.NewString(), "successor"
			run := admissionRun(f.version, f.stream.Route, filament.RunRequested)
			if err := f.store.CreateRunWithReplicationStream(ctx, run, candidate); err != nil {
				t.Fatal(err)
			}
			admitted, err := f.store.LoadRun(ctx, tenantA, run.Run)
			if err != nil {
				t.Fatal(err)
			}
			want := f.stream.ID
			if tt.replaced {
				want = candidate.ID
			}
			if got := admitted.Request.ReplicationStream.ID; got != want {
				t.Fatalf("admitted on stream %q, want %q", got, want)
			}
			streams, err := f.store.ListUnreleasedReplicationStreams(ctx, filament.ReplicationStreamReleaseFilter{})
			if err != nil {
				t.Fatal(err)
			}
			// The old stream is releasable while the new run is still queued.
			if tt.replaced != (len(streams) == 1) {
				t.Fatalf("%d streams to release", len(streams))
			}
		})
	}
}

// A run can finish after its stream was given up. Its position is refused, and
// the successor keeps the one it already saved for the same table.
func TestStore_RetiredStreamTakesNoPosition(t *testing.T) {
	ctx := context.Background()
	f := newReleaseFixture(t, filament.RunFailed)
	f.savePosition(t)
	f.exec(t, "UPDATE replication_streams SET status = 1, retired_at = now() WHERE id = $1", f.stream.ID)

	successor := f.stream
	successor.ID, successor.ConsumerName = uuid.NewString(), "successor"
	run := admissionRun(f.version, f.stream.Route, filament.RunRequested)
	if err := f.store.CreateRunWithReplicationStream(ctx, run, successor); err != nil {
		t.Fatal(err)
	}
	next := releaseFixture{store: f.store, stream: successor, version: f.version, run: run}
	next.savePosition(t)

	key := filament.ResourceCheckpointKey{
		PipelineID: pipelineOne, PipelineVersionID: f.version, Route: f.stream.Route,
		Resource: "events", ReplicationStreamID: f.stream.ID,
	}
	err := f.store.SaveResourceCheckpoint(ctx, tenantA, filament.ResourceCheckpointState{
		Key: key, Run: f.run.Run, Checkpoint: checkpoint.NewStreamDelta("events", "0/20", 2),
	})
	if !errors.Is(err, filament.ErrStreamRetired) {
		t.Fatalf("save on a retired stream: %v, want ErrStreamRetired", err)
	}
	key.ReplicationStreamID = successor.ID
	if _, err := f.store.LoadResourceCheckpoint(ctx, tenantA, key); err != nil {
		t.Fatalf("the successor lost its position: %v", err)
	}
}

// Retirement waits on the lock admission holds, then sees the run admitted
// under it.
func TestStore_ReleaseRechecksUnderAdmissionLock(t *testing.T) {
	ctx := context.Background()
	f := newReleaseFixture(t, filament.RunFailed)

	tx, err := f.store.Pool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT id FROM pipelines WHERE id = $1 FOR UPDATE", pipelineOne); err != nil {
		t.Fatal(err)
	}

	type result struct {
		retired int
		err     error
	}
	done := make(chan result, 1)
	go func() {
		retired, err := f.store.RetireReleasableReplicationStreams(ctx, filament.ReplicationStreamReleaseFilter{})
		done <- result{retired, err}
	}()

	deadline := time.Now().Add(10 * time.Second)
	for waiting := false; !waiting; {
		if err := f.store.Pool().QueryRow(ctx,
			"SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')").Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("retirement never waited for the pipeline lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := tx.Exec(ctx, "UPDATE runs SET status = $1", int16(filament.RunRequested)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	got := <-done
	if got.err != nil || got.retired != 0 {
		t.Fatalf("retired %d, err %v, want the admitted run to keep its stream", got.retired, got.err)
	}
}

// Whichever wins, an admitted run is bound to an active stream.
func TestStore_AdmissionRacingReleaseBindsAnActiveStream(t *testing.T) {
	ctx := context.Background()
	for range 10 {
		f := newReleaseFixture(t, filament.RunFailed)
		retired := make(chan error, 1)
		go func() {
			_, err := f.store.RetireReleasableReplicationStreams(ctx, filament.ReplicationStreamReleaseFilter{})
			retired <- err
		}()
		candidate := f.stream
		candidate.ID, candidate.ConsumerName = uuid.NewString(), "successor"
		run := admissionRun(f.version, f.stream.Route, filament.RunRequested)
		if err := f.store.CreateRunWithReplicationStream(ctx, run, candidate); err != nil {
			t.Fatal(err)
		}
		if err := <-retired; err != nil {
			t.Fatal(err)
		}
		admitted, err := f.store.LoadRun(ctx, tenantA, run.Run)
		if err != nil {
			t.Fatal(err)
		}
		bound, err := f.store.LoadReplicationStream(ctx, admitted.Request.ReplicationStream.ID)
		if err != nil {
			t.Fatal(err)
		}
		if bound.Status != filament.ReplicationStreamActive {
			t.Fatalf("admitted run is bound to stream %q in status %d", bound.ID, bound.Status)
		}
	}
}

// A checkpoint save locks the stream, not the pipeline. Retirement that checks
// while a save is in flight waits for it and keeps the stream it saved to.
func TestStore_ReleaseWaitsForInFlightCheckpoint(t *testing.T) {
	ctx := context.Background()
	f := newReleaseFixture(t, filament.RunFailed)
	if _, err := f.store.ReconcileReplicationStreamResources(ctx, f.stream.ID, tenantA, []string{"events"}, "snapshot"); err != nil {
		t.Fatal(err)
	}

	tx, err := f.store.Pool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT id FROM replication_streams WHERE id = $1 FOR UPDATE", f.stream.ID); err != nil {
		t.Fatal(err)
	}
	var member string
	if err := tx.QueryRow(ctx, "UPDATE replication_stream_resources SET status = 2 WHERE replication_stream_id = $1 AND resource_name = 'events' RETURNING id::text", f.stream.ID).Scan(&member); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO pipeline_resource_checkpoints
		(tenant_id, pipeline_id, pipeline_version_id, route_key, resource_name, replication_stream_resource_id, cursor, last_run_id)
		VALUES ($1, $2, $3, $4, 'events', $5, '{}', $6)`, tenantA, pipelineOne, f.version, f.stream.Route, member, f.run.Run); err != nil {
		t.Fatal(err)
	}

	type result struct {
		retired int
		err     error
	}
	done := make(chan result, 1)
	go func() {
		retired, err := f.store.RetireReleasableReplicationStreams(ctx, filament.ReplicationStreamReleaseFilter{})
		done <- result{retired, err}
	}()

	deadline := time.Now().Add(10 * time.Second)
	for waiting := false; !waiting; {
		if err := f.store.Pool().QueryRow(ctx,
			"SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')").Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("retirement never waited for the stream lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	got := <-done
	if got.err != nil || got.retired != 0 {
		t.Fatalf("retired %d, err %v, want the saved position to keep its stream", got.retired, got.err)
	}
}
