package postgres

// PostgreSQL change-data-capture uses a persistent logical replication slot and
// the built-in pgoutput plugin. A resource without a stream checkpoint is first
// read in full from a snapshot pinned by the slot; WAL is retained from the
// snapshot's consistent point while that scan runs. Each extraction then becomes
// a bounded catch-up cycle: it captures pg_current_wal_lsn(), replays committed
// changes from the oldest resource checkpoint through that watermark, emits a
// stream marker for every resource, and returns. The next engine cycle resumes
// from those markers without taking another snapshot.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/rowmodel"
)

const standbyStatusInterval = 10 * time.Second

// slotReleaseWait bounds how long a cycle waits for a peer to let go of the
// slot: the previous cycle's walsender still exiting after Close, or its
// pg_replication_slot_advance still decoding toward the acknowledged cursor.
const (
	slotReleaseWait = 10 * time.Second
	slotReleasePoll = 100 * time.Millisecond
)

// errSlotHeld marks a slot operation refused because another backend holds
// the slot right now; untilSlotReleased retries such operations.
var errSlotHeld = errors.New("slot is held by another backend")

// slotHeldByPeer reports whether a server error is PostgreSQL refusing to
// acquire an active slot (SQLSTATE 55006, object_in_use).
func slotHeldByPeer(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "55006"
}

// untilSlotReleased runs op until it stops reporting errSlotHeld or
// slotReleaseWait elapses, returning op's last error.
func untilSlotReleased(ctx context.Context, op func() error) error {
	deadline := time.Now().Add(slotReleaseWait)
	for {
		err := op()
		if !errors.Is(err, errSlotHeld) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(slotReleasePoll):
		}
	}
}

var replicationNameRE = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

func validReplicationName(name string) bool { return replicationNameRE.MatchString(name) }

// cdcRelation is one relation the stream describes, bound to the resource's
// schema: cols maps each schema field to its tuple column (-1 = not sent, so
// null), parsers read each field's text form, keys are the tuple columns of
// the primary key.
type cdcRelation struct {
	message *pglogrepl.RelationMessage
	tracked bool
	schema  rowmodel.Schema
	cols    []int
	parsers []func(arrowbatch.RowWriter, []byte) error
	keys    []int
	// drift says why the table's schema cannot be read from this layout. It
	// fails the first change that needs it, not one a baseline replaces.
	drift error
	// keyDrift says a key column changed, so not even a delete decodes.
	keyDrift bool
	// identity says the replica identity leaves out a key column, so a delete
	// or key change would arrive without the old key. Like drift, it fails the
	// first change a baseline does not replace.
	identity error
	// provisional marks a layout that no applied change was read from, so the
	// one that follows may differ.
	provisional bool
}

// cdcTable is one tracked resource: its primary key, catalog schema, and the row
// writer changes are appended into (opened on first use).
type cdcTable struct {
	// The copy can finish before WAL catches up. Before copyThrough (or
	// throughout an unfinished copy), an update may have no predecessor.
	anchorID    string
	copyThrough pglogrepl.LSN
	pks         []string
	schema      rowmodel.Schema
	writer      arrowbatch.RowWriter
}

type pgCDCRun struct {
	partialUpdates map[string]bool
	sink           arrowbatch.Inlet
	schema         string
	resources      []string
	tracked        map[string]*cdcTable
	relations      map[uint32]*cdcRelation
	seq            uint64
	emitted        int
	limit          int
	limited        bool
	inTxn          bool
	lastLSN        pglogrepl.LSN
	floors         map[string]cdcPosition
	// retains names the tables whose destination keeps its rows when a
	// baseline starts over. Before such a table's anchor its deletes still
	// apply, and nothing else does.
	retains map[string]bool
	// appends names the tables whose destination appends every change.
	appends map[string]bool
	// anchors are the snapshots continuous baselines start from. Below a
	// table's floor, what its snapshot does not see still applies.
	anchors map[string]pgSnapshot
	// xid is the open transaction's id.
	xid uint32
	// commitLSN is the open transaction's commit record position, from its
	// BEGIN. Floors compare it before a row's own position.
	commitLSN pglogrepl.LSN
	// unchecked are the tracked relations whose RELATION message arrived
	// since checkLeaves last ran.
	unchecked []*cdcRelation
}

// writer returns the resource's row writer, opening it on first use.
func (r *pgCDCRun) writer(resource string) (arrowbatch.RowWriter, error) {
	t := r.tracked[resource]
	if t.writer == nil {
		w, err := r.sink.Builder(resource, 0, t.schema)
		if err != nil {
			return nil, err
		}
		t.writer = w
	}
	return t.writer, nil
}

type replicationSlotState struct {
	start      pglogrepl.LSN
	snapshotID string
}

