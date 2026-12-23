package sqlserver

// # One ordered read across tables
//
// Every table's changes are read by one query: a UNION ALL with one branch
// per change table, each a range seek on the change table's clustered index
// (__$start_lsn, __$command_id, __$seqval, __$operation), ordered by those
// columns. The server merges the already-ordered branches (Merge Join
// (Concatenation), no sort), so changes arrive in commit order across tables,
// a transaction's rows in the order it made them, over one connection, and
// stream through RawRows like a snapshot read. Each branch fills its own
// table's columns and leaves the others' typed NULLs. A selection wider than
// one SELECT allows is split into groups read one after another.
//
import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mssql "github.com/microsoft/go-mssqldb"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

const (
	// maxSelectColumns stays under SQL Server's 4096 columns per SELECT.
	maxSelectColumns = 4000
	captureWait      = 2 * time.Minute
	capturePoll      = 500 * time.Millisecond
	// maxBranches keeps a group's two range parameters per branch under the
	// 2100-parameter limit.
	maxBranches = 1000
	// changeHeader is the leading columns of a change read: start LSN,
	// command id, sequence value, operation and the branch's table ordinal.
	changeHeader = 5
)

// CDC change-table operations.
const (
	opDelete       = 1
	opInsert       = 2
	opUpdateBefore = 3
	opUpdateAfter  = 4
)

// cdcTable is one tracked resource.
type cdcTable struct {
	t         *table
	instances []captureInstance
	plan      readPlan
	writer    arrowbatch.RowWriter
	// ddlSeen is the last statement against the table a stream handled.
	ddlSeen lsn
}

type cdcRun struct {
	sink    arrowbatch.Inlet
	tables  []*cdcTable
	byName  map[string]*cdcTable
	seq     uint64
	emitted int
	// owner, when set, decides what each change becomes before it is
	// written. A continuous stream's baselines own some changes themselves.
	owner changeOwner
}

// changeOwner decides the fate of one change to ct whose key is key, as
// checkpoint text.
type changeOwner interface {
	own(ct *cdcTable, op rowmodel.Operation, key []string) (changeFate, error)
}

// changeFate is what a change becomes.
type changeFate uint8

const (
	// changeKept is written as captured.
	changeKept changeFate = iota
	// changeDropped is not written.
	changeDropped
	// changeKeyOnly is a delete written with its key alone, the rest null.
	changeKeyOnly
)

func (r *cdcRun) writer(t *cdcTable) (arrowbatch.RowWriter, error) {
	if t.writer == nil {
		w, err := r.sink.Builder(t.t.name, 0, t.t.schema)
		if err != nil {
			return nil, err
		}
		t.writer = w
	}
	return t.writer, nil
}

// trackTables reads each selected table's catalog and capture instances.
func (s *Source) trackTables(ctx context.Context, resources []string) (*cdcRun, error) {
	run := &cdcRun{byName: map[string]*cdcTable{}}
	for _, name := range resources {
		t, err := s.tableMeta(ctx, name)
		if err != nil {
			return nil, err
		}
		if len(t.pks) == 0 {
			return nil, fmt.Errorf("sqlserver cdc: table %s has no primary key", t.qualified)
		}
		instances, err := s.captureInstances(ctx, t)
		if err != nil {
			return nil, err
		}
		ct := &cdcTable{t: t, instances: instances}
		run.tables = append(run.tables, ct)
		run.byName[name] = ct
	}
	return run, nil
}

