//go:build integration

package cdcsuite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/pipeline"
	"github.com/galaxy-io/filament/streamkit"
)

// crash is how far an epoch got when its worker died.
type crash string

const (
	// noCrash certifies the epoch and goes on.
	noCrash crash = ""
	// crashCertified dies after the epoch was certified.
	crashCertified crash = "certified"
	// crashLanded dies after the destination committed and before the epoch
	// was certified, so it is read again over its own rows.
	crashLanded crash = "landed"
	// crashLost dies before the destination committed.
	crashLost crash = "lost"
)

var crashes = []crash{crashCertified, crashLanded, crashLost}

// moment is where a stream stands when a change is made.
type moment string

const (
	// atStart is before the first window, so before the table's anchor.
	atStart moment = "start"
	// afterLog follows a read of the log, between two windows.
	afterLog moment = "log"
	// afterWindow follows a window that owes nothing.
	afterWindow moment = "window"
	// afterLanding is between a window's landing and the merge it owes.
	afterLanding moment = "landing"
	// afterBaseline follows the last window.
	afterBaseline moment = "baseline"
)

// sentinels is where the ids of the rows that mark the log's end start.
const sentinels = 900000000

// harness drives one stream through a pipeline into a store, and keeps
// committed positions the way the runner's store does: merged by domain,
// never removed.
type harness struct {
	t        *testing.T
	ctx      context.Context
	adapter  Adapter
	table    string
	rows     int
	boundary filament.Boundary
	src      filament.StreamSource
	opts     filament.StreamOpenOpts
	dst      store
	session  filament.StreamSession
	p        *pipeline.Pipeline
	// opened says dst has a sink session to close.
	opened    bool
	epoch     int64
	bound     bool
	committed filament.DomainPositions
	// baseline is the last committed cursor read, and owed records that some
	// window owed a merge.
	baseline streamkit.BaselineCursor
	owed     bool
	// windows counts the certified epochs that read a window, not those that
	// only merged what windows owed.
	windows int
	// last is the kind of the last epoch.
	last moment
	// seen are the ids the destination was sent since it was last emptied.
	// sent is seen with the epoch being read.
	seen, sent map[int64]bool
	sentinel   int64
	// churned are the rounds of churn each table has had.
	churned map[string]map[int64]bool
}

func newHarness(ctx context.Context, t *testing.T, a Adapter, dst store, table string) *harness {
	t.Helper()
	h := &harness{
		t: t, ctx: ctx, adapter: a, table: table, src: a.NewSource(t, ctx), dst: dst, committed: filament.DomainPositions{},
		boundary: filament.Boundary{MaxRecords: 1, MaxWait: 100 * time.Millisecond, MaxAge: 100 * time.Millisecond},
		opts:     filament.StreamOpenOpts{Resources: []string{table}, Attempt: filament.AttemptRef{RunID: "run", ExecutionID: "exec", StreamID: table, Generation: 1, Token: 1}, CheckAuthority: func(context.Context) error { return nil }},
		last:     atStart, seen: map[int64]bool{}, sent: map[int64]bool{},
	}
	t.Cleanup(func() {
		_ = h.shut(context.Background())
		h.teardown()
		a.Cleanup(context.Background(), table)
	})
	return h
}

func (h *harness) must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

// transact applies one source transaction.
func (h *harness) transact(table string, txn Txn) {
	h.t.Helper()
	h.must(transact(h.ctx, h.adapter, table, txn))
}

func transact(ctx context.Context, a Adapter, table string, txn Txn) error {
	tx, err := a.Begin(ctx)
	if err != nil {
		return err
	}
	if err := applyOps(ctx, tx, table, txn.Ops); err != nil {
		return err
	}
	return tx.End(ctx, !txn.Rollback)
}

func applyOps(ctx context.Context, tx Tx, table string, ops []Op) error {
	for _, op := range ops {
		if err := tx.Apply(ctx, table, op); err != nil {
			_ = tx.End(ctx, false)
			return fmt.Errorf("%s %d: %w", op.Kind, op.ID, err)
		}
	}
	return nil
}

// parseID reads an id whatever its column's type pads it with.
func parseID(s string) int64 {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return -1
	}
	return id
}

func (h *harness) teardown() {
	if src, ok := h.src.(interface{ Teardown(context.Context) error }); ok {
		_ = src.Teardown(context.Background())
	}
}

