package iceberg

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	iceberg "github.com/apache/iceberg-go"
	icecatalog "github.com/apache/iceberg-go/catalog"
	icetable "github.com/apache/iceberg-go/table"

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

func truncateEvents(ctx context.Context, s *Sink) error { return s.Truncate(ctx, "events") }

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
		"truncate after rows": func(s *baselineSession) []baselineStep {
			return []baselineStep{s.apply(0, 5, ""), truncateEvents}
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

// An epoch that landed but was never certified is read again after a restart.
// Its rows land once, and the files written for the replay are removed.
func TestBaselineReplayedLandingCommitsNothing(t *testing.T) {
	for _, mode := range updateModes {
		t.Run(mode, func(t *testing.T) {
			env := newTestEnv(t)
			env.updateMode(mode)
			first := openBaselineSession(t, env)
			first.mustEpoch(first.apply(0, 100, "w0"))
			first.mustEpoch(first.apply(3, 1, "", rowmodel.OpDelete))
			first.mustEpoch(first.apply(100, 100, "w1"))
			want := append(idRange(0, 3), idRange(4, 200)...)
			files := len(parquetFiles(t, env))

			replay := openBaselineSession(t, env)
			replay.mustEpoch(replay.apply(100, 100, "w1"))
			assertIDs(t, env, want)
			if got := len(parquetFiles(t, env)); got != files {
				t.Fatalf("replay left %d files, want %d", got, files)
			}
			replay.mustEpoch(replay.apply(200, 10, "w2"))
			assertIDs(t, env, append(want, idRange(200, 210)...))
		})
	}
}

// Between a landing and the epoch's next read, maintenance can expire its
// snapshot and keep its rows, or an operator can roll the table back and lose
// them. The replay lands the rows exactly when the table does not hold them.
func TestBaselineReplayedLandingAfterMaintenance(t *testing.T) {
	expire := func(txn *icetable.Transaction) error {
		return txn.ExpireSnapshots(icetable.WithRetainLast(1), icetable.WithOlderThan(0))
	}
	for name, steps := range map[string][]string{
		"expired":                            {"commit", "expire"},
		"expired with later commits":         {"commit", "commit", "expire"},
		"rolled back":                        {"rollback"},
		"rolled back and expired":            {"rollback", "expire"},
		"rolled back under a commit":         {"rollback", "commit"},
		"rolled back, committed to, expired": {"rollback", "commit", "expire"},
		"rolled back, older history expired": {"early", "rollback", "expire"},
		"rolled back, two commits, expired":  {"rollback", "commit", "commit", "expire", "unknown"},
		"compacted and expired":              {"commit", "compact", "commit", "expire", "unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			env := newTestEnv(t)
			want := idRange(0, 200)
			// An earlier snapshot leaves the certified one a parent to expire.
			if steps[0] == "early" {
				steps = steps[1:]
				other := openBaselineSession(t, env)
				other.mustEpoch(other.apply(5000, 1, ""))
				want = append(want, 5000)
			}
			first := openBaselineSession(t, env)
			first.mustEpoch(first.apply(0, 100, "w0"))
			certified := env.snapshots(t)[len(env.snapshots(t))-1]
			first.mustEpoch(first.apply(100, 100, "w1"))
			unknown := steps[len(steps)-1] == "unknown"
			if unknown {
				steps = steps[:len(steps)-1]
			}
			for i, step := range steps {
				switch step {
				case "compact":
					env.alter(t, func(txn *icetable.Transaction) error {
						scan, err := txn.Scan()
						if err != nil {
							return err
						}
						rows, err := scan.ToArrowTable(context.Background())
						if err != nil {
							return err
						}
						defer rows.Release()
						return txn.OverwriteTable(context.Background(), rows, rows.NumRows(), nil)
					})
				case "commit":
					other := openBaselineSession(t, env)
					other.mustEpoch(other.apply(1000+i, 1, ""))
					want = append(want, int64(1000+i))
				case "expire":
					env.alter(t, expire)
					if got := len(env.snapshots(t)); got != 1 {
						t.Fatalf("expiration kept %d snapshots, want 1", got)
					}
				case "rollback":
					env.alter(t, func(txn *icetable.Transaction) error { return txn.RollbackToSnapshot(certified) })
				}
			}
			// Neither a rollback nor a compaction can be told from the other
			// once the landing's history is gone, so the replay stops.
			if unknown {
				replay := openBaselineSession(t, env)
				if err := replay.epoch(replay.apply(100, 100, "w1")); !errors.Is(err, errLandingUnknown) {
					t.Fatalf("replay = %v, want %v", err, errLandingUnknown)
				}
				return
			}
			for range 2 {
				replay := openBaselineSession(t, env)
				replay.mustEpoch(replay.apply(100, 100, "w1"))
				assertIDs(t, env, want)
			}
		})
	}
}

