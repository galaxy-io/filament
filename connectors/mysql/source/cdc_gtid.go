package mysql

// GTID-based CDC streaming — the default whenever the server runs with
// gtid_mode=ON (cdc.go's file:pos path remains the fallback for servers
// without it). A GTID cursor survives replica promotion: the set of executed
// transactions is global to the topology, while binlog file names and offsets
// are local to one server.
//
// GTID granularity is the transaction, not the event, and a transaction's
// GTID event arrives BEFORE its row events. Records therefore carry the
// cursor as of the last COMMITTED transaction (the in-flight GTID folds into
// the running set only at commit): a run that dies mid-transaction resumes by
// replaying that whole transaction, which the idempotent merge absorbs —
// checkpointing the in-flight GTID early would instead skip its undelivered
// tail on resume.

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
)

// gtidCursorPrefix discriminates a GTID stream cursor from a file:pos one in
// the shared ModeStream checkpoint payload.
const gtidCursorPrefix = "gtid:"

// gtidMode reports whether the server runs with gtid_mode=ON.
func (s *Source) gtidMode(ctx context.Context) (bool, error) {
	var mode string
	if err := s.db.QueryRowContext(ctx, "SELECT @@gtid_mode").Scan(&mode); err != nil {
		return false, s.flavor.cdcErrorf("read gtid_mode: %w", err)
	}
	return strings.EqualFold(mode, "ON"), nil
}

// gtidExecuted reads the server's executed-transaction set — the GTID watermark.
func (s *Source) gtidExecuted(ctx context.Context) (gomysql.GTIDSet, error) {
	var raw string
	if err := s.db.QueryRowContext(ctx, s.flavor.executedGTIDQuery()).Scan(&raw); err != nil {
		return nil, s.flavor.cdcErrorf("read %s: %w", s.flavor.executedGTIDVariable(), err)
	}
	set, err := s.flavor.parseGTIDSet(raw)
	if err != nil {
		return nil, s.flavor.cdcErrorf("parse %s %q: %w", s.flavor.executedGTIDVariable(), raw, err)
	}
	return set, nil
}

// extractChangesGTID bootstraps the resources without a checkpoint, then streams
// row events from the oldest resource floor up to the executed set captured
// after the bootstrap. A resource's floor is a GTID set: the transactions
// already delivered to it, by its snapshot or by an earlier cycle.
func (s *Source) extractChangesGTID(ctx context.Context, run *cdcRun, opts filament.ChangeExtractOpts, bootstrap []string) error {
	floors, watermark, err := s.gtidBootstrap(ctx, run, opts.Checkpoints, bootstrap)
	if err != nil {
		return err
	}
	start, err := s.flavor.oldestGTID(floors)
	if err != nil {
		return err
	}

	// A resource's mark never falls below its floor (see cdc.go): the union of
	// the cycle cursor and the floor is exactly the set delivered to it.
	mark := func(at gomysql.GTIDSet) func(string) (string, error) {
		return func(resource string) (string, error) {
			set, err := s.flavor.unionGTID(at, floors[resource])
			if err != nil {
				return "", err
			}
			return gtidCursor(set), nil
		}
	}

	cfg := s.binlogConfig()
	if s.flavor == flavorMariaDB {
		for _, floor := range floors {
			if err := checkNotBehind(floor, watermark); err != nil {
				return err
			}
		}
		cfg.RowsEventDecodeFunc = decodeRowsHeader
	}
	if start.Contain(watermark) {
		return run.pushStreamMarks(ctx, s, mark(start))
	}

	syncer := replication.NewBinlogSyncer(cfg)
	defer syncer.Close()
	// The syncer keeps the set it is given and advances it as it reads ahead;
	// hand it a copy so start and the floors it aliases stay fixed.
	streamer, err := syncer.StartSyncGTID(start.Clone())
	if err != nil {
		return s.flavor.cdcErrorf("start gtid sync at %q: %w", start.String(), err)
	}

	g := &gtidStream{flavor: s.flavor, committed: start.Clone()}
	defer g.held.reset()
	// A row event belongs to the in-flight transaction; it was delivered already
	// when the resource's floor contains that transaction.
	run.skip = func(resource string) bool {
		floor := floors[resource]
		return g.resent || g.inflightSet != nil && floor != nil && floor.Contain(g.inflightSet)
	}

	limited := false
	for {
		ev, err := streamer.GetEvent(ctx)
		if err != nil {
			return s.flavor.cdcErrorf("read event at %q: %w", g.committed.String(), err)
		}
		// A compressed transaction is read whole.
		for _, ev := range binlogEvents(ev) {
			full, err := g.apply(ctx, s, run, ev)
			if err != nil {
				return err
			}
			limited = limited || full
		}
		// Truncated: mark every resource at the committed cursor so a resource
		// that saw no rows this cycle (a just-bootstrapped one in particular)
		// resumes from here rather than bootstrapping again.
		if limited || g.committed.Contain(watermark) {
			return run.pushStreamMarks(ctx, s, mark(g.committed))
		}
	}
}

