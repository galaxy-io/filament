package streamkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/galaxy-io/filament"
)

// A continuous source reads each table that has no baseline yet in windows,
// one table at a time, between reads of its log. Every window is its own
// epoch, so a baseline survives restarts window by window. Baselines does the
// bookkeeping every source shares: which tables to read, when to yield to the
// log, the source transaction around a window, the cursor stored beside the
// log position, and activating a pending member once its baseline is done. A
// source supplies a BaselineReader that anchors a table and reads its windows.
//
// Baselines is a LogTurn. The session's reader is its only caller.

// BaselineTable is one table a session reads a baseline for.
type BaselineTable struct {
	Name string
	// Activate reports the table in Coverage.Activated once its baseline
	// lands: it is a pending member of a running stream.
	Activate bool
	// Cursor is the certified cursor of an unfinished baseline, nil to start
	// one.
	Cursor *BaselineCursor
	// Generation is the last certified generation, which a new anchor follows.
	Generation int
	// Rejoins marks a table with no anchor that joins a running stream, new or
	// read again. Its baseline waits for the log to reach where it stood when
	// the session opened. Until then the source takes nothing from the table's
	// changes but deletes, so a change it cannot decode does not stop the
	// baseline that replaces it.
	Rejoins bool
}

// BaselineReader reads a source's baseline windows.
type BaselineReader interface {
	// ReadWindow anchors w's table when it has no cursor, or when the source
	// must start it over, and reads its next window. It calls w.Begin before
	// any row or control and returns the cursor after the window, with Done
	// set once the table is read through. Baselines advances its sequence.
	ReadWindow(ctx context.Context, w *BaselineWindow) (BaselineCursor, error)
	// Holding reports an epoch that must follow before the log reads on, such
	// as the merge that earlier windows owe.
	Holding() bool
	// Close releases what a held window keeps open.
	Close(ctx context.Context)
}

// BaselineGate is a BaselineReader that may hold back a table's windows. The
// log reads on meanwhile.
type BaselineGate interface {
	Ready(ctx context.Context, table string) (bool, error)
}

// BaselineAwaiter is a BaselineGate whose held window waits for the log to
// read to a position it can name. A log read that follows then ends there,
// rather than run for its whole boundary.
type BaselineAwaiter interface {
	Awaiting(table string) (filament.Position, bool)
}

// BaselineWindow is one window's epoch.
type BaselineWindow struct {
	Out filament.StreamRecordSink
	// At is the log position the epoch carries: every change at or before it
	// has been read.
	At    filament.Position
	Table string
	// Cursor is the table's cursor before the window, nil before its anchor.
	Cursor *BaselineCursor
	// LogNext says the log reads as soon as the reader holds nothing, so it
	// reads what it holds and not another window.
	LogNext bool

	b     *Baselines
	begun bool
}

// NextGeneration is the generation a new anchor of the table takes.
func (w *BaselineWindow) NextGeneration() int {
	if w.Cursor != nil {
		return w.Cursor.Generation + 1
	}
	return w.b.current().Generation + 1
}

// Rejoins reports a table that joined a running stream without a cursor.
func (w *BaselineWindow) Rejoins() bool { return w.b.current().Rejoins }

// Begin opens the window's source transaction at the log position, and
// empties the destination table when c is a new anchor's first window.
func (w *BaselineWindow) Begin(ctx context.Context, c BaselineCursor) error {
	if w.begun {
		return errors.New("streamkit: baseline window began twice")
	}
	w.begun = true
	w.b.txns++
	if err := w.Out.Control(ctx, w.b.txnControl(filament.TxnBegin)); err != nil {
		return err
	}
	if c.Truncates() {
		return w.Out.Control(ctx, w.control(filament.Truncate))
	}
	return nil
}

// KnownNewKeys marks the rows that follow, until the window ends, as keys the
// destination does not hold. landing names them so a sink can tell a replay
// of the same rows.
func (w *BaselineWindow) KnownNewKeys(ctx context.Context, landing string) error {
	mark := w.control(filament.KnownNewKeys)
	mark.Landing = landing
	return w.Out.Control(ctx, mark)
}

func (w *BaselineWindow) control(kind filament.ControlKind) filament.Control {
	return filament.Control{Kind: kind, Domain: w.b.opts.Domain, Position: w.At, Resource: w.Table}
}

// BaselinesOptions configures a session's baselines.
type BaselinesOptions struct {
	// Domain is the log's position domain. Each cursor is stored under
	// BaselineDomain(Domain, table).
	Domain filament.DomainKey
	// Codec names the source's BaselineCursorCodec.
	Codec              string
	Tables             []BaselineTable
	Reader             BaselineReader
	MembershipRevision int64
}

// Baselines drives a session's baselines as a LogTurn.
type Baselines struct {
	opts    BaselinesOptions
	tables  []*baselineState
	logTurn bool
	txns    uint64
	at      filament.Position
	// planned records that an epoch carried the planned cursors.
	planned bool
	// logCaughtUp reports that the log reached where it stood at open, and
	// logDue that it is the log's time to read. Without a session to follow,
	// windows and log reads alternate.
	logCaughtUp, logDue func() bool
}