// ExtractChanges replays pgoutput row changes for the selected tables. The
// publication is created/expanded by default; set manage_publication=false when
// database administration owns it instead. A slot is never dropped automatically:
// its stable identity is what makes a later catch-up lossless.
//
//nolint:gocyclo,funlen // Complex replication protocol handling; refactor deferred.
func (s *Source) ExtractChanges(ctx context.Context, sink arrowbatch.Inlet, opts filament.ChangeExtractOpts) error {
	if s.pool == nil || s.dsn == "" {
		return fmt.Errorf("postgres source: extract changes before configure")
	}
	if len(opts.Resources) == 0 {
		return nil
	}
	tracked := make(map[string]*cdcTable, len(opts.Resources))
	for _, resource := range opts.Resources {
		schema, err := s.Schema(ctx, resource)
		if err != nil {
			return fmt.Errorf("postgres cdc: schema %q: %w", resource, err)
		}
		if len(schema.PrimaryKey) == 0 {
			return fmt.Errorf("postgres cdc: resource %q has no primary key", resource)
		}
		tracked[resource] = &cdcTable{pks: schema.PrimaryKey, schema: schema}
	}
	if err := s.ensurePublication(ctx, opts.Resources); err != nil {
		return err
	}
	run := &pgCDCRun{
		sink: sink, schema: s.schema, resources: opts.Resources, tracked: tracked,
		relations: map[uint32]*cdcRelation{}, limit: opts.Limit,
	}

	repl, err := s.replicationConn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = repl.Close(context.WithoutCancel(ctx)) }()

	slot, err := s.ensureReplicationSlot(ctx, repl, "EXPORT_SNAPSHOT")
	if err != nil {
		return err
	}
	start, seq, haveCheckpoint, err := startPostgresLSN(opts.Checkpoints)
	if err != nil {
		return err
	}
	if !haveCheckpoint {
		start = slot.start
	} else if start < slot.start {
		return fmt.Errorf("postgres cdc: checkpoint %s is older than slot %q confirmed position %s; WAL was consumed by another client", start, s.slotName, slot.start)
	}
	run.floors, err = postgresResourceFloors(opts.Checkpoints)
	if err != nil {
		return err
	}

	// A missing per-resource checkpoint means this resource has never completed
	// its bootstrap. Plan the scan before opening the pool-backed transaction so
	// max_conns=1 remains usable. The slot is already retaining every concurrent
	// change. A newly-created slot supplies the exact exported snapshot at its
	// consistent point; an existing slot (for example after an interrupted first
	// attempt) supplies the older replay position while a fresh snapshot is read.
	//
	// Under SnapshotNone no baseline is read: the resource's floor is the
	// slot's consistent point (new slot) or the current WAL position (existing
	// slot), and its stream starts there.
	bootstrapResources := resourcesWithoutCheckpoints(opts.Resources, opts.Checkpoints)
	var bootstrapShards []shard
	var bootstrapSnapshot *snapshot
	bootstrapFloor := slot.start
	switch {
	case len(bootstrapResources) == 0:
	case s.snapshotMode == filament.SnapshotNone:
		if slot.snapshotID == "" {
			bootstrapFloor, err = s.currentLSN(ctx)
			if err != nil {
				return err
			}
		}
		for _, resource := range bootstrapResources {
			run.floors[resource] = cdcPosition{commit: bootstrapFloor}
		}
	default:
		bootstrapShards, err = s.planShards(ctx, bootstrapResources, 1)
		if err != nil {
			return fmt.Errorf("postgres cdc: plan initial snapshot: %w", err)
		}
		if slot.snapshotID != "" {
			bootstrapSnapshot, err = s.importSnapshot(ctx, slot.snapshotID)
		} else {
			// Capture a conservative floor before opening the fresh snapshot.
			// Replaying a transaction that races this boundary is safe; choosing a
			// later floor could skip a transaction the snapshot cannot see.
			bootstrapFloor, err = s.currentLSN(ctx)
			if err != nil {
				return err
			}
			bootstrapSnapshot, err = s.openSnapshot(ctx)
		}
		if err != nil {
			return fmt.Errorf("postgres cdc: open initial snapshot: %w", err)
		}
		defer func() {
			if bootstrapSnapshot != nil {
				bootstrapSnapshot.close(context.WithoutCancel(ctx))
			}
		}()
		for _, resource := range bootstrapResources {
			run.floors[resource] = cdcPosition{commit: bootstrapFloor}
		}
	}

	// Complete the baseline before capturing its catch-up target. pg_current_wal_lsn
	// is not constrained by transaction snapshot visibility, so querying it through
	// the held snapshot transaction sees commits made while the scan ran without
	// requiring a second pool connection. Those commits are retained by the slot
	// and replayed in this same cycle.
	var watermark pglogrepl.LSN
	if bootstrapSnapshot != nil {
		if err := s.extractInitialSnapshot(ctx, run, bootstrapSnapshot.tx, bootstrapShards); err != nil {
			return err
		}
		watermark, err = currentLSNFrom(ctx, bootstrapSnapshot.tx)
		bootstrapSnapshot.close(context.WithoutCancel(ctx))
		bootstrapSnapshot = nil
	} else {
		watermark, err = s.currentLSN(ctx)
	}
	if err != nil {
		return err
	}
	if start > watermark {
		return fmt.Errorf("postgres cdc: checkpoint %s is ahead of server watermark %s (timeline changed?)", start, watermark)
	}

	if err := pglogrepl.StartReplication(ctx, repl, s.slotName, start, pglogrepl.StartReplicationOptions{
		PluginArgs: []string{"proto_version '1'", "publication_names '" + s.publication + "'"},
	}); err != nil {
		return fmt.Errorf("postgres cdc: start slot %q at %s: %w", s.slotName, start, err)
	}
	// Standby replies confirm the slot's own position, a no-op that keeps the
	// walsender satisfied. The slot advances in exactly one place,
	// AcknowledgeChanges, once the runner has proven the cursors durable.
	if err := pglogrepl.SendStandbyStatusUpdate(ctx, repl, pglogrepl.StandbyStatusUpdate{WALWritePosition: slot.start}); err != nil {
		return fmt.Errorf("postgres cdc: acknowledge start %s: %w", start, err)
	}

	run.seq = seq
	if start >= watermark {
		return run.pushStreamMarks(start)
	}

	nextStatus := time.Now().Add(standbyStatusInterval)
	for {
		receiveCtx, cancel := context.WithDeadline(ctx, nextStatus)
		raw, recvErr := repl.ReceiveMessage(receiveCtx)
		cancel()
		if recvErr != nil {
			if pgconn.Timeout(recvErr) {
				if err := pglogrepl.SendStandbyStatusUpdate(ctx, repl, pglogrepl.StandbyStatusUpdate{WALWritePosition: slot.start}); err != nil {
					return fmt.Errorf("postgres cdc: standby status: %w", err)
				}
				nextStatus = time.Now().Add(standbyStatusInterval)
				continue
			}
			return fmt.Errorf("postgres cdc: receive WAL at %s: %w", run.lastLSN, recvErr)
		}
		switch msg := raw.(type) {
		case *pgproto3.ErrorResponse:
			return fmt.Errorf("postgres cdc: WAL stream: %w", pgconn.ErrorResponseToPgError(msg))
		case *pgproto3.CopyData:
			if len(msg.Data) == 0 {
				continue
			}
			switch msg.Data[0] {
			case pglogrepl.PrimaryKeepaliveMessageByteID:
				keepalive, err := pglogrepl.ParsePrimaryKeepaliveMessage(msg.Data[1:])
				if err != nil {
					return fmt.Errorf("postgres cdc: keepalive: %w", err)
				}
				if keepalive.ReplyRequested {
					if err := pglogrepl.SendStandbyStatusUpdate(ctx, repl, pglogrepl.StandbyStatusUpdate{WALWritePosition: slot.start}); err != nil {
						return fmt.Errorf("postgres cdc: keepalive reply: %w", err)
					}
					nextStatus = time.Now().Add(standbyStatusInterval)
				}
				if !run.inTxn && keepalive.ServerWALEnd >= watermark {
					mark := maxLSN(watermark, run.lastLSN)
					return run.pushStreamMarks(mark)
				}
			case pglogrepl.XLogDataByteID:
				xld, err := pglogrepl.ParseXLogData(msg.Data[1:])
				if err != nil {
					return fmt.Errorf("postgres cdc: xlog data: %w", err)
				}
				run.lastLSN = xld.WALStart
				committed, err := run.process(xld.WALData, xld.WALStart)
				if err != nil {
					return err
				}
				if err := run.checkLeaves(ctx, s.streamIdentityRefusal); err != nil {
					return err
				}
				if committed != 0 {
					run.lastLSN = committed
				}
				if run.limited && committed != 0 {
					return run.pushStreamMarks(committed)
				}
				if committed >= watermark {
					return run.pushStreamMarks(committed)
				}
			}
		}
	}
}

