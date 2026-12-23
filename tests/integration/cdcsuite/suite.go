//go:build integration

// Package cdcsuite is the shared integration suite for continuous CDC
// sources. A source passes it through an Adapter that knows the database's
// SQL and the source's configuration. The suite drives the source through a
// stream pipeline and checks that the destination ends equal to the table.
//
// Run covers a stream's life: baselines under churn, restarts, rewrites,
// tables read again, empty tables and several tables. Matrix crosses every
// kind of change with where its row stands in the baseline, when it commits,
// how the worker dies and how the table is laid out.
//
// Both run against a destination a baseline empties, one it cannot, and the
// Iceberg sink in both update modes. Each fails on a key held twice, which is
// what a row wrongly marked as a new key becomes in a sink that appends it.
package cdcsuite

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
)

// OpKind is one kind of statement.
type OpKind string

// The statements a suite transaction is made of.
const (
	// Insert adds ID with Value.
	Insert OpKind = "insert"
	// Update sets ID's value to Value.
	Update OpKind = "update"
	// Touch changes ID's note and leaves its value as it is.
	Touch OpKind = "touch"
	// Delete removes ID.
	Delete OpKind = "delete"
	// Rekey changes ID's key to To.
	Rekey OpKind = "rekey"
	// Savepoint starts a savepoint, and Undo rolls back to it.
	Savepoint OpKind = "savepoint"
	Undo      OpKind = "undo"
)

// Op is one statement.
type Op struct {
	Kind   OpKind
	ID, To int64
	Value  string
}

// Txn is one source transaction.
type Txn struct {
	Ops      []Op
	Rollback bool
}

// Tx is an open source transaction. A failed Apply leaves End to roll back.
type Tx interface {
	Apply(ctx context.Context, table string, op Op) error
	End(ctx context.Context, commit bool) error
}

// Adapter connects the suite to one source and its database. Its tables have
// a unique id in their key, a value text and a note. They may have more.
// Except for NewSource, streams that run at once share it.
type Adapter interface {
	// NewSource returns a configured source whose baselines read a small part
	// of a table per window. The suite tears it down.
	NewSource(t *testing.T, ctx context.Context) filament.StreamSource
	// CreateTable creates table with ids [0, rows) in storage order, set up
	// for CDC.
	CreateTable(ctx context.Context, table string, rows int) error
	Begin(ctx context.Context) (Tx, error)
	// Rows reads the table as id to value, with ids as the source emits them.
	Rows(ctx context.Context, table string) (map[string]string, error)
	// BaselineCodec names the source's baseline cursor codec.
	BaselineCodec() string
	// Cleanup releases what a stream over table left on the server, such as
	// a replication slot. It runs after the stream closes.
	Cleanup(ctx context.Context, table string)
}

// Rewriter is an Adapter whose database can rewrite a table in place, which
// moves its rows and must start its baseline over.
type Rewriter interface {
	Rewrite(ctx context.Context, table string) error
}

// Evolver is an Adapter that can add a column to a captured table, so that
// changes logged before it no longer fit the table.
type Evolver interface {
	AddColumn(ctx context.Context, table string) error
}

// Staller is an Adapter whose database can log a commit that readers do not
// see yet. From Stall until release, no commit becomes visible.
type Staller interface {
	Stall(ctx context.Context) (release func() error, err error)
}

// Options tunes the suite to a source.
type Options struct {
	// Rows per table, at least minRows. They should span 5 or more windows.
	Rows int
	// ExpectOwed requires some window to owe a merge to its next epoch,
	// which a source that splits windows by row age does under churn.
	ExpectOwed bool
	// Streams is how many streams run at once, 1 when zero.
	Streams int
	// StallUnordered says windows may read on past a stalled commit before
	// the log reads it, as when the log's head is what readers see. The
	// stalled scenarios then check that the tables end equal.
	StallUnordered bool
}

// minRows is the most rows a scenario names by id: resync deletes from up to
// 479.
const minRows = 480