// checkRetained fails when cleanup raised the low watermark of an instance a
// read used above the first change the read asked for. planRead checked the
// watermark before, but cleanup can delete changes after that, and the read
// then returns only what is left without any sign of the gap.
func (s *Source) checkRetained(ctx context.Context, tables []*cdcTable, floors []lsn) error {
	rows, err := s.db.QueryContext(ctx, `SELECT capture_instance, start_lsn FROM cdc.change_tables`)
	if err != nil {
		return fmt.Errorf("sqlserver cdc: capture instance watermarks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	starts := map[string]lsn{}
	for rows.Next() {
		var name string
		var raw []byte
		if err := rows.Scan(&name, &raw); err != nil {
			return fmt.Errorf("sqlserver cdc: capture instance watermarks: %w", err)
		}
		if starts[name], err = lsnFromBytes(raw); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("sqlserver cdc: capture instance watermarks: %w", err)
	}
	for i, ct := range tables {
		inst := ct.plan.inst
		start, ok := starts[inst.name]
		switch {
		case !ok:
			return fmt.Errorf("sqlserver cdc: capture instance %q of %s was dropped while its changes were read; run again to read %s from the instance that replaces it",
				inst.name, ct.t.qualified, ct.t.qualified)
		case start.compare(floors[i].next()) > 0:
			return fmt.Errorf("sqlserver cdc: changes to %s after %s were removed from capture instance %q while they were read (its oldest retained change is now %s); "+
				"cleanup removed them, so the table must be snapshotted again", ct.t.qualified, floors[i], inst.name, start)
		}
	}
	return nil
}

// mergeChanges runs n producers at once and applies their rows in change
// order until every producer ends or apply fails. It holds one row per
// producer, each one's next, so memory stays at a row per producer however
// far one could run ahead.
//
// A producer that fails before the merge stops has ended early, and the rows
// it did not deliver are missing from the merge. That is a failure even when
// apply stopped at the row limit, which would otherwise advance every table
// past changes never read. A producer that fails after the merge stopped was
// cancelled by the stop.
func mergeChanges(ctx context.Context, n int, produce func(context.Context, int, chan<- *bufferedChange) error, apply func(int, *bufferedChange) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	feeds := make([]chan *bufferedChange, n)
	errs := make([]error, n)
	var stopped atomic.Bool
	var wg sync.WaitGroup
	for i := range n {
		feeds[i] = make(chan *bufferedChange)
		wg.Go(func() {
			defer close(feeds[i])
			if err := produce(ctx, i, feeds[i]); err != nil && !stopped.Load() {
				errs[i] = err
			}
		})
	}
	heads := make([]*bufferedChange, n)
	for i := range feeds {
		heads[i] = <-feeds[i]
	}
	var stopErr error
	for {
		next := -1
		for i, h := range heads {
			if h != nil && (next < 0 || h.before(heads[next])) {
				next = i
			}
		}
		if next < 0 {
			break
		}
		if stopErr = apply(next, heads[next]); stopErr != nil {
			break
		}
		heads[next] = <-feeds[next]
	}
	stopped.Store(true)
	cancel()
	for _, feed := range feeds {
		for range feed { //nolint:revive // drained so the producers can return
		}
	}
	wg.Wait()
	var failed []error
	for _, err := range errs {
		if err != nil {
			failed = append(failed, err)
		}
	}
	if len(failed) == 0 {
		return stopErr
	}
	if stopErr != nil && !errors.Is(stopErr, errLimit) {
		failed = append([]error{stopErr}, failed...)
	}
	return errors.Join(failed...)
}

// upper is where a cycle ending at end stops reading this table.
func (t *cdcTable) upper(end lsn) lsn {
	if t.plan.stop.isZero() {
		return end
	}
	return minLSN(end, t.plan.stop)
}

// changeGroups splits tables into groups that each fit one SELECT.
func changeGroups(tables []*cdcTable) [][]*cdcTable {
	var groups [][]*cdcTable
	group := make([]*cdcTable, 0, len(tables))
	width := changeHeader
	for _, ct := range tables {
		n := len(ct.t.schema.Fields)
		if len(group) > 0 && (width+n > maxSelectColumns || len(group) >= maxBranches) {
			groups = append(groups, group)
			group, width = make([]*cdcTable, 0, len(tables)), changeHeader
		}
		group = append(group, ct)
		width += n
	}
	if len(group) > 0 {
		groups = append(groups, group)
	}
	return groups
}

// changeQuery builds the ordered read of tables' changes in (lower, upper].
func changeQuery(tables []*cdcTable, lower func(*cdcTable) lsn, end lsn) (string, []any) {
	var b strings.Builder
	args := make([]any, 0, 2*len(tables))
	b.WriteString("SELECT * FROM (")
	for j, ct := range tables {
		if j > 0 {
			b.WriteString("\nUNION ALL\n")
		}
		inst := ct.plan.inst
		commandID := "CAST(0 AS int)"
		if inst.commandID {
			commandID = "[__$command_id]"
		}
		fmt.Fprintf(&b, "SELECT [__$start_lsn] AS [s], %s AS [c], [__$seqval] AS [q], [__$operation] AS [o], %d AS [t]", commandID, j)
		for k, other := range tables {
			for i, f := range other.t.schema.Fields {
				b.WriteString(", ")
				if k == j {
					b.WriteString(capturedExpr(ct, f.Name))
				} else {
					b.WriteString(nullExpr(other, f.Name))
				}
				if j == 0 {
					fmt.Fprintf(&b, " AS [f%d_%d]", k, i)
				}
			}
		}
		args = append(args, lower(ct).bytes(), ct.upper(end).bytes())
		fmt.Fprintf(&b, " FROM %s WHERE [__$start_lsn] > @p%d AND [__$start_lsn] <= @p%d", inst.ct, len(args)-1, len(args))
	}
	b.WriteString(") x ORDER BY [s], [c], [q], [o]")
	return b.String(), args
}

func (l lsn) bytes() []byte { return l[:] }

// capturedExpr selects one field from a table's change table: the captured
// column, converted as a snapshot converts it, or a typed NULL for a column
// only the instance replacing this one captures.
func capturedExpr(ct *cdcTable, name string) string {
	c, ok := ct.plan.inst.cols[name]
	if !ok {
		return nullExpr(ct, name)
	}
	if st := typeFor(c); st.selectExpr != nil {
		return st.selectExpr(quoteIdent(name))
	}
	return quoteIdent(name)
}

// nullExpr is a NULL of the type the field has in ct's read, so every branch
// of the union agrees on each column's type.
func nullExpr(ct *cdcTable, name string) string {
	c, ok := ct.plan.inst.cols[name]
	if !ok {
		for _, live := range ct.t.cols {
			if live.name == name {
				c = live
			}
		}
	}
	decl := c.decl()
	if isRowversion(decl) {
		decl = "binary(8)" // how change tables store rowversion
	}
	expr := "CAST(NULL AS " + decl + ")"
	if st := typeFor(c); st.selectExpr != nil {
		expr = st.selectExpr(expr)
	}
	return expr
}

// changeStream is the state a cycle's change read carries from row to row,
// across every query of a merged read: the transaction being read and an update's pre-image.
type changeStream struct {
	run *cdcRun

	cur lsn // commit LSN of the transaction being read

	// before is the pre-image of an update (operation 3), kept until its
	// post-image arrives to tell whether the update changed the key.
	before       [][]byte
	beforeNull   []bool
	beforeSeq    []byte
	beforeReader *changeReader
	beforeTable  int
	hasBefore    bool
}

// changeValues is one change row's columns: a row streaming from the server,
// or one copied out of it for a merged read.
type changeValues interface {
	Value(i int) ([]byte, bool)
}

// changeReader is the RawRowHandler of one change query. It routes each row
// to its table's writer by the branch ordinal and decodes the table's columns
// straight from the TDS bytes.
type changeReader struct {
	stream *changeStream
	tables []*cdcTable
	// plans are the tables' read plans when the query was built. A stream's
	// poller plans its next read while the session applies this one's rows.
	plans []readPlan

	offsets []int // first result column of each table's fields
	decs    [][]decodeFunc
	// drift says why a table's changes do not decode into its schema. It
	// fails the first change written in full, not one that is dropped.
	drift   []error
	keys    [][]int // field index of each primary-key column
	keyFmts [][]keyFormatter
	keyText []string
	scratch rowReader
}

func newChangeReader(stream *changeStream, tables []*cdcTable) *changeReader {
	r := &changeReader{stream: stream, tables: tables, plans: make([]readPlan, len(tables))}
	for i, ct := range tables {
		r.plans[i] = ct.plan
	}
	return r
}

func (r *changeReader) Columns(cols []mssql.RawColumn) error {
	want := changeHeader
	for _, ct := range r.tables {
		want += len(ct.t.schema.Fields)
	}
	if len(cols) != want {
		return fmt.Errorf("change read returned %d columns, want %d", len(cols), want)
	}
	r.offsets = make([]int, len(r.tables))
	r.decs = make([][]decodeFunc, len(r.tables))
	r.keys = make([][]int, len(r.tables))
	r.keyFmts = make([][]keyFormatter, len(r.tables))
	r.drift = make([]error, len(r.tables))
	at := changeHeader
	for k, ct := range r.tables {
		fields := ct.t.schema.Fields
		r.offsets[k] = at
		r.decs[k] = make([]decodeFunc, len(fields))
		for i := range fields {
			dec, err := decoderFor(&cols[at+i], fields[i])
			if err != nil {
				err = fmt.Errorf("%s: %w", ct.t.qualified, err)
				if r.stream.run.owner == nil {
					return err
				}
				r.drift[k] = cmp.Or(r.drift[k], err)
			}
			r.decs[k][i] = dec
		}
		for _, pk := range ct.t.schema.PrimaryKey {
			for i, f := range fields {
				if f.Name != pk {
					continue
				}
				r.keys[k] = append(r.keys[k], i)
				format, err := keyFormatterFor(&cols[at+i])
				if err != nil {
					// A key the instance captured as another type cannot
					// be compared, so its changes are not owned by key.
					format = nil
				}
				r.keyFmts[k] = append(r.keyFmts[k], format)
			}
		}
		at += len(fields)
	}
	return nil
}

func (r *changeReader) Row(row *mssql.RawRow) error { return r.stream.apply(r, row) }

// apply folds one change row of r's query into the stream.
func (st *changeStream) apply(r *changeReader, row changeValues) error {
	raw, _ := row.Value(0)
	commit, err := lsnFromBytes(raw)
	if err != nil {
		return err
	}
	st.cur = commit
	op, err := intAt(row, 3)
	if err != nil {
		return err
	}
	k, err := intAt(row, 4)
	if err != nil || k < 0 || int(k) >= len(r.tables) {
		return fmt.Errorf("change row has table ordinal %d: %w", k, err)
	}
	table := int(k)
	seqval, _ := row.Value(2)
	live := func(i int) ([]byte, bool) { return row.Value(r.offsets[table] + i) }

	switch op {
	case opUpdateBefore:
		st.keepBefore(r, table, seqval, live)
		return nil
	case opUpdateAfter:
		if st.hasBefore && st.beforeReader == r && st.beforeTable == table && bytes.Equal(st.beforeSeq, seqval) && st.keyChanged(r, table, live) {
			// A key change is a delete of the old row and an insert of the new.
			st.hasBefore = false
			if err := r.emit(table, st.stashed, rowmodel.OpDelete); err != nil {
				return err
			}
			return r.emit(table, live, rowmodel.OpInsert)
		}
		st.hasBefore = false
		return r.emit(table, live, rowmodel.OpUpdate)
	case opDelete:
		return r.emit(table, live, rowmodel.OpDelete)
	case opInsert:
		return r.emit(table, live, rowmodel.OpInsert)
	}
	return fmt.Errorf("change row has operation %d", op)
}

func (st *changeStream) keepBefore(r *changeReader, table int, seqval []byte, value func(int) ([]byte, bool)) {
	n := len(r.tables[table].t.schema.Fields)
	if cap(st.before) < n {
		st.before = make([][]byte, n)
		st.beforeNull = make([]bool, n)
	}
	st.before, st.beforeNull = st.before[:n], st.beforeNull[:n]
	for i := range n {
		v, ok := value(i)
		st.beforeNull[i] = !ok
		st.before[i] = append(st.before[i][:0], v...)
	}
	st.beforeSeq = append(st.beforeSeq[:0], seqval...)
	st.beforeReader, st.beforeTable = r, table
	st.hasBefore = true
}

func (st *changeStream) stashed(i int) ([]byte, bool) { return st.before[i], !st.beforeNull[i] }

func (st *changeStream) keyChanged(r *changeReader, table int, after func(int) ([]byte, bool)) bool {
	for _, i := range r.keys[table] {
		v, ok := after(i)
		if ok == st.beforeNull[i] || !bytes.Equal(v, st.before[i]) {
			return true
		}
	}
	return false
}

// emit appends one change row, stamped with the position just before its
// transaction's commit.
func (r *changeReader) emit(table int, value func(int) ([]byte, bool), op rowmodel.Operation) error {
	ct := r.tables[table]
	if owner := r.stream.run.owner; owner != nil {
		key, err := r.key(table, value)
		if err != nil {
			return err
		}
		fate, err := owner.own(ct, op, key)
		switch {
		case err != nil:
			return err
		case fate == changeDropped:
			return nil
		case fate == changeKeyOnly:
			return r.emitKey(table, value)
		}
		if err := r.drift[table]; err != nil {
			return err
		}
	}
	if missing := r.plans[table].uncaptured; len(missing) > 0 {
		// NULL would overwrite the row's real value in the destination, and
		// the row model cannot say "unknown".
		return fmt.Errorf("a change to %s at %s is in capture instance %q, which does not capture %s, so the change's value for it is unknown; "+
			"snapshot the table again to read it from the instance that does",
			ct.t.qualified, r.stream.cur, r.plans[table].inst.name, quoteNames(missing))
	}
	run := r.stream.run
	w, err := run.writer(ct)
	if err != nil {
		return err
	}
	for i, dec := range r.decs[table] {
		v, ok := value(i)
		if !ok {
			w.Null()
			continue
		}
		if err := dec(&r.scratch, w, v); err != nil {
			return fmt.Errorf("%s column %q: %w", ct.t.qualified, ct.t.schema.Fields[i].Name, err)
		}
	}
	run.seq++
	if err := w.EndRow(rowmodel.Meta{Op: op, LSN: r.stream.cur.prev().String(), Seq: run.seq}); err != nil {
		return err
	}
	run.emitted++
	return nil
}

// key renders a change's key as checkpoint text, nil when the instance holds
// it in a form that cannot be compared.
func (r *changeReader) key(table int, value func(int) ([]byte, bool)) ([]string, error) {
	r.keyText = r.keyText[:0]
	for n, i := range r.keys[table] {
		format := r.keyFmts[table][n]
		v, ok := value(i)
		if format == nil || !ok {
			return nil, nil
		}
		text, err := format(v)
		if err != nil {
			return nil, fmt.Errorf("%s key column %q: %w", r.tables[table].t.qualified, r.tables[table].t.schema.Fields[i].Name, err)
		}
		r.keyText = append(r.keyText, text)
	}
	return r.keyText, nil
}

// emitKey appends a delete that carries only the key, which is all a delete
// needs. A key the instance holds in another form is passed over: that can
// leave a deleted row behind, where failing would keep the table from being
// read again at all.
func (r *changeReader) emitKey(table int, value func(int) ([]byte, bool)) error {
	ct := r.tables[table]
	if len(r.keys[table]) != len(ct.t.schema.PrimaryKey) {
		return nil
	}
	for _, i := range r.keys[table] {
		if _, ok := value(i); !ok || r.decs[table][i] == nil {
			return nil
		}
	}
	run := r.stream.run
	w, err := run.writer(ct)
	if err != nil {
		return err
	}
	for i, dec := range r.decs[table] {
		v, _ := value(i)
		if !slices.Contains(r.keys[table], i) {
			w.Null()
			continue
		}
		if err := dec(&r.scratch, w, v); err != nil {
			return fmt.Errorf("%s column %q: %w", ct.t.qualified, ct.t.schema.Fields[i].Name, err)
		}
	}
	run.seq++
	if err := w.EndRow(rowmodel.Meta{Op: rowmodel.OpDelete, LSN: r.stream.cur.prev().String(), Seq: run.seq}); err != nil {
		return err
	}
	run.emitted++
	return nil
}

// changeTap is the RawRowHandler of one query of a merged read. It copies
// each row out of the TDS buffer, which the driver reuses, and hands it to
// the merge.
type changeTap struct {
	ctx    context.Context
	reader *changeReader
	out    chan<- *bufferedChange
	width  int
}

func (t *changeTap) Columns(cols []mssql.RawColumn) error {
	t.width = len(cols)
	return t.reader.Columns(cols)
}

func (t *changeTap) Row(row *mssql.RawRow) error {
	c := &bufferedChange{values: make([][]byte, t.width), null: make([]bool, t.width)}
	for i := range t.width {
		v, ok := row.Value(i)
		c.values[i], c.null[i] = bytes.Clone(v), !ok
	}
	select {
	case t.out <- c:
		return nil
	case <-t.ctx.Done():
		return t.ctx.Err()
	}
}

// bufferedChange is a change row copied out of its query.
type bufferedChange struct {
	values [][]byte
	null   []bool
}

func (c *bufferedChange) Value(i int) ([]byte, bool) { return c.values[i], !c.null[i] }

// before orders rows as a change query does: by commit LSN, command id,
// sequence value and operation.
func (c *bufferedChange) before(o *bufferedChange) bool {
	if d := bytes.Compare(c.values[0], o.values[0]); d != 0 {
		return d < 0
	}
	if a, b := headerInt(c, 1), headerInt(o, 1); a != b {
		return a < b
	}
	if d := bytes.Compare(c.values[2], o.values[2]); d != 0 {
		return d < 0
	}
	return headerInt(c, 3) < headerInt(o, 3)
}

func headerInt(c *bufferedChange, i int) int64 {
	n, _ := readInt(c.values[i])
	return n
}

func quoteNames(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = fmt.Sprintf("%q", n)
	}
	return strings.Join(quoted, ", ")
}

func intAt(row changeValues, i int) (int64, error) {
	v, ok := row.Value(i)
	if !ok {
		return 0, fmt.Errorf("change column %d is NULL", i)
	}
	return readInt(v)
}

// maxCapturedLSN is the newest commit the capture process has written to the
// change tables, zero before it has captured anything.
func (s *Source) maxCapturedLSN(ctx context.Context) (lsn, error) {
	var raw []byte
	if err := s.db.QueryRowContext(ctx, `SELECT sys.fn_cdc_get_max_lsn()`).Scan(&raw); err != nil {
		return lsn{}, fmt.Errorf("sqlserver cdc: max captured lsn: %w", err)
	}
	return lsnFromBytes(raw)
}

// logEnd reads the end of the database log and the server's clock. It
// reports false when the end is unknown: the login lacks the permission to
// read it, or the database is a readable secondary, which does not report
// it. An unknown end proves nothing, so callers fall back as they do without
// the permission.
func (s *Source) logEnd(ctx context.Context) (lsn, string, bool, error) {
	var raw sql.NullString
	var now string
	err := s.db.QueryRowContext(ctx, `SELECT log_end_lsn, CONVERT(nvarchar(27), SYSDATETIME(), 126) FROM sys.dm_db_log_stats(DB_ID())`).Scan(&raw, &now)
	if isPermissionError(err) {
		return lsn{}, "", false, nil
	}
	if err != nil {
		return lsn{}, "", false, fmt.Errorf("sqlserver cdc: log end: %w", err)
	}
	if !raw.Valid {
		return lsn{}, "", false, nil
	}
	end, err := parseLSN(raw.String)
	if err != nil {
		return lsn{}, "", false, fmt.Errorf("sqlserver cdc: log end: %w", err)
	}
	return end, now, true, nil
}

// captureProgress is the capture process's position and its latest scan.
type captureProgress struct {
	captured lsn
	// session is the latest real scan session (session 0 aggregates every
	// session), zero before capture has scanned; empty counts the consecutive
	// scans that session found nothing in, and fresh reports that it started
	// after the log end was read. The DMV's start time is a datetime, which
	// rounds to the nearest 3.33 ms and can land after the log-end sample
	// when the scan began before it, so fresh needs a start more than 4 ms
	// after the sample. A scan closer than that counts by its empty scans.
	session int64
	empty   int64
	fresh   bool
}

// idleSince reports that a scan which started after baseline was read found
// nothing to capture. SQL Server folds consecutive empty scans into one
// session row whose start time stays at the first, so a fresh session counts
// at once, and the same session counts after two more empty scans: scans run
// one at a time, so the second started after baseline. A session that began
// before the log end but shows up only later is neither, so it becomes the
// baseline, and its own empty scans count from there.
func (p captureProgress) idleSince(baseline *captureProgress) bool {
	if p.fresh {
		return p.empty > 0
	}
	if p.session != baseline.session {
		*baseline = p
		return false
	}
	return p.empty >= baseline.empty+2
}

func (s *Source) captureProgress(ctx context.Context, since string) (captureProgress, error) {
	const q = `SELECT sys.fn_cdc_get_max_lsn(), l.session_id, l.empty_scan_count,
	CASE WHEN l.start_time > DATEADD(millisecond, 4, CAST(@p1 AS datetime2)) THEN 1 ELSE 0 END
FROM (SELECT 1 AS one) d
OUTER APPLY (
	SELECT TOP (1) session_id, empty_scan_count, start_time
	FROM sys.dm_cdc_log_scan_sessions WHERE session_id > 0 ORDER BY session_id DESC
) l`
	var raw []byte
	var session, empty sql.NullInt64
	var fresh sql.NullBool
	if err := s.db.QueryRowContext(ctx, q, since).Scan(&raw, &session, &empty, &fresh); err != nil {
		if isPermissionError(err) {
			return captureProgress{}, err
		}
		return captureProgress{}, fmt.Errorf("sqlserver cdc: capture progress: %w", err)
	}
	captured, err := lsnFromBytes(raw)
	if err != nil {
		return captureProgress{}, err
	}
	return captureProgress{captured: captured, session: session.Int64, empty: empty.Int64, fresh: fresh.Bool}, nil
}

func isPermissionError(err error) bool {
	var e mssql.Error
	if !errors.As(err, &e) {
		return false
	}
	switch e.Number {
	case 297, 300, 262, 229: // no permission to see the DMV or run the query
		return true
	}
	return false
}

func (s *Source) streamChanges(ctx context.Context, h mssql.RawRowHandler, query string, args []any) error {
	rows, err := s.db.QueryContext(ctx, query, append(args, mssql.RawRows{Handler: h})...)
	if err == nil {
		for rows.Next() { //nolint:revive // rows are delivered to the handler
		}
		err = errors.Join(rows.Err(), rows.Close())
	}
	return err
}