func (s *Source) ensurePublication(ctx context.Context, resources []string) error {
	var walLevel string
	if err := s.pool.QueryRow(ctx, "SHOW wal_level").Scan(&walLevel); err != nil {
		return fmt.Errorf("postgres cdc: read wal_level: %w", err)
	}
	if walLevel != "logical" {
		return fmt.Errorf("postgres cdc: wal_level is %q, want logical", walLevel)
	}
	if err := s.checkReplicaIdentities(ctx, resources); err != nil {
		return err
	}

	var exists, allTables, inserts, updates, deletes bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_publication WHERE pubname=$1),
		COALESCE((SELECT puballtables FROM pg_publication WHERE pubname=$1), false),
		COALESCE((SELECT pubinsert FROM pg_publication WHERE pubname=$1), false),
		COALESCE((SELECT pubupdate FROM pg_publication WHERE pubname=$1), false),
		COALESCE((SELECT pubdelete FROM pg_publication WHERE pubname=$1), false)`, s.publication).
		Scan(&exists, &allTables, &inserts, &updates, &deletes)
	if err != nil {
		return fmt.Errorf("postgres cdc: inspect publication %q: %w", s.publication, err)
	}
	columnLists, err := s.publicationColumnLists(ctx, resources)
	if err != nil {
		return err
	}
	version, err := s.serverVersion(ctx)
	if err != nil {
		return err
	}
	if !exists {
		if !s.managePublication {
			return fmt.Errorf("postgres cdc: publication %q does not exist", s.publication)
		}
		clauses := make([]string, len(resources))
		for i, resource := range resources {
			clauses[i] = s.publicationTableClause(resource, columnLists[resource])
		}
		stmt := "CREATE PUBLICATION " + pgx.Identifier{s.publication}.Sanitize() + " FOR TABLE " + strings.Join(clauses, ", ") + " WITH (" + publicationOptions(version) + ")"
		if _, err := s.pool.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("postgres cdc: create publication %q: %w", s.publication, err)
		}
		return nil
	}
	if !inserts || !updates || !deletes {
		if !s.managePublication {
			return fmt.Errorf("postgres cdc: publication %q must publish inserts, updates, and deletes", s.publication)
		}
		stmt := "ALTER PUBLICATION " + pgx.Identifier{s.publication}.Sanitize() + " SET (publish = 'insert, update, delete')"
		if _, err := s.pool.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("postgres cdc: configure publication operations: %w", err)
		}
	}
	if err := s.ensurePartitionRoots(ctx, resources, version); err != nil {
		return err
	}
	if allTables {
		return nil
	}

	published, err := s.publishedTables(ctx)
	if err != nil {
		return err
	}
	var missing, replace, retired []string
	for _, resource := range resources {
		entry, ok := published[resource]
		if !ok {
			missing = append(missing, s.publicationTableClause(resource, columnLists[resource]))
			continue
		}
		needsReplace, err := s.reconcilePublishedColumns(resource, columnLists[resource], entry)
		if err != nil {
			return err
		}
		if needsReplace {
			replace = append(replace, resource)
		}
	}
	for table := range published {
		if !slices.Contains(resources, table) {
			retired = append(retired, table)
		}
	}
	if len(missing) == 0 && len(replace) == 0 && (len(retired) == 0 || !s.managePublication) {
		return nil
	}
	if !s.managePublication {
		return fmt.Errorf("postgres cdc: publication %q is missing selected tables: %s", s.publication, strings.Join(missing, ", "))
	}
	return s.applyPublicationTables(ctx, replace, retired, missing, columnLists)
}

// publish_via_partition_root names a partitioned table's changes after the
// table, not the leaf partition they landed in. Partitioned tables join
// publications from Postgres 13, which is also where the option starts.
const partitionRootVersion = 130000

// publicationOptions renders the WITH options of a managed publication.
func publicationOptions(version int) string {
	if version < partitionRootVersion {
		return "publish = 'insert, update, delete'"
	}
	return "publish = 'insert, update, delete', publish_via_partition_root = true"
}

// ensurePartitionRoots turns publish_via_partition_root on. An administrator's
// publication without it is rejected only when a selected table is
// partitioned, since its changes would arrive under leaf names the stream
// does not track.
func (s *Source) ensurePartitionRoots(ctx context.Context, resources []string, version int) error {
	if version < partitionRootVersion {
		return nil
	}
	var viaRoot bool
	if err := s.pool.QueryRow(ctx, `SELECT pubviaroot FROM pg_publication WHERE pubname=$1`, s.publication).Scan(&viaRoot); err != nil {
		return fmt.Errorf("postgres cdc: inspect publication %q: %w", s.publication, err)
	}
	if viaRoot {
		return nil
	}
	if s.managePublication {
		stmt := "ALTER PUBLICATION " + pgx.Identifier{s.publication}.Sanitize() + " SET (publish_via_partition_root = true)"
		if _, err := s.pool.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("postgres cdc: publish partitioned tables via their root: %w", err)
		}
		return nil
	}
	for _, resource := range resources {
		_, partitioned, err := s.leaves(ctx, resource)
		if err != nil {
			return err
		}
		if partitioned {
			return fmt.Errorf("postgres cdc: publication %q must set publish_via_partition_root to stream partitioned table %s", s.publication, resource)
		}
	}
	return nil
}

// applyPublicationTables rewrites the listed tables' column lists, drops the
// tables the stream no longer selects and adds the missing clauses in one
// transaction, so a commit between the drop and the add is never decoded
// against a publication that lacks the table.
func (s *Source) applyPublicationTables(ctx context.Context, replace, retired, missing []string, columnLists map[string][]string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("postgres cdc: update publication: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	for _, resource := range replace {
		stmt := "ALTER PUBLICATION " + pgx.Identifier{s.publication}.Sanitize() + " DROP TABLE " + pgx.Identifier{s.schema, resource}.Sanitize()
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("postgres cdc: reset publication columns for %s: %w", resource, err)
		}
		missing = append(missing, s.publicationTableClause(resource, columnLists[resource]))
	}
	for _, resource := range retired {
		stmt := "ALTER PUBLICATION " + pgx.Identifier{s.publication}.Sanitize() + " DROP TABLE " + pgx.Identifier{s.schema, resource}.Sanitize()
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("postgres cdc: drop retired publication table %s: %w", resource, err)
		}
	}
	if len(missing) > 0 {
		stmt := "ALTER PUBLICATION " + pgx.Identifier{s.publication}.Sanitize() + " ADD TABLE " + strings.Join(missing, ", ")
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("postgres cdc: add publication tables: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("postgres cdc: update publication: %w", err)
	}
	return nil
}

// reconcilePublishedColumns reports whether a published table's column list
// must be rewritten to the one this run wants. A managed publication belongs
// to this stream alone, so its lists are exactly the selection. An unmanaged
// one is never rewritten and must already publish every column the run reads.
func (s *Source) reconcilePublishedColumns(resource string, desired []string, entry publishedTable) (bool, error) {
	if !s.managePublication {
		return false, s.checkPublishedColumns(resource, entry)
	}
	return entry.filtered != (desired != nil) || !sameColumnSet(entry.columns, desired), nil
}

// checkPublishedColumns rejects a publication column list that would hide a
// column this run reads. The decoder would otherwise null the unpublished
// columns.
func (s *Source) checkPublishedColumns(resource string, entry publishedTable) error {
	if !entry.filtered {
		return nil
	}
	selected, ok := s.selected[resource]
	if !ok {
		return fmt.Errorf("postgres cdc: publication %q limits the columns of %s; select the published columns or publish every column", s.publication, resource)
	}
	if !subsetOf(selected, entry.columns) {
		return fmt.Errorf("postgres cdc: publication %q does not publish every selected column of %s", s.publication, resource)
	}
	return nil
}

// publicationColumnLists returns the column list each selected table publishes
// with, or nil for every column. A publication column list needs Postgres 15
// and must cover the table's replica identity, or Postgres rejects the
// application's own updates and deletes. A table with REPLICA IDENTITY FULL,
// or an identity index the selection does not cover, publishes every column
// and the decoder drops the unselected ones.
func (s *Source) publicationColumnLists(ctx context.Context, resources []string) (map[string][]string, error) {
	lists := make(map[string][]string, len(s.selected))
	if len(s.selected) == 0 || !s.managePublication {
		return lists, nil
	}
	version, err := s.serverVersion(ctx)
	if err != nil {
		return nil, err
	}
	if version < 150000 {
		return lists, nil
	}
	for _, resource := range resources {
		selected, ok := s.selected[resource]
		if !ok {
			continue
		}
		covered, err := s.identityCovered(ctx, resource, selected)
		if err != nil {
			return nil, err
		}
		if !covered {
			continue
		}
		lists[resource] = selected
	}
	return lists, nil
}

// identityCovered reports whether a column list of selected covers the
// replica identity of every heap the table's changes come from: the table
// itself, or each leaf partition, whose own identity applies even when the
// stream publishes through the partitioned root.
func (s *Source) identityCovered(ctx context.Context, resource string, selected []string) (bool, error) {
	identities, err := s.replicaIdentities(ctx, s.pool, resource)
	if err != nil {
		return false, err
	}
	for _, id := range identities {
		if id.partitioned {
			continue
		}
		if id.kind == "f" || (id.kind == "i" && !subsetOf(id.columns, selected)) {
			return false, nil
		}
	}
	return true, nil
}

// identityFix is how to give a table a replica identity that logs its key.
const identityFix = "set REPLICA IDENTITY DEFAULT, FULL, or USING INDEX on a unique index with every primary-key column as a key column, not an INCLUDE column"

// checkReplicaIdentities refuses a table without a replica identity, whose
// updates and deletes Postgres rejects once it is published, and one whose
// replica identity index leaves out a primary-key column. Postgres logs the old
// row of an update or delete as the identity columns alone, so a delete would
// reach the stream with no key to delete by, and a key change that keeps the
// identity would log no old key.
// Each leaf partition's identity is checked, and so is the partitioned table's
// index, which names the key columns the stream is told about. A partitioned
// table may have REPLICA IDENTITY NOTHING, since its leaves log the rows.
func (s *Source) checkReplicaIdentities(ctx context.Context, resources []string) error {
	for _, resource := range resources {
		refusal, err := s.identityRefusal(ctx, s.pool, resource, false)
		if err != nil {
			return err
		}
		if refusal != nil {
			return refusal
		}
	}
	return nil
}

// identityRefusal returns why the replica identities of resource, or of one of
// its leaf partitions, cannot carry its key, or nil when they can. err reports
// a failed catalog read, made through catalog. A running stream refuses only an
// identity index that leaves out a key column. A relation left with no replica
// identity still logs its inserts, and Postgres rejects its updates and deletes.
func (s *Source) identityRefusal(ctx context.Context, catalog catalogQuerier, resource string, streaming bool) (refusal, err error) {
	pks, err := primaryKeyIn(ctx, catalog, s.schema, resource)
	if err != nil {
		return nil, fmt.Errorf("postgres cdc: primary key of %s: %w", resource, err)
	}
	if len(pks) == 0 {
		return nil, nil
	}
	identities, err := s.replicaIdentities(ctx, catalog, resource)
	if err != nil {
		return nil, err
	}
	for _, id := range identities {
		table := s.schema + "." + resource
		if !id.root {
			table = "partition " + id.namespace + "." + id.relation + " of " + table
		}
		// A stream reads the identity a relation has now. The one a change
		// was logged under can differ, which the docs cover.
		if id.kind == "n" && !id.partitioned && !streaming {
			return fmt.Errorf("postgres cdc: %s has REPLICA IDENTITY NOTHING, so Postgres would reject its updates and deletes once it is published; %s", table, identityFix), nil
		}
		if id.kind != "i" {
			continue
		}
		if id.index == "" && streaming {
			continue
		}
		if id.index == "" {
			return fmt.Errorf("postgres cdc: replica identity index of %s was dropped, which leaves it no replica identity; %s", table, identityFix), nil
		}
		for _, pk := range pks {
			if slices.Contains(id.columns, pk.name) {
				continue
			}
			return fmt.Errorf("postgres cdc: replica identity index %q of %s leaves out primary-key column %q, so a delete would reach the stream without its key; %s", id.index, table, pk.name, identityFix), nil
		}
	}
	return nil, nil
}

// streamIdentityRefusal is identityRefusal for a running stream that reads the
// catalog through the pool.
func (s *Source) streamIdentityRefusal(ctx context.Context, resource string) (refusal, err error) {
	return s.identityRefusal(ctx, s.pool, resource, true)
}

// catalogQuerier runs a catalog query: the pool, or a connection of its own
// while the pool may be held.
type catalogQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// catalogConn opens a connection outside the pool, configured as the pool's
// are, for a catalog read that must not wait on it.
func (s *Source) catalogConn(ctx context.Context) (*pgx.Conn, error) {
	conn, err := pgx.ConnectConfig(ctx, s.pool.Config().ConnConfig)
	if err != nil {
		return nil, fmt.Errorf("postgres cdc: connect for a catalog read: %w", err)
	}
	return conn, nil
}

// replicaIdentity is the replica identity of one relation a table's changes
// come from.
type replicaIdentity struct {
	// root marks the table itself. A leaf partition can be in another schema,
	// under the same name as its root.
	root                bool
	namespace, relation string
	// partitioned marks a partitioned table, which stores no rows. Its leaf
	// partitions log their changes under their own identities.
	partitioned bool
	// kind is relreplident: d (primary key), n (nothing), f (full) or i (index).
	kind string
	// index and columns name the identity index of kind i, empty once it is
	// dropped, and its key columns, in order. Postgres neither logs its INCLUDE
	// columns in an old row nor requires a publication's column list to cover
	// them.
	index   string
	columns []string
}

// replicaIdentities returns the replica identity of the table and, when it is
// partitioned, of each leaf partition. It walks pg_inherits from a partitioned
// table, whose children are all partitions, rather than call pg_partition_tree,
// so that a plain table is checked on servers before PostgreSQL 12 too.
func (s *Source) replicaIdentities(ctx context.Context, catalog catalogQuerier, resource string) ([]replicaIdentity, error) {
	rows, err := catalog.Query(ctx, `WITH RECURSIVE tree(oid, root) AS (
			SELECT c.oid, true
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2
			UNION ALL
			SELECT h.inhrelid, false
			FROM tree t
			JOIN pg_class p ON p.oid = t.oid AND p.relkind = 'p'
			JOIN pg_inherits h ON h.inhparent = t.oid
		)
		SELECT t.root, ln.nspname, l.relname, l.relkind = 'p', l.relreplident::text, COALESCE(ri.relname, ''), ARRAY(
			SELECT a.attname
			FROM unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord)
			JOIN pg_attribute a ON a.attrelid = l.oid AND a.attnum = k.attnum
			WHERE k.ord <= `+keyColumnCount+`
			ORDER BY k.ord)::text[]
		FROM tree t
		JOIN pg_class l ON l.oid = t.oid
		JOIN pg_namespace ln ON ln.oid = l.relnamespace
		LEFT JOIN pg_index i ON i.indrelid = l.oid AND i.indisreplident
		LEFT JOIN pg_class ri ON ri.oid = i.indexrelid
		WHERE t.root OR l.relkind <> 'p'`, s.schema, resource)
	if err != nil {
		return nil, fmt.Errorf("postgres cdc: replica identity of %s: %w", resource, err)
	}
	defer rows.Close()
	var identities []replicaIdentity
	for rows.Next() {
		var id replicaIdentity
		if err := rows.Scan(&id.root, &id.namespace, &id.relation, &id.partitioned, &id.kind, &id.index, &id.columns); err != nil {
			return nil, fmt.Errorf("postgres cdc: replica identity of %s: %w", resource, err)
		}
		identities = append(identities, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres cdc: replica identity of %s: %w", resource, err)
	}
	return identities, nil
}

func (s *Source) serverVersion(ctx context.Context) (int, error) {
	var raw string
	if err := s.pool.QueryRow(ctx, "SHOW server_version_num").Scan(&raw); err != nil {
		return 0, fmt.Errorf("postgres cdc: read server version: %w", err)
	}
	version, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("postgres cdc: parse server version %q: %w", raw, err)
	}
	return version, nil
}

// publicationTableClause renders one table for CREATE or ALTER PUBLICATION,
// with its column list when it publishes a subset.
func (s *Source) publicationTableClause(resource string, columns []string) string {
	clause := pgx.Identifier{s.schema, resource}.Sanitize()
	if len(columns) == 0 {
		return clause
	}
	names := make([]string, len(columns))
	for i, name := range columns {
		names[i] = pgx.Identifier{name}.Sanitize()
	}
	return clause + " (" + strings.Join(names, ", ") + ")"
}

// publishedTable is one table of the publication: whether it carries a column
// list and, when it does, the published columns.
type publishedTable struct {
	filtered bool
	columns  []string
}

func (s *Source) publishedTables(ctx context.Context) (map[string]publishedTable, error) {
	version, err := s.serverVersion(ctx)
	if err != nil {
		return nil, err
	}
	query := `SELECT tablename, false, NULL::text[] FROM pg_publication_tables WHERE pubname=$1 AND schemaname=$2`
	if version >= 150000 {
		query = `SELECT pt.tablename, pr.prattrs IS NOT NULL, pt.attnames::text[]