// Run runs every scenario against the adapter and every destination.
func Run(t *testing.T, a Adapter, opts Options) {
	if opts.Rows < minRows {
		t.Fatalf("%d rows, want at least %d", opts.Rows, minRows)
	}
	for _, d := range destinations {
		t.Run(d.name, func(t *testing.T) {
			name := func(s string) string { return "cdcsuite_" + s }
			t.Run("windows", func(t *testing.T) { testWindows(t, a, opts, d.open(t), name("windows")) })
			t.Run("restarts", func(t *testing.T) { testRestarts(t, a, opts, d.open) })
			t.Run("crowded", func(t *testing.T) { testCrowded(t, a, opts, d.open(t), name("crowded")) })
			t.Run("storm", func(t *testing.T) { testStorm(t, a, opts, d.open) })
			if r, ok := a.(Rewriter); ok {
				t.Run("reanchor", func(t *testing.T) { testReanchor(t, a, r, opts, d.open) })
			}
			if s, ok := a.(Staller); ok {
				t.Run("stalled", func(t *testing.T) { testStalled(t, a, s, opts, d.open(t), name("stalled"), false) })
				t.Run("stalled-restart", func(t *testing.T) { testStalled(t, a, s, opts, d.open(t), name("stalled_restart"), true) })
			}
			t.Run("resync", func(t *testing.T) { testResync(t, a, opts, d.open(t), name("resync")) })
			t.Run("quiet", func(t *testing.T) { testQuiet(t, a, opts, d.open(t), name("quiet")) })
			t.Run("joined", func(t *testing.T) { testJoined(t, a, opts, d.open(t), name("joined")) })
			if e, ok := a.(Evolver); ok {
				t.Run("evolved", func(t *testing.T) { testEvolved(t, a, e, opts, d.open(t), name("evolved")) })
			}
			t.Run("empty", func(t *testing.T) { testEmpty(t, a, opts, d.open(t), name("empty")) })
			t.Run("tables", func(t *testing.T) { testTables(t, a, opts, d.open(t), name("tables")) })
		})
	}
}

// scenario creates a table and a stream over it, not yet open.
func scenario(t *testing.T, a Adapter, opts Options, dst store, table string) *harness {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	t.Cleanup(cancel)
	h := newHarness(ctx, t, a, dst, table)
	h.rows = opts.Rows
	h.must(a.CreateTable(ctx, table, opts.Rows))
	return h
}

// churn changes rows before, inside and past the windows read so far. Each
// round, up to 88, is made once per table.
func churn(h *harness, table string, round int) {
	h.t.Helper()
	if h.churned == nil {
		h.churned = map[string]map[int64]bool{}
	}
	if h.churned[table] == nil {
		h.churned[table] = map[int64]bool{}
	}
	h.churned[table][int64(round)] = true
	var ops []Op
	for id := range int64(h.rows) {
		deleted := h.churned[table][id%89] && id%89 != int64(round)
		if id%97 == int64(round) && !deleted {
			ops = append(ops, Op{Kind: Update, ID: id, Value: fmt.Sprintf("u%d-%d", round, id)})
		}
		if id%89 == int64(round) {
			ops = append(ops, Op{Kind: Delete, ID: id})
		}
	}
	for i := range int64(10) {
		ops = append(ops, Op{Kind: Insert, ID: int64(100000+round*100) + i, Value: fmt.Sprintf("i%d", round)})
	}
	h.transact(table, Txn{Ops: ops})
}

// A table read in many windows while it changes lands as the table ends, and
// empties the destination once.
func testWindows(t *testing.T, a Adapter, opts Options, dst store, table string) {
	h := scenario(t, a, opts, dst, table)
	h.open()
	for round := 1; !h.baseline.Done; round++ {
		h.step()
		if round%2 == 0 {
			churn(h, table, round)
		}
		if h.epoch > 2000 {
			t.Fatal("baseline never finished")
		}
	}
	h.settle()
	h.assertTables(table)
	if h.windows < 4 {
		t.Fatalf("baseline took %d windows, want several", h.windows)
	}
	if m, ok := dst.(*memory); ok && !m.keep && m.truncates != 1 {
		t.Fatalf("truncates = %d, want 1", m.truncates)
	}
	if opts.ExpectOwed && !h.owed {
		t.Fatal("no window owed a merge under churn")
	}
}