type baselineState struct {
	BaselineTable
	done bool
}

var _ LogTurn = (*Baselines)(nil)

// NewBaselines returns nil when there is no table to read, so a session
// without baselines takes no turns.
func NewBaselines(opts BaselinesOptions) *Baselines {
	if len(opts.Tables) == 0 {
		return nil
	}
	b := &Baselines{opts: opts}
	for _, t := range opts.Tables {
		b.tables = append(b.tables, &baselineState{BaselineTable: t})
	}
	return b
}

// MembershipChanged records the revision a later activation carries.
func (b *Baselines) MembershipChanged(revision int64) {
	if b != nil {
		b.opts.MembershipRevision = revision
	}
}

// follow gives the baselines their session's view of the log.
func (b *Baselines) follow(caughtUp, due func() bool) { b.logCaughtUp, b.logDue = caughtUp, due }

// Pending reports a table whose baseline is not read to its end.
func (b *Baselines) Pending() bool { return b.current() != nil }

// Awaiting reports the log position the current table's next window waits
// for, when its reader names one.
func (b *Baselines) Awaiting() (filament.Position, bool) {
	t := b.current()
	a, ok := b.opts.Reader.(BaselineAwaiter)
	if t == nil || !ok {
		return filament.Position{}, false
	}
	return a.Awaiting(t.Name)
}

func (b *Baselines) current() *baselineState {
	for _, t := range b.tables {
		if !t.done {
			return t
		}
	}
	return nil
}

// Turn reads the current table's next window, unless the log is due and no held
// epoch must come first. A table that rejoins the
// stream leaves every turn to the log until it has caught up.
func (b *Baselines) Turn(ctx context.Context, out filament.StreamRecordSink, at filament.Position) (filament.Coverage, bool, error) {
	t := b.current()
	if t == nil {
		return filament.Coverage{}, false, nil
	}
	if ready, err := b.ready(ctx, t); err != nil || !ready {
		return filament.Coverage{}, false, err
	}
	due := b.logTurn
	if b.logDue != nil {
		due = b.logDue()
	}
	if due && !b.opts.Reader.Holding() {
		b.logTurn = false
		return filament.Coverage{}, false, nil
	}
	b.logTurn = true
	b.at = at
	w := &BaselineWindow{Out: out, At: at, Table: t.Name, Cursor: t.Cursor, LogNext: due, b: b}
	c, err := b.opts.Reader.ReadWindow(ctx, w)
	if err != nil {
		return filament.Coverage{}, true, err
	}
	if !w.begun {
		return filament.Coverage{}, true, fmt.Errorf("streamkit: baseline window of %s read without a transaction", t.Name)
	}
	if err := out.Control(ctx, b.txnControl(filament.TxnEnd)); err != nil {
		return filament.Coverage{}, true, err
	}
	c.Seq++
	position, err := c.Position(b.opts.Codec)
	if err != nil {
		return filament.Coverage{}, true, err
	}
	t.Cursor = &c
	coverage := filament.Coverage{Positions: filament.DomainPositions{b.opts.Domain: at, BaselineDomain(b.opts.Domain, t.Name): position}}
	if err := b.plan(coverage.Positions, t); err != nil {
		return filament.Coverage{}, true, err
	}
	t.done = c.Done
	if !t.done || !t.Activate {
		return coverage, true, nil
	}
	activated := w.control(filament.MemberActivated)
	activated.MembershipRevision = b.opts.MembershipRevision
	if err := out.Control(ctx, activated); err != nil {
		return filament.Coverage{}, true, err
	}
	coverage.Activated = []string{t.Name}
	return coverage, true, nil
}

// ready reports whether t's next window may be read. It waits for the reader,
// and a table that rejoins the stream first waits for the log to catch up.
func (b *Baselines) ready(ctx context.Context, t *baselineState) (bool, error) {
	if t.Rejoins && t.Cursor == nil && b.logCaughtUp != nil && !b.logCaughtUp() {
		return false, nil
	}
	gate, ok := b.opts.Reader.(BaselineGate)
	if !ok {
		return true, nil
	}
	return gate.Ready(ctx, t.Name)
}

// plan adds a planned cursor for every table the session owes a first
// baseline, to the first epoch, so a restart owes them too. A pending member
// needs none: its membership says so.
func (b *Baselines) plan(positions filament.DomainPositions, current *baselineState) error {
	if b.planned {
		return nil
	}
	b.planned = true
	for _, t := range b.tables {
		if t == current || t.done || t.Cursor != nil || t.Generation != 0 || t.Activate {
			continue
		}
		p, err := BaselineCursor{}.Position(b.opts.Codec)
		if err != nil {
			return err
		}
		positions[BaselineDomain(b.opts.Domain, t.Name)] = p
	}
	return nil
}

