package postgres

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

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

const standbyStatusInterval = 10 * time.Second

// Wait for the previous session's walsender to release the slot after Close.
const (
	slotReleaseWait = 10 * time.Second
	slotReleasePoll = 100 * time.Millisecond
)

// errSlotHeld marks a slot operation refused because another backend holds
// the slot right now; untilSlotReleased retries such operations.
var errSlotHeld = errors.New("slot is held by another backend")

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
	tracked        map[string]*cdcTable
	relations      map[uint32]*cdcRelation
	seq            uint64
	emitted        int
	inTxn          bool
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
	start pglogrepl.LSN
}

func (s *Source) ensurePublication(ctx context.Context, resources []string) error {
	var walLevel string
	if err := s.pool.QueryRow(ctx, "SHOW wal_level").Scan(&walLevel); err != nil {
		return fmt.Errorf("postgres cdc: read wal_level: %w", err)
	}
	if walLevel != "logical" {
		return fmt.Errorf("postgres cdc: wal_level is %q, want logical", walLevel)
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
	rows, err := s.pool.Query(ctx, `SELECT l.relreplident::text, COALESCE((
		SELECT array_agg(a.attname ORDER BY k.ord)
		FROM pg_index i
		JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord) ON true
		JOIN pg_attribute a ON a.attrelid = l.oid AND a.attnum = k.attnum
		WHERE i.indrelid = l.oid AND i.indisreplident), '{}')::text[]
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_class l ON l.oid = c.oid AND c.relkind <> 'p'
			OR l.oid IN (SELECT relid FROM pg_partition_tree(c.oid) WHERE isleaf AND c.relkind = 'p')
		WHERE n.nspname = $1 AND c.relname = $2`, s.schema, resource)
	if err != nil {
		return false, fmt.Errorf("postgres cdc: replica identity of %s: %w", resource, err)
	}
	defer rows.Close()
	covered := true
	for rows.Next() {
		var identity string
		var identityColumns []string
		if err := rows.Scan(&identity, &identityColumns); err != nil {
			return false, fmt.Errorf("postgres cdc: replica identity of %s: %w", resource, err)
		}
		if identity == "f" || (identity == "i" && !subsetOf(identityColumns, selected)) {
			covered = false
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("postgres cdc: replica identity of %s: %w", resource, err)
	}
	return covered, nil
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
func (s *Source) ensureReplicationSlot(ctx context.Context, conn *pgconn.PgConn) (replicationSlotState, error) {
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
		created, err := pglogrepl.CreateReplicationSlot(ctx, conn, s.slotName, "pgoutput", pglogrepl.CreateReplicationSlotOptions{SnapshotAction: "NOEXPORT_SNAPSHOT"})
		if err != nil {
			return replicationSlotState{}, fmt.Errorf("postgres cdc: create slot %q: %w", s.slotName, err)
		}
		lsn, err := pglogrepl.ParseLSN(created.ConsistentPoint)
		if err != nil {
			return replicationSlotState{}, fmt.Errorf("postgres cdc: slot consistent point %q: %w", created.ConsistentPoint, err)
		}
		return replicationSlotState{start: lsn}, nil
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
		rel, ok := r.relation(msg.RelationID)
		if !ok {
			return 0, nil
		}
		op := rowmodel.OpUpdate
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
				return 0, err
			}
			newKey, err := rel.keyOf(msg.NewTuple)
			if err != nil {
				return 0, err
			}
			if !slices.Equal(oldKey, newKey) {
				// The insert cannot inherit from the new key. Fail before
				// emitting the delete, unless this change is baseline-covered.
				if rel.drift == nil && r.pastFloor(rel.message.RelationName, r.floorPosition(walStart)) {
					for _, i := range rel.cols {
						if i >= 0 && msg.NewTuple.Columns[i].DataType == pglogrepl.TupleDataTypeToast && !materialized(fallback, i) {
							return 0, rel.missingToast(i, walStart)
						}
					}
				}
				if err := r.push(rel, msg.OldTuple, nil, rowmodel.OpDelete, walStart); err != nil {
					return 0, err
				}
				op = rowmodel.OpInsert
			}
		}
		if err := r.push(rel, msg.NewTuple, fallback, op, walStart); err != nil {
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

func (r *pgCDCRun) rememberRelation(msg *pglogrepl.RelationMessage) {
	rel := &cdcRelation{message: msg}
	t, tracked := r.tracked[msg.RelationName]
	rel.tracked = tracked && msg.Namespace == r.schema
	if rel.tracked {
		rel.schema = t.schema
		rel.keyDrift, rel.drift = layoutDrift(msg, t)
		rel.provisional = rel.drift != nil || r.unanchored(msg.RelationName)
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
	return r.append(rel, tuple, fallback, op, pos)
}

// pushUnanchored takes what a table needs of a change below its floor. The
// baseline that follows an unanchored table's changes lands every row that
// still exists, so all a destination that keeps its rows needs is the deletes.
func (r *pgCDCRun) pushUnanchored(rel *cdcRelation, tuple *pglogrepl.TupleData, op rowmodel.Operation, pos cdcPosition) error {
	table := rel.message.RelationName
	if op != rowmodel.OpDelete || !r.unanchored(table) || !r.retains[table] || rel.keyDrift {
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

// complete rejects a tuple that does not carry one value per relation column.
func (rel *cdcRelation) complete(tuple *pglogrepl.TupleData) error {
	if tuple == nil || len(tuple.Columns) != len(rel.message.Columns) {
		return fmt.Errorf("postgres cdc: %s.%s tuple has %d columns, want %d", rel.message.Namespace, rel.message.RelationName, tupleColumnCount(tuple), len(rel.message.Columns))
	}
	return nil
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
// key columns and nulls the rest.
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