// A worker that dies once, at any early epoch and however far the epoch got,
// resumes the baseline and lands the same table.
func testRestarts(t *testing.T, a Adapter, opts Options, open func(*testing.T) store) {
	for _, c := range crashes {
		for at := 1; at <= 8; at++ {
			t.Run(fmt.Sprintf("%s/%d", c, at), func(t *testing.T) {
				table := fmt.Sprintf("cdcsuite_restart_%s_%d", c, at)
				h := scenario(t, a, opts, open(t), table)
				h.open()
				for epoch := 1; epoch < at; epoch++ {
					h.cover(noCrash)
					if epoch%2 == 0 {
						churn(h, table, epoch)
					}
				}
				h.cover(c)
				h.close()
				churn(h, table, 50)
				h.reopen()
				h.settle()
				h.assertTables(table)
			})
		}
	}
}

// A window whose range gained rows after it was planned lands, and its worker
// dies before the epoch is certified. The range then loses rows, so a replay
// that stopped at a count of rows would stop at another key than the landing.
func testCrowded(t *testing.T, a Adapter, opts Options, dst store, table string) {
	h := scenario(t, a, opts, dst, table)
	each := func(kind OpKind, from, to int64) Txn {
		var txn Txn
		for id := from; id < to; id++ {
			txn.Ops = append(txn.Ops, Op{Kind: kind, ID: id, Value: "again"})
		}
		return txn
	}
	h.transact(table, each(Delete, 10, 20))
	h.open()
	for h.windows == 0 {
		h.step()
	}
	h.transact(table, each(Insert, 10, 20))
	h.crashAfterWindow()
	h.transact(table, each(Delete, 0, 5))
	h.reopen()
	h.settle()
	h.assertTables(table)
}

// RunWindowOverflow replays a landed window after its fourth row grows
// enough to push it past the byte limit. grow enlarges IDs in [first, last].
func RunWindowOverflow(t *testing.T, a Adapter, grow func(table string, first, last int)) {
	const table = "cdcsuite_overflow"
	dst := newMemory(false)
	h := scenario(t, a, Options{Rows: 5}, dst, table)
	grow(table, 0, 2)
	h.open()
	h.cover(noCrash) // certify the anchor
	h.crashAfterWindow()
	if got := len(dst.committed.tables[table]); got != 5 || len(dst.committed.landings) != 1 {
		t.Fatalf("before replay got %d rows in %d landings, want 5 in one", got, len(dst.committed.landings))
	}
	grow(table, 3, 3)
	h.reopen()
	h.settle()
	h.assertTables(table)
}

// RunWindowResize replays the first landing with a smaller page size.
func RunWindowResize(t *testing.T, initial, resumed Adapter, windowRows int) {
	const table = "cdcsuite_resize"
	dst := newMemory(false)
	h := scenario(t, initial, Options{Rows: 3 * windowRows}, dst, table)
	h.open()
	h.cover(noCrash) // certify the anchor
	h.crashAfterWindow()
	if got := len(dst.committed.tables[table]); got != windowRows {
		t.Fatalf("landed %d rows before restart, want %d", got, windowRows)
	}
	h.adapter = resumed
	h.reopen()
	h.settle()
	h.assertTables(table)
}

// crashAfterWindow certifies intervening log epochs, then stops after
// the destination commits the next baseline window but before certification.
func (h *harness) crashAfterWindow() {
	for landed := false; !landed; {
		covered := h.read(crashLanded)
		for _, p := range covered.Positions {
			landed = landed || p.Codec == h.adapter.BaselineCodec()
		}
		if !landed && len(covered.Positions) > 0 {
			h.must(h.session.Acknowledge(h.ctx, covered))
			h.certify(covered)
		}
	}
	h.close()
}