// gtidStream tracks the transactions a bounded GTID cycle has delivered.
type gtidStream struct {
	flavor      flavor
	committed   gomysql.GTIDSet // transactions fully delivered — the record cursor
	inflight    string          // GTID of the transaction whose rows are streaming
	inflightSet gomysql.GTIDSet // the same GTID as a set, for floor checks

	// MariaDB only. A standalone group is one statement with no commit after
	// it, last is the GTID folded last, and resent says the group in flight
	// was delivered already.
	standalone, resent bool
	last               string
	held               heldRows
}

// hold keeps an event of a table the transaction in flight has yet to deliver.
func (g *gtidStream) hold(s *Source, run *cdcRun, table *replication.TableMapEvent, ev *replication.BinlogEvent) error {
	wanted := func(name string) bool { return !run.skip(name) }
	return holdCaptured(s, &g.held, run.tracked, wanted, table, ev)
}

// commit delivers the rows the transaction in flight held and folds it, and
// reports a run that reached its row limit. Only MariaDB holds rows.
func (g *gtidStream) commit(ctx context.Context, s *Source, run *cdcRun) (bool, error) {
	limited := false
	err := g.held.replay(ctx, s.binlogConfig(), func(typ replication.EventType, e *replication.RowsEvent) error {
		full, err := run.pushRowsEvent(ctx, s, typ, e, gtidCursor(g.committed))
		limited = limited || full
		return err
	})
	if err != nil {
		return false, err
	}
	return limited, g.fold()
}

// fold adds the in-flight transaction to the delivered set.
func (g *gtidStream) fold() error {
	if g.inflight == "" {
		return nil
	}
	if err := g.committed.Update(g.inflight); err != nil {
		return g.flavor.cdcErrorf("fold gtid %q: %w", g.inflight, err)
	}
	g.last, g.resent = g.inflight, false
	g.inflight, g.inflightSet = "", nil
	return nil
}

// apply reads one event, and reports a run that reached its row limit.
func (g *gtidStream) apply(ctx context.Context, s *Source, run *cdcRun, ev *replication.BinlogEvent) (bool, error) {
	switch e := ev.Event.(type) {
	case *replication.FormatDescriptionEvent:
		g.held.format = ev.RawData
	case *replication.MariadbGTIDEvent:
		return g.beginMariaDB(ctx, s, run, e)
	case *replication.GTIDEvent:
		// Header of the next transaction: the previous one (if any) is fully
		// delivered — fold it before tracking the new in-flight GTID.
		if err := g.fold(); err != nil {
			return false, err
		}
		sid, err := uuid.FromBytes(e.SID)
		if err != nil {
			return false, s.flavor.cdcErrorf("gtid sid: %w", err)
		}
		g.inflight = fmt.Sprintf("%s:%d", sid, e.GNO)
		if g.inflightSet, err = gomysql.ParseMysqlGTIDSet(g.inflight); err != nil {
			return false, s.flavor.cdcErrorf("parse gtid %q: %w", g.inflight, err)
		}
	case *replication.XIDEvent:
		return g.commit(ctx, s, run)
	case *replication.QueryEvent:
		if s.flavor == flavorMariaDB {
			return g.mariadbStatement(ctx, s, run, e)
		}
		xa := xaKindOf(string(e.Query))
		switch {
		case txnControl(string(e.Query)), xa == xaOpen, xa == xaInside:
			// not a commit boundary
		case xa == xaOnePhase:
			run.xa = false
			return false, g.fold()
		default:
			// The statement is its own transaction: it is checked against the
			// floors before it folds.
			if err := run.statement(s, e); err != nil {
				return false, err
			}
			return false, g.fold()
		}
		return false, run.statement(s, e)
	case *replication.ExecuteLoadQueryEvent:
		return false, s.flavor.errStatementChange()
	case *replication.GenericEvent:
		if isXAPrepare(ev) {
			// Committed while run.xa still marks the rows, which refuses them.
			full, err := g.commit(ctx, s, run)
			run.xa = false
			return full, err
		}
	case *replication.TableMapEvent:
		if s.flavor == flavorMariaDB {
			return false, g.hold(s, run, e, ev)
		}
	case *replication.RowsEvent:
		if s.flavor == flavorMariaDB {
			return false, g.hold(s, run, e.Table, ev)
		}
		// Records carry the committed-set cursor: resuming from it replays the
		// current (uncommitted-at-cursor-time) transaction in full.
		return run.pushRowsEvent(ctx, s, ev.Header.EventType, e, gtidCursor(g.committed))
	}
	return false, nil
}