FROM pg_publication_tables pt
JOIN pg_publication p ON p.pubname = pt.pubname
JOIN pg_namespace n ON n.nspname = pt.schemaname
JOIN pg_class c ON c.relnamespace = n.oid AND c.relname = pt.tablename
LEFT JOIN pg_publication_rel pr ON pr.prpubid = p.oid AND pr.prrelid = c.oid
WHERE pt.pubname=$1 AND pt.schemaname=$2`
	}
	rows, err := s.pool.Query(ctx, query, s.publication, s.schema)
	if err != nil {
		return nil, fmt.Errorf("postgres cdc: publication tables: %w", err)
	}
	defer rows.Close()
	published := map[string]publishedTable{}
	for rows.Next() {
		var table string
		var entry publishedTable
		if err := rows.Scan(&table, &entry.filtered, &entry.columns); err != nil {
			return nil, err
		}
		if !entry.filtered {
			entry.columns = nil
		}
		published[table] = entry
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres cdc: publication tables: %w", err)
	}
	return published, nil
}

func sameColumnSet(a, b []string) bool {
	return len(a) == len(b) && subsetOf(a, b)
}

func subsetOf(inner, outer []string) bool {
	for _, name := range inner {
		if !slices.Contains(outer, name) {
			return false
		}
	}
	return true
}

func (s *Source) replicationConn(ctx context.Context) (*pgconn.PgConn, error) {
	cfg, err := pgconn.ParseConfig(s.dsn)
	if err != nil {
		return nil, fmt.Errorf("postgres cdc: parse replication dsn: %w", err)
	}
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = map[string]string{}
	}
	if s.tunnel != nil {
		cfg.DialFunc = s.tunnel.DialContext
		cfg.LookupFunc = s.tunnel.LookupHost
	}
	cfg.RuntimeParams["replication"] = "database"
	// pgoutput renders tuples with the walsender's output functions; the parsers
	// in types.go read ISO dates and hex bytea, so pin both for the session.
	cfg.RuntimeParams["DateStyle"] = "ISO, MDY"
	cfg.RuntimeParams["bytea_output"] = "hex"
	conn, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("postgres cdc: connect replication protocol: %w", err)
	}
	return conn, nil
}

// ensureReplicationSlot returns the pipeline's slot, created if it is missing.
// snapshot says what a new slot does with its snapshot.
func (s *Source) ensureReplicationSlot(ctx context.Context, conn *pgconn.PgConn, snapshot string) (replicationSlotState, error) {
	var plugin, database string
	var confirmed, restart *string
	err := untilSlotReleased(ctx, func() error {
		var active bool
		err := s.pool.QueryRow(ctx, `SELECT plugin, database, active, confirmed_flush_lsn::text, restart_lsn::text
			FROM pg_replication_slots WHERE slot_name=$1`, s.slotName).Scan(&plugin, &database, &active, &confirmed, &restart)
		if err != nil {
			return err
		}
		if active {
			return fmt.Errorf("postgres cdc: slot %q is already active; use a unique slot per pipeline (%w)", s.slotName, errSlotHeld)
		}
		return nil
	})
	if errors.Is(err, errSlotHeld) {
		return replicationSlotState{}, err
	}
	if err != nil && err != pgx.ErrNoRows {
		return replicationSlotState{}, fmt.Errorf("postgres cdc: inspect slot %q: %w", s.slotName, err)
	}
	if err == pgx.ErrNoRows {
		created, err := pglogrepl.CreateReplicationSlot(ctx, conn, s.slotName, "pgoutput", pglogrepl.CreateReplicationSlotOptions{SnapshotAction: snapshot})
		if err != nil {
			return replicationSlotState{}, fmt.Errorf("postgres cdc: create slot %q: %w", s.slotName, err)
		}
		lsn, err := pglogrepl.ParseLSN(created.ConsistentPoint)
		if err != nil {
			return replicationSlotState{}, fmt.Errorf("postgres cdc: slot consistent point %q: %w", created.ConsistentPoint, err)
		}
		return replicationSlotState{start: lsn, snapshotID: created.SnapshotName}, nil
	}
	if plugin != "pgoutput" {
		return replicationSlotState{}, fmt.Errorf("postgres cdc: slot %q uses plugin %q, want pgoutput", s.slotName, plugin)
	}
	var currentDB string
	if err := s.pool.QueryRow(ctx, "SELECT current_database()").Scan(&currentDB); err != nil {
		return replicationSlotState{}, err
	}
	if database != currentDB {
		return replicationSlotState{}, fmt.Errorf("postgres cdc: slot %q belongs to database %q, want %q", s.slotName, database, currentDB)
	}
	position := confirmed
	if position == nil || *position == "" {
		position = restart
	}
	if position == nil || *position == "" {
		return replicationSlotState{}, fmt.Errorf("postgres cdc: slot %q has no restart position", s.slotName)
	}
	lsn, err := pglogrepl.ParseLSN(*position)
	if err != nil {
		return replicationSlotState{}, fmt.Errorf("postgres cdc: slot position %q: %w", *position, err)
	}
	return replicationSlotState{start: lsn}, nil
}

// AcknowledgeChanges advances the logical slot to the oldest checkpoint the
// runner has verified durable after sink commit. ExtractChanges cannot do this
// itself: at extraction return time the sink and tracker may still fail. The
// standby replies sent while streaming only confirm a flush position; advancing
// decodes the retained WAL so restart_lsn moves and the server can recycle it.
func (s *Source) AcknowledgeChanges(ctx context.Context, checkpoints map[string]filament.Checkpoint) error {
	target, _, found, err := startPostgresLSN(checkpoints)
	if err != nil || !found {
		return err
	}
	// GREATEST keeps the call monotonic: a target behind confirmed_flush_lsn
	// is a no-op rather than an error.
	err = untilSlotReleased(ctx, func() error {
		var endLSN string
		err := s.pool.QueryRow(ctx, `SELECT (pg_replication_slot_advance(slot_name, GREATEST(confirmed_flush_lsn, $2::pg_lsn))).end_lsn::text
			FROM pg_replication_slots WHERE slot_name=$1`, s.slotName, target.String()).Scan(&endLSN)
		if slotHeldByPeer(err) {
			return fmt.Errorf("%w: %w", errSlotHeld, err)
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("postgres cdc: advance slot %q to %s: %w", s.slotName, target, err)
	}
	return nil
}

// importSnapshot opens a read-only transaction over the snapshot exported by
// CREATE_REPLICATION_SLOT. The replication connection remains open until this
// transaction is closed, as PostgreSQL requires for exported snapshots.
func (s *Source) importSnapshot(ctx context.Context, id string) (*snapshot, error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire snapshot conn: %w", err)
	}
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		conn.Release()
		return nil, fmt.Errorf("begin snapshot tx: %w", err)
	}
	if _, err := tx.Exec(ctx, "SET TRANSACTION SNAPSHOT "+quoteLiteral(id)); err != nil {
		_ = tx.Rollback(ctx)
		conn.Release()
		return nil, fmt.Errorf("import slot snapshot: %w", err)
	}
	return &snapshot{conn: conn, tx: tx, id: id}, nil
}

// extractInitialSnapshot emits every row for resources that do not yet have a
// durable stream checkpoint. Snapshot rows are inserts, which the CDC merge
// policy applies idempotently on retry. Limit deliberately does not apply: a
// partial snapshot followed by an advanced LSN would permanently skip rows.
func (s *Source) extractInitialSnapshot(ctx context.Context, run *pgCDCRun, tx pgx.Tx, shards []shard) error {
	for _, sh := range shards {
		w, err := run.writer(sh.table)
		if err == nil {
			_, err = s.readBlocks(ctx, w, tx, sh, "", nil, rowmodel.Meta{}, 0)
		}
		if err != nil {
			return fmt.Errorf("postgres cdc: initial snapshot %q: %w", sh.table, err)
		}
	}
	return nil
}

func resourcesWithoutCheckpoints(resources []string, cps map[string]filament.Checkpoint) []string {
	missing := make([]string, 0, len(resources))
	for _, resource := range resources {
		if cps == nil || cps[resource] == nil {
			missing = append(missing, resource)
		}
	}
	return missing
}

func (s *Source) currentLSN(ctx context.Context) (pglogrepl.LSN, error) {
	return currentLSNFrom(ctx, s.pool)
}

type rowQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func currentLSNFrom(ctx context.Context, q rowQuerier) (pglogrepl.LSN, error) {
	var raw string
	if err := q.QueryRow(ctx, "SELECT pg_current_wal_lsn()::text").Scan(&raw); err != nil {
		return 0, fmt.Errorf("postgres cdc: current WAL position: %w", err)
	}
	lsn, err := pglogrepl.ParseLSN(raw)
	if err != nil {
		return 0, fmt.Errorf("postgres cdc: current WAL position %q: %w", raw, err)
	}
	return lsn, nil
}

func startPostgresLSN(cps map[string]filament.Checkpoint) (pglogrepl.LSN, uint64, bool, error) {
	var start pglogrepl.LSN
	var maxSeq uint64
	found := false
	for resource, cp := range cps {
		if cp == nil {
			continue
		}
		raw, seq, ok := checkpoint.ParseStream(cp)
		if !ok {
			return 0, 0, false, fmt.Errorf("postgres cdc: checkpoint for %q is not a stream cursor", resource)
		}
		pos, err := parseCDCPosition(raw)
		if err != nil {
			return 0, 0, false, fmt.Errorf("postgres cdc: checkpoint for %q has invalid LSN %q: %w", resource, raw, err)
		}
		if !found || pos.commit < start {
			start = pos.commit
			found = true
		}
		if seq > maxSeq {
			maxSeq = seq
		}
	}
	return start, maxSeq, found, nil
}

func postgresResourceFloors(cps map[string]filament.Checkpoint) (map[string]cdcPosition, error) {
	floors := make(map[string]cdcPosition, len(cps))
	for resource, cp := range cps {
		if cp == nil {
			continue
		}
		raw, _, ok := checkpoint.ParseStream(cp)
		if !ok {
			return nil, fmt.Errorf("postgres cdc: checkpoint for %q is not a stream cursor", resource)
		}
		pos, err := parseCDCPosition(raw)
		if err != nil {
			return nil, fmt.Errorf("postgres cdc: checkpoint for %q has invalid LSN %q: %w", resource, raw, err)
		}
		floors[resource] = pos
	}
	return floors, nil
}

// cdcPosition places a change in the order pgoutput sends it: by the commit
// LSN of its transaction, then by its own LSN. A transaction arrives whole
// once it commits, so a change's own LSN can sit below a position an earlier
// cycle already passed, while its commit LSN cannot. A plain LSN (a stream
// mark, a bootstrap floor, or a row cursor from before this format) has no
// change part, so it comes before every change of a transaction that commits
// at or after it.
type cdcPosition struct {
	commit, change pglogrepl.LSN
}

func (p cdcPosition) String() string { return p.change.String() + "@" + p.commit.String() }

func (p cdcPosition) before(q cdcPosition) bool {
	return p.commit < q.commit || p.commit == q.commit && p.change < q.change
}

func parseCDCPosition(raw string) (cdcPosition, error) {
	change, commit, ok := strings.Cut(raw, "@")
	if !ok {
		lsn, err := pglogrepl.ParseLSN(raw)
		return cdcPosition{commit: lsn}, err
	}
	var p cdcPosition
	var err error
	if p.commit, err = pglogrepl.ParseLSN(commit); err != nil {
		return cdcPosition{}, err
	}
	if p.change, err = pglogrepl.ParseLSN(change); err != nil {
		return cdcPosition{}, err
	}
	return p, nil
}

func (r *pgCDCRun) process(data []byte, walStart pglogrepl.LSN) (pglogrepl.LSN, error) {
	msg, err := pglogrepl.Parse(data)
	if err != nil {
		return 0, fmt.Errorf("postgres cdc: decode pgoutput at %s: %w", walStart, err)
	}
	return r.processMessage(msg, walStart)
}

func (r *pgCDCRun) processMessage(msg pglogrepl.Message, walStart pglogrepl.LSN) (pglogrepl.LSN, error) {
	switch msg := msg.(type) {
	case *pglogrepl.BeginMessage:
		r.inTxn = true
		r.commitLSN = msg.FinalLSN
		r.xid = msg.Xid
	case *pglogrepl.CommitMessage:
		r.inTxn = false
		r.commitLSN = 0
		return msg.TransactionEndLSN, nil
	case *pglogrepl.RelationMessage:
		r.rememberRelation(msg)
	case *pglogrepl.InsertMessage:
		rel, ok := r.relation(msg.RelationID)
		if !ok {
			return 0, nil
		}
		if err := r.push(rel, msg.Tuple, nil, rowmodel.OpInsert, walStart); err != nil {
			return 0, err
		}
	case *pglogrepl.UpdateMessage:
		if err := r.update(msg, walStart); err != nil {
			return 0, err
		}
	case *pglogrepl.DeleteMessage:
		rel, ok := r.relation(msg.RelationID)
		if !ok {
			return 0, nil
		}
		if err := r.push(rel, msg.OldTuple, nil, rowmodel.OpDelete, walStart); err != nil {
			return 0, err
		}
	case *pglogrepl.TruncateMessage:
		// A truncate below a table's floor is skipped, even when the destination
		// keeps its rows. The resync that recovers from a truncate has to read
		// past it, after the operator emptied the destination.
		for _, id := range msg.RelationIDs {
			if rel, ok := r.relations[id]; ok && rel.tracked && r.pastFloor(rel.message.RelationName, r.floorPosition(walStart)) {
				return 0, fmt.Errorf("postgres cdc: TRUNCATE of %s.%s cannot be represented as row deletes", rel.message.Namespace, rel.message.RelationName)
			}
		}
	}
	return 0, nil
}

// update applies an update. A key change is the delete of the old row and the
// insert of the new one.
func (r *pgCDCRun) update(msg *pglogrepl.UpdateMessage, walStart pglogrepl.LSN) error {
	rel, ok := r.relation(msg.RelationID)
	if !ok {
		return nil
	}
	op := rowmodel.OpUpdate
	if i := rel.missingKey(msg.OldTuple); i >= 0 {
		// Without the old key the update may have moved its row. Only a
		// baseline that replaces the row reads past it.
		if r.pastFloor(rel.message.RelationName, r.floorPosition(walStart)) {
			return rel.keyNotLogged(i)
		}
		return nil
	}
	// K carries identity columns only. Nulls outside the key are
	// placeholders and must never stand in for unchanged values.
	var fallback *pglogrepl.TupleData
	if msg.OldTupleType == pglogrepl.UpdateMessageTupleTypeOld {
		fallback = msg.OldTuple
	}
	if msg.OldTuple != nil {
		// A key change is a delete of the old row and an insert of the new one.
		oldKey, err := rel.keyOf(msg.OldTuple)
		if err != nil {
			return err
		}
		newKey, err := rel.keyOf(msg.NewTuple)
		if err != nil {
			return err
		}
		if !slices.Equal(oldKey, newKey) {
			// The insert cannot inherit from the new key. Fail before
			// emitting the delete, unless this change is baseline-covered.
			// A refused layout or identity is the reason push reports.
			if rel.drift == nil && rel.identity == nil && r.pastFloor(rel.message.RelationName, r.floorPosition(walStart)) {
				for _, i := range rel.cols {
					if i >= 0 && msg.NewTuple.Columns[i].DataType == pglogrepl.TupleDataTypeToast && !materialized(fallback, i) {
						return rel.missingToast(i, walStart)
					}
				}
			}
			if err := r.push(rel, msg.OldTuple, nil, rowmodel.OpDelete, walStart); err != nil {
				return err
			}
			op = rowmodel.OpInsert
		}
	}
	if err := r.push(rel, msg.NewTuple, fallback, op, walStart); err != nil {
		return err
	}
	return nil
}

func (r *pgCDCRun) rememberRelation(msg *pglogrepl.RelationMessage) {
	rel := &cdcRelation{message: msg}
	t, tracked := r.tracked[msg.RelationName]
	rel.tracked = tracked && msg.Namespace == r.schema
	if rel.tracked {
		rel.schema = t.schema
		// A bounded run reads a column its WAL lacks as null.
		if r.anchors != nil {
			rel.keyDrift, rel.drift = layoutDrift(msg, t)
			rel.provisional = rel.drift != nil || r.unanchored(msg.RelationName)
		}
		rel.cols = make([]int, len(t.schema.Fields))
		rel.parsers = make([]func(arrowbatch.RowWriter, []byte) error, len(t.schema.Fields))
		for i, f := range t.schema.Fields {
			rel.cols[i] = slices.IndexFunc(msg.Columns, func(c *pglogrepl.RelationMessageColumn) bool { return c.Name == f.Name })
			if rel.cols[i] >= 0 {
				pt, _ := typeFor(msg.Columns[rel.cols[i]].DataType, f)
				rel.parsers[i] = pt.fromText
			}
		}
		for _, pk := range t.pks {
			for i, col := range msg.Columns {
				if col.Name == pk {
					rel.keys = append(rel.keys, i)
					break
				}
			}
		}
		// A continuous stream stays on the table, so that the first change to
		// apply fails on the drift instead of being skipped and acknowledged.
		if len(rel.keys) != len(t.pks) {
			rel.keys, rel.tracked = nil, rel.drift != nil
		}
		rel.identity = rel.identityOmitsKey()
		r.unchecked = append(r.unchecked, rel)
	}
	r.relations[msg.RelationID] = rel
}

func (r *pgCDCRun) relation(id uint32) (*cdcRelation, bool) {
	rel, ok := r.relations[id]
	return rel, ok && rel.tracked
}

// push appends one change row: the tuple's columns in schema order (a delete
// carries only its key columns, the rest null), stamped with its operation and
// stream position.
func (r *pgCDCRun) push(rel *cdcRelation, tuple, fallback *pglogrepl.TupleData, op rowmodel.Operation, lsn pglogrepl.LSN) error {
	pos := r.floorPosition(lsn)
	if !r.pastFloor(rel.message.RelationName, pos) {
		return r.pushUnanchored(rel, tuple, op, pos)
	}
	if rel.drift != nil {
		return rel.drift
	}
	if rel.identity != nil {
		return rel.identity
	}
	return r.append(rel, tuple, fallback, op, pos)
}

// pushUnanchored takes what a table needs of a change below its floor. The
// baseline that follows an unanchored table's changes lands every row that
// still exists, so all a destination that keeps its rows needs is the deletes.
// A delete whose old row lacks its key cannot apply, as under a key drift, so
// such a destination is emptied before the resync that reads past it.
func (r *pgCDCRun) pushUnanchored(rel *cdcRelation, tuple *pglogrepl.TupleData, op rowmodel.Operation, pos cdcPosition) error {
	table := rel.message.RelationName
	if op != rowmodel.OpDelete || !r.unanchored(table) || !r.retains[table] || rel.keyDrift || rel.identity != nil || rel.missingKey(tuple) >= 0 {
		return nil
	}
	return r.append(rel, tuple, nil, op, pos)
}

func (r *pgCDCRun) append(rel *cdcRelation, tuple, fallback *pglogrepl.TupleData, op rowmodel.Operation, pos cdcPosition) error {
	w, err := r.writer(rel.message.RelationName)
	if err != nil {
		return err
	}
	meta := rowmodel.Meta{Op: op, LSN: pos.String(), Seq: r.seq + 1}
	table := rel.message.RelationName
	anchor := r.tracked[table].anchorID
	partial := r.partialUpdates[table] && anchor != "" && r.inTxn && r.commitLSN != 0
	if partial {
		meta.Position = rowmodel.MutationPosition{Baseline: anchor, Commit: uint64(r.commitLSN)}
	}
	if err := rel.appendTuple(w, tuple, fallback, &meta, partial, pos.change); err != nil {
		return err
	}
	r.seq++
	if err := w.EndRow(meta); err != nil {
		return err
	}
	r.emitted++
	if r.limit > 0 && r.emitted >= r.limit {
		r.limited = true
	}
	return nil
}

// floorPosition is the position a row is compared against a floor at: its
// transaction's commit, then its own position. A floor marks a prefix of
// commits, as a snapshot's consistent point or a resumed checkpoint does. A
// transaction that wrote before the floor but committed after it is outside
// that prefix, so all of its rows replay. This is PostgreSQL's own rule for
// skipping transactions below a slot's start. A row outside a transaction
// keeps its own position.
func (r *pgCDCRun) floorPosition(lsn pglogrepl.LSN) cdcPosition {
	if r.inTxn && r.commitLSN != 0 {
		return cdcPosition{commit: r.commitLSN, change: lsn}
	}
	return cdcPosition{commit: lsn, change: lsn}
}

// unanchored reports a table whose baseline has yet to start, or start over.
func (r *pgCDCRun) unanchored(resource string) bool {
	return r.floors[resource].commit == unanchoredFloor
}

func (r *pgCDCRun) pastFloor(resource string, pos cdcPosition) bool {
	floor, ok := r.floors[resource]
	if !ok || !pos.before(floor) {
		return true
	}
	anchor, ok := r.anchors[resource]
	return ok && !anchor.sees(r.xid)
}

// pushStreamMarks drains every resource's writer at the cycle's final position,
// so the next cycle resumes from here even for resources that saw no change.
func (r *pgCDCRun) pushStreamMarks(lsn pglogrepl.LSN) error {
	// The final position must outrank every row even when checkpoint folds arrive out of order.
	r.seq++
	for _, resource := range r.resources {
		w, err := r.writer(resource)
		if err != nil {
			return err
		}
		if err := w.Drain(rowmodel.Meta{LSN: lsn.String(), Seq: r.seq}); err != nil {
			return err
		}
	}
	return nil
}

// complete rejects a tuple that does not carry one value per relation column.
func (rel *cdcRelation) complete(tuple *pglogrepl.TupleData) error {
	if tuple == nil || len(tuple.Columns) != len(rel.message.Columns) {
		return fmt.Errorf("postgres cdc: %s.%s tuple has %d columns, want %d", rel.message.Namespace, rel.message.RelationName, tupleColumnCount(tuple), len(rel.message.Columns))
	}
	return nil
}

// identityOmitsKey reports a replica identity index that leaves out a key
// column, which the relation's key flags show: an ALTER TABLE after the stream
// started. A table published through its partitioned root is flagged by the
// root's identity, so a leaf's is caught by the null key in its old rows.
func (rel *cdcRelation) identityOmitsKey() error {
	if rel.message.ReplicaIdentity != 'i' {
		return nil
	}
	for _, i := range rel.keys {
		if rel.message.Columns[i].Flags&1 == 0 {
			return fmt.Errorf("postgres cdc: replica identity of %s.%s leaves out primary-key column %q, so a delete would reach the stream without its key; %s", rel.message.Namespace, rel.message.RelationName, rel.message.Columns[i].Name, identityFix)
		}
	}
	return nil
}

// checkLeaves reads the catalog identities of each table a RELATION message
// named since the last call. Through a partitioned root the message carries
// the root's identity, but pgoutput sends it again after a leaf's identity
// changes. A leaf whose identity index leaves out the key logs no old row for
// an update that changes only the key, so the update would reach the stream
// without the delete of its old key. Like identityOmitsKey, a refused identity
// fails the first change a baseline does not replace. Call it after each
// message is processed and before the next, which a RELATION message precedes.
// The catalog says what a leaf's identity is now, not what it was when the
// change was logged, so a leaf identity changed again before the check goes
// unseen. The docs ask for a resync after a leaf ever had such an identity.
func (r *pgCDCRun) checkLeaves(ctx context.Context, refusal func(context.Context, string) (error, error)) error {
	pending := r.unchecked
	r.unchecked = nil
	for _, rel := range pending {
		if rel.identity != nil {
			continue
		}
		refused, err := refusal(ctx, rel.message.RelationName)
		if err != nil {
			return fmt.Errorf("postgres cdc: check replica identities of %s.%s: %w", rel.message.Namespace, rel.message.RelationName, err)
		}
		rel.identity = refused
	}
	return nil
}

// missingKey returns the tuple column of the first key column an old row
// lacks, or -1. A missing row, or one of the wrong width, is left for complete
// to report.
func (rel *cdcRelation) missingKey(tuple *pglogrepl.TupleData) int {
	if tuple == nil || len(tuple.Columns) != len(rel.message.Columns) {
		return -1
	}
	for _, i := range rel.keys {
		if tuple.Columns[i].DataType == pglogrepl.TupleDataTypeNull {
			return i
		}
	}
	return -1
}

// keyNotLogged is the error for an old row that lacks a key column. A key
// column is never null, so its replica identity left the column out.
func (rel *cdcRelation) keyNotLogged(i int) error {
	return fmt.Errorf("postgres cdc: old row of %s.%s carries no primary-key column %q because its replica identity leaves the column out; %s", rel.message.Namespace, rel.message.RelationName, rel.message.Columns[i].Name, identityFix)
}

// keyOf returns the tuple's primary-key values as text.
func (rel *cdcRelation) keyOf(tuple *pglogrepl.TupleData) ([]string, error) {
	if err := rel.complete(tuple); err != nil {
		return nil, err
	}
	key := make([]string, len(rel.keys))
	for n, i := range rel.keys {
		col := tuple.Columns[i]
		if col.DataType != pglogrepl.TupleDataTypeText {
			return nil, fmt.Errorf("postgres cdc: primary-key column %q is not present in tuple", rel.message.Columns[i].Name)
		}
		key[n] = string(col.Data)
	}
	return key, nil
}

func materialized(old *pglogrepl.TupleData, i int) bool {
	return old != nil && i < len(old.Columns) && old.Columns[i].DataType != pglogrepl.TupleDataTypeToast
}

func (rel *cdcRelation) missingToast(i int, lsn pglogrepl.LSN) error {
	return fmt.Errorf("postgres cdc: unchanged TOAST column %q on %s.%s has no old value at %s; resync the table for retained changes or set REPLICA IDENTITY FULL for future updates", rel.message.Columns[i].Name, rel.message.Namespace, rel.message.RelationName, lsn)
}

// appendTuple appends the tuple's values in schema order. An unchanged TOAST
// column takes its value from fallback (the old tuple); a delete appends only the
// key columns, which it must carry, and nulls the rest.
func (rel *cdcRelation) appendTuple(w arrowbatch.RowWriter, tuple, fallback *pglogrepl.TupleData, meta *rowmodel.Meta, partial bool, lsn pglogrepl.LSN) error {
	if err := rel.complete(tuple); err != nil {
		return err
	}
	for f, i := range rel.cols {
		if i < 0 || (meta.Op == rowmodel.OpDelete && !slices.Contains(rel.keys, i)) {
			w.Null()
			continue
		}
		col := tuple.Columns[i]
		if meta.Op == rowmodel.OpDelete && col.DataType == pglogrepl.TupleDataTypeNull {
			return rel.keyNotLogged(i)
		}
		if col.DataType == pglogrepl.TupleDataTypeToast {
			if !materialized(fallback, i) {
				if !partial || meta.Op != rowmodel.OpUpdate || slices.Contains(rel.keys, i) {
					return rel.missingToast(i, lsn)
				}
				meta.Unchanged = append(meta.Unchanged, f)
				w.Null()
				continue
			}
			col = fallback.Columns[i]
		}
		switch col.DataType {
		case pglogrepl.TupleDataTypeNull:
			w.Null()
		case pglogrepl.TupleDataTypeText:
			if err := rel.parsers[f](w, col.Data); err != nil {
				return fmt.Errorf("postgres cdc: decode %s.%s column %q: %w", rel.message.Namespace, rel.message.RelationName, rel.message.Columns[i].Name, err)
			}
		case pglogrepl.TupleDataTypeBinary:
			return fmt.Errorf("postgres cdc: column %q: binary tuple data is not supported", rel.message.Columns[i].Name)
		default:
			return fmt.Errorf("postgres cdc: column %q: tuple data type %q is not materialized", rel.message.Columns[i].Name, col.DataType)
		}
	}
	return nil
}

func tupleColumnCount(tuple *pglogrepl.TupleData) int {
	if tuple == nil {
		return 0
	}
	return len(tuple.Columns)
}

func maxLSN(a, b pglogrepl.LSN) pglogrepl.LSN {
	if a > b {
		return a
	}
	return b
}