// Writers that never pause change the table while windows read it and the
// worker dies at random. It covers the timings the matrix cannot aim at:
// commits during a read.
func testStorm(t *testing.T, a Adapter, opts Options, open func(*testing.T) store) {
	for seed := range uint64(4) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			table := fmt.Sprintf("cdcsuite_storm_%d", seed)
			h := scenario(t, a, opts, open(t), table)
			stop := make(chan struct{})
			errs := make([]error, 3)
			var writers sync.WaitGroup
			for w := range errs {
				writers.Go(func() { errs[w] = storm(h, stop, seed, w, len(errs)) })
			}
			halt := sync.OnceFunc(func() { close(stop); writers.Wait() })
			defer halt()
			h.open()
			h.boundary.MaxRecords = 200
			random := rand.New(rand.NewPCG(seed, 99))
			for reads := 0; !h.baseline.Done && reads < 60; reads++ {
				c := noCrash
				if random.IntN(3) == 0 {
					c = crashes[random.IntN(len(crashes))]
				}
				if covered := h.read(c); c == noCrash || len(covered.Positions) == 0 {
					continue
				}
				h.close()
				h.reopen()
			}
			halt()
			for _, err := range errs {
				h.must(err)
			}
			h.settle()
			h.assertTables(table)
		})
	}
}

// storm writes random transactions over its own share of the ids, so each
// statement's effect is known to apply.
func storm(h *harness, stop <-chan struct{}, seed uint64, writer, writers int) error {
	random := rand.New(rand.NewPCG(seed, uint64(writer)))
	live := map[int64]bool{}
	for id := writer; id < h.rows; id += writers {
		live[int64(id)] = true
	}
	for n := 0; ; n++ {
		select {
		case <-stop:
			return nil
		case <-h.ctx.Done():
			return nil
		case <-time.After(time.Duration(random.IntN(8)) * time.Millisecond):
		}
		var ops []Op
		commit, after := random.IntN(8) != 0, map[int64]bool{}
		for range 1 + random.IntN(6) {
			id := int64(random.IntN(h.rows/writers)*writers + writer)
			alive, changed := after[id]
			if !changed {
				alive = live[id]
			}
			value := fmt.Sprintf("s%d-%d-%d", writer, n, len(ops))
			switch {
			case !alive:
				ops, after[id] = append(ops, Op{Kind: Insert, ID: id, Value: value}), true
			case random.IntN(3) == 0:
				ops, after[id] = append(ops, Op{Kind: Delete, ID: id}), false
			default:
				ops = append(ops, Op{Kind: Update, ID: id, Value: value})
			}
		}
		tx, err := h.adapter.Begin(h.ctx)
		if err != nil {
			return err
		}
		if err := applyOps(h.ctx, tx, h.table, ops); err != nil {
			return err
		}
		if err := tx.End(h.ctx, commit); err != nil {
			return err
		}
		if !commit {
			continue
		}
		for id, alive := range after {
			live[id] = alive
		}
	}
}

// A table rewritten during its baseline is anchored again and read in full,
// whether the worker saw it happen or was down.
func testReanchor(t *testing.T, a Adapter, r Rewriter, opts Options, open func(*testing.T) store) {
	for _, owed := range []bool{false, true} {
		for _, down := range []bool{false, true} {
			if owed && (!down || !opts.ExpectOwed) {
				// A held window's snapshot locks the table against a rewrite.
				continue
			}
			t.Run(fmt.Sprintf("owed=%v/down=%v", owed, down), func(t *testing.T) {
				table := fmt.Sprintf("cdcsuite_rewrite_%v_%v", owed, down)
				dst := open(t)
				h := scenario(t, a, opts, dst, table)
				h.open()
				for round := 1; h.epoch < 3 || h.baseline.Owed != owed; round++ {
					// Windows read back to back until the log is due, and an
					// owed cursor clears only at a merge, which waits for
					// the log or the table's end. Waiting out MaxAge lets the
					// log take its turn after every window, so a baseline
					// read faster than that is not owed to its last window.
					time.Sleep(h.boundary.MaxAge)
					h.step()
					churn(h, table, round)
					if h.baseline.Done {
						t.Fatalf("the baseline finished first: %s", cursorJSON(h.baseline))
					}
				}
				if down {
					h.close()
				}
				// The first generation landed these rows.
				h.transact(table, Txn{Ops: []Op{{Kind: Delete, ID: 0}, {Kind: Delete, ID: 20}, {Kind: Delete, ID: 21}}})
				h.transact(table, Txn{Ops: []Op{{Kind: Insert, ID: 0, Value: "again"}}})
				h.must(r.Rewrite(h.ctx, table))
				churn(h, table, 60)
				if down {
					h.reopen()
				}
				h.settle()
				h.assertTables(table)
				if h.baseline.Generation != 2 {
					t.Fatalf("generation = %d, want a second anchor", h.baseline.Generation)
				}
			})
		}
	}
}