// snapshots lists the events table's snapshots, oldest first.
func (e *testEnv) snapshots(t *testing.T) []int64 {
	t.Helper()
	sink := e.table(t)
	tbl, err := sink.cat.LoadTable(context.Background(), sink.tableIdent("events"))
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, s := range tbl.Metadata().Snapshots() {
		ids = append(ids, s.SnapshotID)
	}
	return ids
}

// A commit that arrives between the landing check and the append makes the
// append look again: the same landing lands once, and another writer's rows
// do not stop it. The table asks iceberg-go to replay lost commits, which would
// append the same landing twice if the branch head were not pinned.
func TestBaselineLandingRacesAnotherCommit(t *testing.T) {
	for name, tc := range map[string]struct {
		other   string
		start   int
		wantEnd int
	}{
		"same landing": {"w0", 0, 100},
		"other rows":   {"w1", 100, 200},
	} {
		t.Run(name, func(t *testing.T) {
			env := newTestEnv(t)
			mustRun(t, env, filament.IngestionCDCMerge, 1000, 1001)
			env.alter(t, func(txn *icetable.Transaction) error {
				return txn.SetProperties(iceberg.Properties{icetable.CommitNumRetriesKey: "2"})
			})
			s := openBaselineSession(t, env)
			s.sink.cat = &racingCatalog{Catalog: conflictCatalog{s.sink.cat}, race: func() {
				old := openBaselineSession(t, env)
				old.mustEpoch(old.apply(tc.start, 100, tc.other))
			}}
			s.mustEpoch(s.apply(0, 100, "w0"))
			assertIDs(t, env, append(idRange(0, tc.wantEnd), 1000))
		})
	}
}

// A catalog that does not report a lost race as a conflict fails the epoch.
// The session that reads it again finds the landing.
func TestBaselineLandingAfterUnclassifiedConflict(t *testing.T) {
	env := newTestEnv(t)
	mustRun(t, env, filament.IngestionCDCMerge, 1000, 1001)
	s := openBaselineSession(t, env)
	s.sink.cat = &racingCatalog{Catalog: s.sink.cat, race: func() {
		old := openBaselineSession(t, env)
		old.mustEpoch(old.apply(0, 100, "w0"))
	}}
	if err := s.epoch(s.apply(0, 100, "w0")); err == nil {
		t.Fatal("the SQL catalog accepted a stale branch head")
	}
	replay := openBaselineSession(t, env)
	replay.mustEpoch(replay.apply(0, 100, "w0"))
	assertIDs(t, env, append(idRange(0, 100), 1000))
}

// conflictCatalog reports a failed requirement as a commit conflict, as a REST
// catalog does. The SQL catalog returns it unclassified.
type conflictCatalog struct{ icecatalog.Catalog }

func (c conflictCatalog) CommitTable(ctx context.Context, ident icetable.Identifier, reqs []icetable.Requirement, updates []icetable.Update) (icetable.Metadata, string, error) {
	meta, location, err := c.Catalog.CommitTable(ctx, ident, reqs, updates)
	if err != nil && strings.Contains(err.Error(), "requirement failed") {
		err = fmt.Errorf("%w: %w", icetable.ErrCommitFailed, err)
	}
	return meta, location, err
}