// gtidBootstrap decodes the checkpointed floors, snapshots the resources without
// one, and captures the cycle's watermark afterwards. gtid_executed admits a
// transaction only once its engine commit is done, so every transaction in a
// bootstrap floor is visible to the snapshot opened after it; everything else is
// replayed by the stream.
func (s *Source) gtidBootstrap(ctx context.Context, run *cdcRun, cps map[string]filament.Checkpoint, bootstrap []string) (map[string]gomysql.GTIDSet, gomysql.GTIDSet, error) {
	floors, err := s.flavor.gtidFloors(cps)
	if err != nil {
		return nil, nil, err
	}
	if len(bootstrap) > 0 {
		var floor gomysql.GTIDSet
		capture := func(ctx context.Context) (err error) {
			floor, err = s.gtidExecuted(ctx)
			return err
		}
		if err := s.snapshotBootstrap(ctx, run, bootstrap, capture); err != nil {
			return nil, nil, err
		}
		for _, resource := range bootstrap {
			floors[resource] = floor
		}
	}
	watermark, err := s.gtidExecuted(ctx)
	if err != nil {
		return nil, nil, err
	}
	return floors, watermark, nil
}

// gtidCursor renders a GTID set as a ModeStream cursor value.
func gtidCursor(set gomysql.GTIDSet) string { return gtidCursorPrefix + set.String() }

// gtidFloors decodes each resource's checkpointed GTID cursor: the set of
// transactions already delivered to it.
func (f flavor) gtidFloors(cps map[string]filament.Checkpoint) (map[string]gomysql.GTIDSet, error) {
	floors := make(map[string]gomysql.GTIDSet, len(cps))
	for resource, cp := range cps {
		if cp == nil {
			continue
		}
		cursor, _, ok := checkpoint.ParseStream(cp)
		if !ok || !strings.HasPrefix(cursor, gtidCursorPrefix) {
			return nil, f.cdcErrorf("checkpoint for %q is not a gtid cursor", resource)
		}
		set, err := f.parseGTIDSet(strings.TrimPrefix(cursor, gtidCursorPrefix))
		if err != nil {
			return nil, f.cdcErrorf("parse gtid cursor %q: %w", cursor, err)
		}
		floors[resource] = set
	}
	return floors, nil
}

// oldestGTID picks the stream start across the run's resources: the floor
// contained by all the others (per-resource floors form a monotone chain, so a
// minimum exists; re-delivering from an older set is safe, skipping is not).
// Incomparable sets mean the checkpoints came from different streams — fail
// rather than guess.
func (f flavor) oldestGTID(floors map[string]gomysql.GTIDSet) (gomysql.GTIDSet, error) {
	var minSet gomysql.GTIDSet
	for _, set := range floors {
		switch {
		case minSet == nil:
			minSet = set
		case minSet.Contain(set):
			minSet = set
		case set.Contain(minSet):
			// keep minSet
		default:
			return nil, f.cdcErrorf("incomparable gtid cursors %q and %q (mixed streams?)", minSet.String(), set.String())
		}
	}
	return minSet, nil
}

// unionGTID returns the transactions in either a or b. Sets from one server
// form a chain, so one usually contains the other and is returned as is;
// otherwise the two are merged into a new set.
func (f flavor) unionGTID(a, b gomysql.GTIDSet) (gomysql.GTIDSet, error) {
	switch {
	case b == nil || a.Contain(b):
		return a, nil
	case b.Contain(a):
		return b, nil
	}
	merged := a.Clone()
	if err := f.mergeGTIDSet(merged, b); err != nil {
		return nil, f.cdcErrorf("merge gtid sets %q and %q: %w", a.String(), b.String(), err)
	}
	return merged, nil
}