// A change the stream delivered but readers do not see yet holds back the
// window that would land its row as it was.
func testStalled(t *testing.T, a Adapter, s Staller, opts Options, dst store, table string, restart bool) {
	h := scenario(t, a, opts, dst, table)
	h.open()
	h.step()
	// The last row leaves the log several windows to deliver the change in.
	row := int64(h.rows) - 1
	release, err := s.Stall(h.ctx)
	h.must(err)
	release = sync.OnceValue(release)
	defer func() { _ = release() }()
	committed := make(chan error, 1)
	go func() {
		committed <- transact(h.ctx, a, table, Txn{Ops: []Op{{Kind: Delete, ID: row - 1}, {Kind: Update, ID: row, Value: "stalled"}}})
	}()
	time.Sleep(500 * time.Millisecond)
	// Both paths read past a stalled commit, so the commit must stall.
	select {
	case err := <-committed:
		t.Fatalf("the change did not stall: %v", err)
	default:
	}
	if opts.StallUnordered {
		testStalledUnordered(h, release, committed, restart)
		h.assertTables(table)
		return
	}
	for !h.seen[row] {
		h.step()
		select {
		case err := <-committed:
			t.Fatalf("the change did not stall: %v", err)
		default:
		}
	}
	if h.last != afterLog {
		t.Fatal("a window read the row before the log delivered its change")
	}
	// A new session resumes past the change, so the log does not tell it what
	// its windows must see.
	if restart {
		h.restart()
	}
	released := make(chan error, 1)
	go func() {
		time.Sleep(500 * time.Millisecond)
		released <- release()
	}()
	// One of the windows left holds the row.
	h.until("the baseline never finished", func() bool { return h.baseline.Done })
	h.must(<-released)
	h.must(<-committed)
	h.settle()
	h.assertTables(table)
}

// testStalledUnordered reads on during the stall. A window that reads the
// stalled rows must not land them as they were before the change. One that
// waits for the change waits for the release, so the release is set before
// any read.
func testStalledUnordered(h *harness, release func() error, committed <-chan error, restart bool) {
	h.t.Helper()
	released := make(chan error, 1)
	go func() {
		time.Sleep(2 * time.Second)
		released <- release()
	}()
	for range 3 {
		h.step()
	}
	if restart {
		h.restart()
	}
	h.until("the baseline never finished", func() bool { return h.baseline.Done })
	h.must(<-released)
	h.must(<-committed)
	h.settle()
}

// Tables read again on a running stream end equal to their sources, without
// the rows deleted while the changes waited, and with the one inserted again.
// The second table waits behind the first, so its changes are read before its
// baseline starts.
func testResync(t *testing.T, a Adapter, opts Options, dst store, table string) {
	h := scenario(t, a, opts, dst, table)
	second := table + "_b"
	h.must(a.CreateTable(h.ctx, second, opts.Rows))
	h.opts.Resources = []string{table, second}
	h.open()
	h.settle()
	for _, name := range h.opts.Resources {
		h.transact(name, Txn{Ops: []Op{{Kind: Delete, ID: 0}, {Kind: Delete, ID: 1}, {Kind: Delete, ID: 300}, {Kind: Delete, ID: 301}}})
		h.transact(name, Txn{Ops: []Op{{Kind: Insert, ID: 1, Value: "again"}, {Kind: Insert, ID: 300, Value: "again"}}})
	}
	h.resync(table, second)
	for reads := int64(0); h.opts.Membership[table] == filament.ReplicationStreamResourcePending; reads++ {
		h.step()
		if reads < 80 {
			for _, name := range h.opts.Resources {
				h.transact(name, Txn{Ops: []Op{{Kind: Delete, ID: reads + 10}, {Kind: Delete, ID: reads + 400}}})
			}
		}
		if reads > 2000 {
			t.Fatal("the first table never finished")
		}
	}
	// A restart here resumes a table still waiting for its baseline.
	h.restart()
	h.settle()
	h.assertTables(table, second)
	if h.opts.Membership[second] != filament.ReplicationStreamResourceActive {
		t.Fatal("the second table was not activated")
	}
}