// Close releases the reader's held window.
func (b *Baselines) Close(ctx context.Context) { b.opts.Reader.Close(ctx) }

func (b *Baselines) txnControl(kind filament.ControlKind) filament.Control {
	return filament.Control{Kind: kind, Domain: b.opts.Domain, Position: b.at, TxnID: "baseline:" + strconv.FormatUint(b.txns, 10)}
}

// BaselineDomain is the position domain a table's cursor is stored under,
// beside the log's.
func BaselineDomain(log filament.DomainKey, table string) filament.DomainKey {
	return filament.DomainKey{Domain: log.Domain + "/baseline/" + table, Incarnation: log.Incarnation}
}

// SplitBaselineCursors separates a stream's committed log positions from the
// baseline cursors stored beside them, by table. A cursor stored beside
// another log is incomparable.
func SplitBaselineCursors(log filament.DomainKey, codec string, committed filament.DomainPositions) (filament.DomainPositions, map[string]BaselineCursor, error) {
	positions := filament.DomainPositions{}
	cursors := map[string]BaselineCursor{}
	for d, p := range committed {
		if p.Codec != codec {
			positions[d] = p
			continue
		}
		table, ok := strings.CutPrefix(d.Domain, log.Domain+"/baseline/")
		if !ok || table == "" || d.Incarnation != log.Incarnation {
			return nil, nil, filament.ErrPositionIncomparable
		}
		c, err := ParseBaselineCursor(codec, p)
		if err != nil {
			return nil, nil, err
		}
		cursors[table] = c
	}
	return positions, cursors, nil
}

// DropBaselineCursors removes the cursors of tables that must be read again in
// full, and reports whether there were any. A pending member with a cursor
// resumes it, so a member that is reset must lose its own.
func DropBaselineCursors(committed filament.DomainPositions, tables []string) bool {
	before := len(committed)
	for log := range maps.Clone(committed) {
		for _, table := range tables {
			delete(committed, BaselineDomain(log, table))
		}
	}
	return len(committed) < before
}

// BaselineUnfinished reports whether committed holds a baseline cursor for
// table, beside any log, that is not done. A cursor that does not parse
// counts as unfinished.
func BaselineUnfinished(committed filament.DomainPositions, table string) bool {
	for log := range committed {
		p, ok := committed[BaselineDomain(log, table)]
		if !ok {
			continue
		}
		if c, err := ParseBaselineCursor(p.Codec, p); err != nil || !c.Done {
			return true
		}
	}
	return false
}

// PlanBaselines chooses the tables a session reads baselines for. A stream
// with no certified log position reads every table. A running stream reads its
// pending members and resumes any baseline a cursor left unfinished. A pending
// member whose cursor finished is read again in full.
func PlanBaselines(opts filament.StreamOpenOpts, cursors map[string]BaselineCursor, fresh bool) []BaselineTable {
	var tables []BaselineTable
	for _, resource := range opts.Resources {
		status, member := opts.Membership[resource]
		pending := member && status == filament.ReplicationStreamResourcePending
		cursor, resumed := cursors[resource]
		unfinished := resumed && !cursor.Done
		if !fresh && !pending && !unfinished {
			continue
		}
		t := BaselineTable{Name: resource, Activate: pending, Generation: cursor.Generation}
		if unfinished && !cursor.Planned() {
			t.Cursor = &cursor
		}
		t.Rejoins = pending && !fresh && t.Cursor == nil
		tables = append(tables, t)
	}
	return tables
}

// PendingMembers lists the selected resources that have no baseline yet.
func PendingMembers(opts filament.StreamOpenOpts) []string {
	var pending []string
	for _, resource := range opts.Resources {
		status, ok := opts.Membership[resource]
		if !ok || status != filament.ReplicationStreamResourcePending {
			continue
		}
		pending = append(pending, resource)
	}
	return pending
}

// Decode reads the cursor's anchor and token into a source's own types,
// rejecting fields they do not have. A nil target skips its part.
func (c BaselineCursor) Decode(anchor, token any) error {
	for _, part := range []struct {
		name string
		raw  json.RawMessage
		into any
	}{{"anchor", c.Anchor, anchor}, {"token", c.Token, token}} {
		if part.into == nil {
			continue
		}
		if len(part.raw) == 0 {
			return fmt.Errorf("%w: %s missing", ErrInvalidBaselineCursor, part.name)
		}
		dec := json.NewDecoder(bytes.NewReader(part.raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(part.into); err != nil {
			return fmt.Errorf("%w: %s: %w", ErrInvalidBaselineCursor, part.name, err)
		}
	}
	return nil
}

// Encode sets the cursor's anchor and token from a source's own types.
func (c *BaselineCursor) Encode(anchor, token any) error {
	var err error
	if c.Anchor, err = json.Marshal(anchor); err != nil {
		return err
	}
	c.Token, err = json.Marshal(token)
	return err
}
