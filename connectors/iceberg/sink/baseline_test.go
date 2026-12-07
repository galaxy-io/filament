package iceberg

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// baselineSession is one open sink session over the env's events table, run
// under merge as a continuous stream would.
type baselineSession struct {
	t      *testing.T
	sink   *Sink
	policy filament.WritePolicy
}

// baselineStep is one sink call inside an epoch.
type baselineStep func(context.Context, *Sink) error

func openBaselineSession(t *testing.T, env *testEnv) *baselineSession {
	t.Helper()
	ctx := context.Background()
	policy := eventsPolicy(filament.IngestionCDCMerge)
	sink := New()
	if err := sink.Open(ctx, filament.RunSpec{
		Run: "baseline", StartedAt: time.Now(), Resources: []string{"events"},
		Sink:          filament.Ref{Connector: "iceberg", Config: env.cfg},
		WritePolicies: map[string]filament.WritePolicy{"events": policy},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sink.Close(context.Background()) })
	if err := sink.EnsureSchema(ctx, "events", env.schema); err != nil {
		t.Fatal(err)
	}
	return &baselineSession{t: t, sink: sink, policy: policy}
}

// epoch runs one Begin..Commit and returns the first error from the steps or
// the commit.
func (s *baselineSession) epoch(steps ...baselineStep) error {
	s.t.Helper()
	ctx := context.Background()
	if err := s.sink.Begin(ctx); err != nil {
		s.t.Fatal(err)
	}
	for _, step := range steps {
		if err := step(ctx, s.sink); err != nil {
			return err
		}
	}
	return s.sink.Commit(ctx)
}

func (s *baselineSession) mustEpoch(steps ...baselineStep) {
	s.t.Helper()
	if err := s.epoch(steps...); err != nil {
		s.t.Fatal(err)
	}
}

// apply writes ids [start, start+count) with ops (nil for inserts), marked as
// known new keys under landing unless it is empty.
func (s *baselineSession) apply(start, count int, landing string, ops ...rowmodel.Operation) baselineStep {
	return func(ctx context.Context, sink *Sink) error {
		batch := idBatch(s.t, start, count)
		defer batch.Release()
		if ops != nil {
			batch.Rows().Retain()
			batch = arrowbatch.NewBatch(batch.Rows(), arrowbatch.NewOperations(ops))
			batch.Resource = "events"
			defer batch.Release()
		}
		_, err := sink.Apply(ctx, batch, filament.ApplyOptions{Policy: s.policy, KnownNewKeys: landing != "", Landing: landing})
		return err
	}
}

// addedDeletes reports whether the table's latest commit added delete files.
func addedDeletes(t *testing.T, env *testEnv) bool {
	t.Helper()
	sink := env.table(t)
	tbl, err := sink.cat.LoadTable(context.Background(), sink.tableIdent("events"))
	if err != nil {
		t.Fatal(err)
	}
	snapshot := tbl.CurrentSnapshot()
	if snapshot == nil || snapshot.Summary == nil {
		t.Fatal("table has no snapshot summary")
	}
	return snapshot.Summary.Properties["added-delete-files"] != ""
}

// Baseline rows land as plain data files, and the stream's merges apply on
// top of them.
func TestBaselineRowsLandWithoutMerge(t *testing.T) {
	for _, mode := range updateModes {
		t.Run(mode, func(t *testing.T) {
			env := newTestEnv(t)
			env.updateMode(mode)
			s := openBaselineSession(t, env)
			for window, landing := range []string{"w0", "w1"} {
				s.mustEpoch(s.apply(100*window, 100, landing))
				assertIDs(t, env, idRange(0, 100*(window+1)))
				if addedDeletes(t, env) {
					t.Fatalf("window %s wrote delete files", landing)
				}
			}
			s.mustEpoch(s.apply(5, 2, "", rowmodel.OpUpdate, rowmodel.OpDelete))
			assertIDs(t, env, append(idRange(0, 6), idRange(7, 200)...))
			// Proves the check above sees deletes where a merge writes them.
			if mode == "merge-on-read" && !addedDeletes(t, env) {
				t.Fatal("merge-on-read merge added no delete files")
			}
		})
	}
}

// Baseline rows after merge rows in an epoch merge too.
func TestBaselineRowsAfterMergeRowsMerge(t *testing.T) {
	env := newTestEnv(t)
	mustRun(t, env, filament.IngestionCDCMerge, 0, 10)
	s := openBaselineSession(t, env)
	s.mustEpoch(s.apply(0, 5, ""), s.apply(20, 5, "w0"))
	assertIDs(t, env, append(idRange(0, 10), idRange(20, 25)...))
}

func TestBaselineRejectsMixedEpochs(t *testing.T) {
	for name, steps := range map[string]func(*baselineSession) []baselineStep{
		"merge rows after baseline rows": func(s *baselineSession) []baselineStep {
			return []baselineStep{s.apply(0, 5, "w0"), s.apply(10, 5, "")}
		},
		"two landings": func(s *baselineSession) []baselineStep {
			return []baselineStep{s.apply(0, 5, "w0"), s.apply(10, 5, "w1")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newTestEnv(t)
			mustRun(t, env, filament.IngestionCDCMerge, 100, 110)
			s := openBaselineSession(t, env)
			if err := s.epoch(steps(s)...); err == nil || !strings.Contains(err.Error(), "epoch") {
				t.Fatalf("err = %v, want an epoch conflict", err)
			}
			assertIDs(t, env, idRange(100, 110))
		})
	}
}