// A table nothing writes to can be read again at the same log position as
// before, also when the last read of it did not finish. Its windows must not
// be taken for those that landed then.
func testQuiet(t *testing.T, a Adapter, opts Options, dst store, table string) {
	h := scenario(t, a, opts, dst, table)
	read := func() { h.until("the baseline never finished", func() bool { return !h.pending() }) }
	h.open()
	read()
	for range 2 {
		h.resync(table)
		read()
		h.assertTables(table)
	}
	h.resync(table)
	windows := h.windows
	h.until("no window was read", func() bool { return h.windows >= windows+2 })
	if !h.pending() {
		t.Fatal("the baseline finished before it was interrupted")
	}
	h.resync(table)
	read()
	h.assertTables(table)
}

// A transaction that wrote to a table before it joined a running stream, and
// commits after, is not lost. The log may never carry what it wrote first. The
// rest of the stream does not wait for it.
func testJoined(t *testing.T, a Adapter, opts Options, dst store, table string) {
	h := scenario(t, a, opts, dst, table)
	second := table + "_b"
	h.must(a.CreateTable(h.ctx, second, opts.Rows))
	h.open()
	h.settle()
	tx, err := a.Begin(h.ctx)
	h.must(err)
	defer func() { _ = tx.End(h.ctx, false) }()
	h.must(applyOps(h.ctx, tx, second, []Op{{Kind: Insert, ID: 700000, Value: "early"}, {Kind: Update, ID: 5, Value: "early"}, {Kind: Delete, ID: 6}}))
	h.opts.Resources = []string{table, second}
	h.resync(second)
	for id := int64(600000); id < 600005; id++ {
		h.transact(table, Txn{Ops: []Op{{Kind: Insert, ID: id, Value: "meanwhile"}}})
		h.until("the stream waited for the joining table", func() bool { return h.seen[id] })
	}
	for range 30 {
		h.step()
	}
	h.must(tx.End(h.ctx, true))
	h.settle()
	h.assertTables(table, second)
}

// A table whose columns changed while its changes were pending can be read
// again: the changes that no longer fit it do not stop the stream.
func testEvolved(t *testing.T, a Adapter, e Evolver, opts Options, dst store, table string) {
	h := scenario(t, a, opts, dst, table)
	h.open()
	h.settle()
	churn(h, table, 5)
	h.must(e.AddColumn(h.ctx, table))
	churn(h, table, 6)
	h.resync(table)
	h.settle()
	churn(h, table, 7)
	h.settle()
	h.assertTables(table)
}

// An empty table lands as one epoch, and a session closed before its first
// read releases what it opened.
func testEmpty(t *testing.T, a Adapter, opts Options, dst store, table string) {
	opts.Rows = 0
	h := scenario(t, a, opts, dst, table)
	h.open()
	h.close()
	h.open()
	if c := h.step(); len(c.Positions) != 2 || !h.baseline.Done {
		t.Fatalf("empty baseline coverage = %v", c)
	}
	h.assertTables(table)
	churn(h, table, 1)
	h.settle()
	h.assertTables(table)
}

// A stream that restarts during its first table's baseline still owes the
// tables it has not started, and lands them.
func testTables(t *testing.T, a Adapter, opts Options, dst store, table string) {
	h := scenario(t, a, opts, dst, table)
	second, third := table+"_b", table+"_c"
	h.must(a.CreateTable(h.ctx, second, opts.Rows))
	h.must(a.CreateTable(h.ctx, third, 0))
	h.opts.Resources = []string{table, second, third}
	h.open()
	if c := h.step(); len(c.Positions) == 0 {
		t.Fatal("the first read landed no window")
	}
	h.restart()
	for _, name := range h.opts.Resources[:2] {
		churn(h, name, 3)
	}
	// One transaction over every table.
	tx, err := a.Begin(h.ctx)
	h.must(err)
	for _, name := range h.opts.Resources {
		h.must(applyOps(h.ctx, tx, name, []Op{{Kind: Insert, ID: 500000, Value: "together"}}))
	}
	h.must(tx.End(h.ctx, true))
	h.settle()
	h.assertTables(h.opts.Resources...)
}