func (h *harness) open() {
	h.t.Helper()
	if h.dst.retains() {
		h.opts.Retains = map[string]bool{}
		for _, table := range h.opts.Resources {
			h.opts.Retains[table] = true
		}
	}
	schemas, policies := map[string]filament.RecordSchema{}, map[string]filament.WritePolicy{}
	for _, table := range h.opts.Resources {
		schema, err := h.src.(interface {
			Schema(context.Context, string) (filament.RecordSchema, error)
		}).Schema(h.ctx, table)
		h.must(err)
		policy := filament.WritePolicyForIngestion(filament.IngestionCDCMerge)
		policy.Resource, policy.Keys = table, schema.PrimaryKey
		schemas[table], policies[table] = schema, policy
	}
	var err error
	h.session, err = h.src.OpenStream(h.ctx, h.opts)
	h.must(err)
	sink, err := h.dst.open(h.ctx, schemas)
	h.must(err)
	h.opened = true
	h.p, err = pipeline.NewStream(pipeline.Config{Sink: h.observe(sink), WritePolicies: policies}, filament.OrderingGlobalStrict)
	h.must(err)
	h.p.Start(h.ctx)
	h.epoch, h.bound = 0, false
}

func (h *harness) close() {
	h.t.Helper()
	h.must(h.shut(h.ctx))
}

// shut closes what is open of the source session, the pipeline and the
// destination, each whether or not the others fail.
func (h *harness) shut(ctx context.Context) error {
	session, p, opened := h.session, h.p, h.opened
	h.session, h.p, h.opened = nil, nil, false
	var errs []error
	if session != nil {
		errs = append(errs, session.Close(ctx))
	}
	if p != nil {
		p.CloseIngest(nil)
		errs = append(errs, p.Wait())
	}
	if opened {
		errs = append(errs, h.dst.close(ctx))
	}
	return errors.Join(errs...)
}

// reopen opens a closed stream from the committed positions, as a new attempt
// with a new source.
func (h *harness) reopen() {
	h.t.Helper()
	h.teardown()
	h.src = h.adapter.NewSource(h.t, h.ctx)
	h.opts.CommittedPositions = maps.Clone(h.committed)
	h.opts.Attempt.Token++
	h.open()
}

func (h *harness) restart() {
	h.t.Helper()
	h.close()
	h.reopen()
}

// resync reopens the stream with tables reset to pending and without their
// cursors, as a run that asks to read them again does.
func (h *harness) resync(tables ...string) {
	h.t.Helper()
	h.opts.MembershipRevision = 1
	h.opts.Membership = map[string]filament.ReplicationStreamResourceStatus{}
	for _, table := range h.opts.Resources {
		h.opts.Membership[table] = filament.ReplicationStreamResourceActive
	}
	for _, table := range tables {
		h.opts.Membership[table] = filament.ReplicationStreamResourcePending
	}
	h.close()
	streamkit.DropBaselineCursors(h.committed, tables)
	if slices.Contains(tables, h.table) {
		h.baseline = streamkit.BaselineCursor{}
	}
	h.reopen()
}

// read reads one epoch as far as c lets it get. An idle log read covers
// nothing and leaves the epoch open for the next. A crashed epoch leaves the
// stream for the caller to close and reopen.
func (h *harness) read(c crash) filament.Coverage {
	h.t.Helper()
	if !h.bound {
		h.epoch++
		h.must(h.p.BindEpoch(filament.EpochRef{Attempt: h.opts.Attempt, Epoch: h.epoch, MembershipRevision: 1}))
		h.must(h.dst.begin(h.ctx))
		h.bound, h.sent = true, maps.Clone(h.seen)
	}
	coverage, err := h.session.Read(h.ctx, h.p.Records().(filament.StreamRecordSink), h.boundary)
	h.must(err)
	if len(coverage.Positions) == 0 {
		h.last = afterLog
		return coverage
	}
	h.bound = false
	_, err = h.p.SealEpoch()
	h.must(err)
	if c == crashLost {
		return coverage
	}
	h.must(h.dst.commit(h.ctx))
	h.seen = h.sent
	if c == crashLanded {
		return coverage
	}
	h.must(h.session.Acknowledge(h.ctx, coverage))
	h.certify(coverage)
	return coverage
}

// certify records a certified epoch.
func (h *harness) certify(c filament.Coverage) {
	h.t.Helper()
	maps.Copy(h.committed, c.Positions)
	h.last = afterLog
	for domain, p := range c.Positions {
		if p.Codec != h.adapter.BaselineCodec() || !strings.HasSuffix(domain.Domain, "/baseline/"+h.table) {
			continue
		}
		cursor, err := streamkit.ParseBaselineCursor(p.Codec, p)
		h.must(err)
		if cursor.Planned() {
			continue
		}
		if cursor.Owed || !h.baseline.Owed {
			h.windows++
		}
		h.baseline = cursor
		h.owed = h.owed || cursor.Owed
		h.last = afterWindow
		if cursor.Owed {
			h.last = afterLanding
		}
	}
	if h.baseline.Done {
		h.last = afterBaseline
	}
	for _, table := range c.Activated {
		if h.opts.Membership != nil {
			h.opts.Membership[table] = filament.ReplicationStreamResourceActive
		}
	}
}