// alter creates the events table if needed and commits change to it.
func (e *testEnv) alter(t *testing.T, change func(*icetable.Transaction) error) {
	t.Helper()
	ctx := context.Background()
	sink := openBaselineSession(t, e).sink
	tbl, err := sink.cat.LoadTable(ctx, sink.tableIdent("events"))
	if err != nil {
		t.Fatal(err)
	}
	txn := tbl.NewTransaction()
	if err := change(txn); err != nil {
		t.Fatal(err)
	}
	if _, err := txn.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

// Format v3 adds files as a row delta, which must record the landing too.
func TestBaselineLandingOnFormatV3(t *testing.T) {
	env := newTestEnv(t)
	env.alter(t, func(txn *icetable.Transaction) error { return txn.UpgradeFormatVersion(3) })
	for range 2 {
		s := openBaselineSession(t, env)
		s.mustEpoch(s.apply(0, 100, "w0"))
	}
	assertIDs(t, env, idRange(0, 100))
}

// A baseline's first window replaces what the table held, whether its rows are
// known to be new or still need folding.
func TestBaselineTruncateReplacesTable(t *testing.T) {
	for _, mode := range updateModes {
		for name, landing := range map[string]string{"marked": "w0", "unmarked": ""} {
			t.Run(mode+"/"+name, func(t *testing.T) {
				env := newTestEnv(t)
				env.updateMode(mode)
				mustRun(t, env, filament.IngestionCDCMerge, 0, 10)
				s := openBaselineSession(t, env)
				s.mustEpoch(s.apply(3, 2, "", rowmodel.OpUpdate, rowmodel.OpDelete)) // leaves delete files

				// The batches repeat keys 24 and 25 when they need folding.
				second := s.apply(25, 5, landing)
				if landing == "" {
					second = s.apply(23, 7, landing)
				}
				s.mustEpoch(truncateEvents, s.apply(3, 2, landing), s.apply(20, 5, landing), second)
				want := append(idRange(3, 5), idRange(20, 30)...)
				assertIDs(t, env, want)
				s.mustEpoch(s.apply(20, 1, "", rowmodel.OpDelete))
				assertIDs(t, env, append(idRange(3, 5), idRange(21, 30)...))
			})
		}
	}
}

func TestBaselineTruncateWithoutRowsEmptiesTable(t *testing.T) {
	env := newTestEnv(t)
	mustRun(t, env, filament.IngestionCDCMerge, 0, 10)
	s := openBaselineSession(t, env)
	s.mustEpoch(truncateEvents)
	assertIDs(t, env, nil)
}

// A truncating epoch read again replaces the table again. It is never skipped
// as landed, so whatever it finds there goes.
func TestBaselineTruncateIsNeverSkipped(t *testing.T) {
	env := newTestEnv(t)
	first := openBaselineSession(t, env)
	first.mustEpoch(truncateEvents, first.apply(0, 10, "w0"))
	first.mustEpoch(first.apply(50, 5, ""))
	replay := openBaselineSession(t, env)
	replay.mustEpoch(truncateEvents, replay.apply(0, 10, "w0"))
	assertIDs(t, env, idRange(0, 10))
}

// A truncate that loses a race fails and keeps the other writer's rows.
func TestBaselineTruncateConflictsWithConcurrentAppend(t *testing.T) {
	for name, landing := range map[string]string{"marked": "w0", "unmarked": ""} {
		t.Run(name, func(t *testing.T) {
			env := newTestEnv(t)
			mustRun(t, env, filament.IngestionCDCMerge, 0, 10)
			s := openBaselineSession(t, env)
			s.sink.cat = &racingCatalog{Catalog: conflictCatalog{s.sink.cat}, race: func() {
				mustRun(t, env, filament.IngestionFullAppend, 10, 20)
			}}
			if err := s.epoch(truncateEvents, s.apply(100, 5, landing)); err == nil {
				t.Fatal("truncate committed over a concurrent append")
			}
			assertIDs(t, env, idRange(0, 20))
		})
	}
}