// step reads and certifies one epoch.
func (h *harness) step() filament.Coverage {
	h.t.Helper()
	return h.read(noCrash)
}

// cover reads until an epoch covers something, and takes that one as far as c
// lets it get.
func (h *harness) cover(c crash) {
	h.t.Helper()
	for range 100 {
		if len(h.read(c).Positions) > 0 {
			return
		}
	}
	h.t.Fatalf("no epoch to read: %s", cursorJSON(h.baseline))
}

// pending reports a baseline the stream still owes.
func (h *harness) pending() bool {
	owed := !h.baseline.Done
	for domain, p := range h.committed {
		if p.Codec != h.adapter.BaselineCodec() {
			continue
		}
		cursor, err := streamkit.ParseBaselineCursor(p.Codec, p)
		if err != nil {
			h.t.Fatalf("%v: %v", domain, err)
		}
		owed = owed || !cursor.Done
	}
	for _, status := range h.opts.Membership {
		owed = owed || status == filament.ReplicationStreamResourcePending
	}
	return owed
}

// settle reads until every baseline is done, then until the log delivers a row
// written after that. Silence would prove nothing: a busy server can take any
// time to send its next change.
func (h *harness) settle() {
	h.t.Helper()
	h.until("the baseline never finished", func() bool { return !h.pending() })
	h.sentinel++
	last := int64(sentinels) + h.sentinel
	h.transact(h.table, Txn{Ops: []Op{{Kind: Insert, ID: last, Value: "sentinel"}}})
	h.until("the log never caught up", func() bool { return h.seen[last] })
}

func (h *harness) until(otherwise string, done func() bool) {
	h.t.Helper()
	for reads := 0; !done(); reads++ {
		if reads > 5000 {
			h.t.Fatalf("%s: %s", otherwise, cursorJSON(h.baseline))
		}
		h.step()
	}
}

// diverged compares a table's committed destination with its source, and
// names each difference through label.
func (h *harness) diverged(table string, label func(id string) string) []string {
	h.t.Helper()
	got, err := h.dst.rows(h.ctx, table)
	if err != nil {
		return []string{err.Error()}
	}
	want, err := h.adapter.Rows(h.ctx, table)
	h.must(err)
	var diff []string
	for id, v := range want {
		held, ok := got[id]
		switch {
		case !ok:
			diff = append(diff, "missing "+label(id))
		case held != v:
			diff = append(diff, fmt.Sprintf("stale %s: %.40q, want %.40q", label(id), held, v))
		}
	}
	for id := range got {
		if _, ok := want[id]; !ok {
			diff = append(diff, "extra "+label(id))
		}
	}
	slices.Sort(diff)
	return diff
}

// assertTables compares tables with their sources.
func (h *harness) assertTables(tables ...string) {
	h.t.Helper()
	for _, table := range tables {
		if diff := h.diverged(table, func(id string) string { return id }); len(diff) > 0 {
			h.t.Fatalf("%s diverged in %d rows: %v", table, len(diff), diff[:min(30, len(diff))])
		}
	}
}

// observe records the ids a sink session is sent.
func (h *harness) observe(sink filament.Sink) filament.Sink {
	o := observer{Sink: sink, h: h}
	if b, ok := sink.(filament.BaselineSink); ok {
		return baselineObserver{observer: o, baseline: b}
	}
	return o
}

type observer struct {
	filament.Sink
	h *harness
}

func (o observer) Apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	if b.Resource == o.h.table {
		id, _, err := columns(b.Rows().Schema())
		if err != nil {
			return filament.WriteReceipt{}, err
		}
		for i := range int(b.NumRows()) {
			o.h.sent[parseID(b.Rows().Column(id).ValueStr(i))] = true
		}
	}
	return o.Sink.Apply(ctx, b, opts)
}

type baselineObserver struct {
	observer
	baseline filament.BaselineSink
}

func (o baselineObserver) Truncate(ctx context.Context, resource string) error {
	if resource == o.h.table {
		o.h.sent = map[int64]bool{}
	}
	return o.baseline.Truncate(ctx, resource)
}

// cursorJSON is for messages.
func cursorJSON(c streamkit.BaselineCursor) string {
	b, _ := json.Marshal(c)
	return string(b)
}
