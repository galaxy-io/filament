package streamkit

import (
	"context"
	"errors"
	"testing"

	"github.com/galaxy-io/filament"
)

// fakeReader reads windows of a table with a fixed number of them.
type fakeReader struct {
	windows int
	hold    bool
	skip    bool
	held    bool
	closed  bool
	cursors []*BaselineCursor
}

func (r *fakeReader) ReadWindow(ctx context.Context, w *BaselineWindow) (BaselineCursor, error) {
	r.cursors = append(r.cursors, w.Cursor)
	c := BaselineCursor{Generation: w.NextGeneration(), Anchor: []byte(`{}`)}
	if w.Cursor != nil {
		c = *w.Cursor
	}
	if r.skip {
		return c, nil
	}
	if err := w.Begin(ctx, c); err != nil {
		return c, err
	}
	r.held = r.hold && !r.held
	c.Done = c.Seq+1 >= r.windows
	return c, nil
}

func (r *fakeReader) Holding() bool         { return r.held }
func (r *fakeReader) Close(context.Context) { r.closed = true }

func newTestBaselines(r *fakeReader, tables ...BaselineTable) *Baselines {
	return NewBaselines(BaselinesOptions{Domain: logDomain, Codec: testBaselineCodec, Tables: tables, Reader: r, MembershipRevision: 7})
}

func kinds(controls []filament.Control) []filament.ControlKind {
	out := make([]filament.ControlKind, len(controls))
	for i, c := range controls {
		out[i] = c.Kind
	}
	return out
}

// Windows alternate with log reads, the first truncates, and the last
// activates a pending member.
func TestBaselinesTurns(t *testing.T) {
	r := &fakeReader{windows: 2}
	b := newTestBaselines(r, BaselineTable{Name: "t", Activate: true})
	out := &controlLog{}
	c, handled, err := b.Turn(t.Context(), out, logPos(5))
	if err != nil || !handled {
		t.Fatal(handled, err)
	}
	if got := kinds(out.controls); len(got) != 3 || got[0] != filament.TxnBegin || got[1] != filament.Truncate || got[2] != filament.TxnEnd {
		t.Fatalf("first window controls = %v", got)
	}
	cursor, err := ParseBaselineCursor(testBaselineCodec, c.Positions[BaselineDomain(logDomain, "t")])
	if err != nil || cursor.Seq != 1 || cursor.Generation != 1 || cursor.Done || string(c.Positions[logDomain].Value) != "5" {
		t.Fatalf("coverage = %+v cursor = %+v %v", c, cursor, err)
	}
	if _, handled, _ := b.Turn(t.Context(), out, logPos(6)); handled {
		t.Fatal("two windows without a log read between")
	}
	out.controls = nil
	c, handled, err = b.Turn(t.Context(), out, logPos(6))
	if err != nil || !handled || len(c.Activated) != 1 {
		t.Fatalf("last window = %+v %v %v", c, handled, err)
	}
	if got := kinds(out.controls); len(got) != 3 || got[1] != filament.TxnEnd || got[2] != filament.MemberActivated || out.controls[2].MembershipRevision != 7 {
		t.Fatalf("last window controls = %v", out.controls)
	}
	if r.cursors[1] == nil || r.cursors[1].Seq != 1 {
		t.Fatalf("second window saw cursor %+v", r.cursors[1])
	}
	for range 2 {
		if _, handled, _ := b.Turn(t.Context(), out, logPos(7)); handled {
			t.Fatal("turn after the baseline finished")
		}
	}
	b.Close(t.Context())
	if !r.closed {
		t.Fatal("reader not closed")
	}
}

// A held window's next epoch comes before the log.
func TestBaselinesHolding(t *testing.T) {
	r := &fakeReader{windows: 3, hold: true}
	b := newTestBaselines(r, BaselineTable{Name: "t"})
	for i := range 2 {
		if _, handled, err := b.Turn(t.Context(), &controlLog{}, logPos(5)); !handled || err != nil {
			t.Fatalf("turn %d handled=%v err=%v", i, handled, err)
		}
	}
	if _, handled, _ := b.Turn(t.Context(), &controlLog{}, logPos(5)); handled {
		t.Fatal("no log read after the held window's epoch")
	}
}

func TestBaselinesRequireATransaction(t *testing.T) {
	b := newTestBaselines(&fakeReader{windows: 1, skip: true}, BaselineTable{Name: "t"})
	if _, _, err := b.Turn(t.Context(), &controlLog{}, logPos(5)); err == nil {
		t.Fatal("accepted a window without a transaction")
	}
}

// A resumed baseline continues its cursor and a new anchor follows the
// certified generation.
func TestBaselinesResumeAndGeneration(t *testing.T) {
	resumed := BaselineCursor{Generation: 3, Seq: 4, Anchor: []byte(`{}`)}
	r := &fakeReader{windows: 9}
	b := newTestBaselines(r, BaselineTable{Name: "a", Cursor: &resumed, Generation: 3}, BaselineTable{Name: "b", Generation: 2})
	out := &controlLog{}
	if _, _, err := b.Turn(t.Context(), out, logPos(5)); err != nil {
		t.Fatal(err)
	}
	for _, c := range out.controls {
		if c.Kind == filament.Truncate {
			t.Fatal("a resumed baseline truncated")
		}
	}
	w := &BaselineWindow{b: b, Cursor: nil}
	b.tables[0].done = true
	if g := w.NextGeneration(); g != 3 {
		t.Fatalf("next generation = %d, want 3", g)
	}
	if NewBaselines(BaselinesOptions{}) != nil {
		t.Fatal("baselines without tables")
	}
}

func TestSplitBaselineCursors(t *testing.T) {
	cursor, err := BaselineCursor{Generation: 1, Anchor: []byte(`{}`)}.Position(testBaselineCodec)
	if err != nil {
		t.Fatal(err)
	}
	committed := filament.DomainPositions{logDomain: logPos(5), BaselineDomain(logDomain, "t"): cursor}
	positions, cursors, err := SplitBaselineCursors(logDomain, testBaselineCodec, committed)
	if err != nil || len(positions) != 1 || len(cursors) != 1 || cursors["t"].Generation != 1 {
		t.Fatalf("split = %v %v %v", positions, cursors, err)
	}
	other := filament.DomainKey{Incarnation: "j", Domain: logDomain.Domain + "/baseline/t"}
	if _, _, err := SplitBaselineCursors(logDomain, testBaselineCodec, filament.DomainPositions{other: cursor}); !errors.Is(err, filament.ErrPositionIncomparable) {
		t.Fatalf("cursor of another incarnation = %v", err)
	}
}

func TestDropBaselineCursors(t *testing.T) {
	committed := filament.DomainPositions{logDomain: logPos(5), BaselineDomain(logDomain, "a"): {}, BaselineDomain(logDomain, "ab"): {}}
	if !DropBaselineCursors(committed, []string{"a", "c"}) || len(committed) != 2 {
		t.Fatalf("committed = %v", committed)
	}
	if _, ok := committed[BaselineDomain(logDomain, "a")]; ok {
		t.Fatal("the reset table kept its cursor")
	}
	if DropBaselineCursors(committed, []string{"a"}) {
		t.Fatal("dropped a cursor that was not there")
	}
}

func TestBaselineUnfinished(t *testing.T) {
	position := func(c BaselineCursor) filament.Position {
		t.Helper()
		p, err := c.Position(testBaselineCodec)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	committed := filament.DomainPositions{
		logDomain:                         logPos(5),
		BaselineDomain(logDomain, "done"): position(BaselineCursor{Generation: 1, Seq: 2, Anchor: []byte(`{}`), Done: true}),
		BaselineDomain(logDomain, "open"): position(BaselineCursor{Generation: 1, Seq: 2, Anchor: []byte(`{}`)}),
		BaselineDomain(logDomain, "bad"):  {Codec: testBaselineCodec, Value: []byte("not json")},
	}
	for table, want := range map[string]bool{"done": false, "open": true, "bad": true, "none": false} {
		if got := BaselineUnfinished(committed, table); got != want {
			t.Errorf("BaselineUnfinished(%s) = %v, want %v", table, got, want)
		}
	}
}

func TestPlanBaselines(t *testing.T) {
	done := BaselineCursor{Generation: 2, Seq: 5, Done: true}
	open := BaselineCursor{Generation: 1, Seq: 2}
	opts := filament.StreamOpenOpts{
		Resources:  []string{"done", "open", "new", "pending"},
		Membership: map[string]filament.ReplicationStreamResourceStatus{"pending": filament.ReplicationStreamResourcePending},
	}
	cursors := map[string]BaselineCursor{"done": done, "open": open, "pending": done}
	planned := PlanBaselines(opts, cursors, false)
	if len(planned) != 2 || planned[0].Name != "open" || planned[0].Cursor == nil || planned[1].Name != "pending" || planned[1].Cursor != nil || !planned[1].Activate || planned[1].Generation != 2 {
		t.Fatalf("running stream plan = %+v", planned)
	}
	if fresh := PlanBaselines(opts, nil, true); len(fresh) != 4 {
		t.Fatalf("fresh plan = %+v", fresh)
	}
}

func TestBaselineCursorDecode(t *testing.T) {
	c := BaselineCursor{Generation: 1}
	if err := c.Encode(map[string]int{"a": 1}, map[string]int{"b": 2}); err != nil {
		t.Fatal(err)
	}
	var anchor struct{ A int }
	var token struct{ B int }
	if err := c.Decode(&anchor, &token); err != nil || anchor.A != 1 || token.B != 2 {
		t.Fatalf("decode = %+v %+v %v", anchor, token, err)
	}
	var strict struct{ B int }
	if err := c.Decode(&strict, nil); !errors.Is(err, ErrInvalidBaselineCursor) {
		t.Fatalf("unknown field = %v", err)
	}
}

// The first epoch plans every table still owed a baseline, so a restart owes
// them too.
func TestBaselinesPlanOwedTables(t *testing.T) {
	r := &fakeReader{windows: 3}
	b := newTestBaselines(r, BaselineTable{Name: "a"}, BaselineTable{Name: "b"}, BaselineTable{Name: "c", Activate: true})
	c, _, err := b.Turn(t.Context(), &controlLog{}, logPos(5))
	if err != nil {
		t.Fatal(err)
	}
	planned, err := ParseBaselineCursor(testBaselineCodec, c.Positions[BaselineDomain(logDomain, "b")])
	if err != nil || !planned.Planned() {
		t.Fatalf("b is not planned: %+v %v", planned, err)
	}
	if _, ok := c.Positions[BaselineDomain(logDomain, "c")]; ok {
		t.Fatal("a pending member needs no planned cursor")
	}
	b.Turn(t.Context(), &controlLog{}, logPos(6)) // the log's turn
	next, _, err := b.Turn(t.Context(), &controlLog{}, logPos(6))
	if err != nil || len(next.Positions) != 2 {
		t.Fatalf("later epochs plan nothing: %+v %v", next, err)
	}

	_, cursors, err := SplitBaselineCursors(logDomain, testBaselineCodec, c.Positions)
	if err != nil {
		t.Fatal(err)
	}
	opts := filament.StreamOpenOpts{Resources: []string{"a", "b", "d"}, Membership: map[string]filament.ReplicationStreamResourceStatus{"a": filament.ReplicationStreamResourceActive, "b": filament.ReplicationStreamResourceActive, "d": filament.ReplicationStreamResourceActive}}
	plan := PlanBaselines(opts, cursors, false)
	if len(plan) != 2 || plan[0].Name != "a" || plan[0].Cursor == nil || plan[1].Name != "b" || plan[1].Cursor != nil {
		t.Fatalf("restart plan = %+v", plan)
	}
}

func TestPlannedBaselineCursor(t *testing.T) {
	p, err := BaselineCursor{}.Position(testBaselineCodec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (BaselineCursor{Seq: 1}).Position(testBaselineCodec); err == nil {
		t.Fatal("a planned cursor with progress")
	}
	later, _ := BaselineCursor{Generation: 1, Seq: 1, Anchor: []byte(`{}`)}.Position(testBaselineCodec)
	if order, err := (BaselineCursorCodec{Name: testBaselineCodec}).Compare(p, later); err != nil || order != filament.PositionBefore {
		t.Fatalf("planned orders first: %v %v", order, err)
	}
}

// A table that rejoins a running stream leaves its turns to the log until the
// log has caught up. One that resumes a cursor does not wait.
func TestBaselinesRejoinWaitsForTheLog(t *testing.T) {
	caughtUp := false
	b := newTestBaselines(&fakeReader{windows: 1}, BaselineTable{Name: "t", Activate: true, Rejoins: true})
	b.follow(func() bool { return caughtUp }, func() bool { return false })
	for range 3 {
		if _, handled, err := b.Turn(t.Context(), &controlLog{}, logPos(5)); handled || err != nil {
			t.Fatalf("baseline started before the log caught up: %v %v", handled, err)
		}
	}
	if !b.Pending() {
		t.Fatal("a waiting table is not pending")
	}
	caughtUp = true
	if c, handled, err := b.Turn(t.Context(), &controlLog{}, logPos(6)); !handled || err != nil || len(c.Activated) != 1 {
		t.Fatalf("turn after the log caught up = %+v %v %v", c, handled, err)
	}
}

type gatedReader struct {
	fakeReader
	ready bool
}

func (r *gatedReader) Ready(context.Context, string) (bool, error) { return r.ready, nil }

func TestBaselinesWaitForTheirReader(t *testing.T) {
	resumed := BaselineCursor{Generation: 1, Seq: 1, Anchor: []byte(`{}`)}
	for name, table := range map[string]BaselineTable{"first read": {Name: "t"}, "rejoins": {Name: "t", Rejoins: true}, "resumed": {Name: "t", Cursor: &resumed, Generation: 1}} {
		r := &gatedReader{fakeReader: fakeReader{windows: 1}}
		b := NewBaselines(BaselinesOptions{Domain: logDomain, Codec: testBaselineCodec, Tables: []BaselineTable{table}, Reader: r})
		if _, handled, err := b.Turn(t.Context(), &controlLog{}, logPos(5)); handled || err != nil {
			t.Fatalf("%s: turn at a closed gate = %v %v", name, handled, err)
		}
		r.ready = true
		if _, handled, err := b.Turn(t.Context(), &controlLog{}, logPos(5)); !handled || err != nil {
			t.Fatalf("%s: turn at an open gate = %v %v", name, handled, err)
		}
	}
}

func TestPlanBaselinesMarksRejoiningTables(t *testing.T) {
	pending := map[string]filament.ReplicationStreamResourceStatus{"t": filament.ReplicationStreamResourcePending}
	opts := filament.StreamOpenOpts{Resources: []string{"t"}, Membership: pending}
	finished := map[string]BaselineCursor{"t": {Generation: 1, Seq: 2, Anchor: []byte(`{}`), Done: true}}
	unfinished := map[string]BaselineCursor{"t": {Generation: 1, Seq: 2, Anchor: []byte(`{}`)}}
	for name, tc := range map[string]struct {
		cursors map[string]BaselineCursor
		fresh   bool
		want    bool
	}{
		"new member":          {nil, false, true},
		"read again":          {finished, false, true},
		"resumed":             {unfinished, false, false},
		"stream's first read": {nil, true, false},
	} {
		if got := PlanBaselines(opts, tc.cursors, tc.fresh); len(got) != 1 || got[0].Rejoins != tc.want {
			t.Errorf("%s: %+v, want rejoins=%v", name, got, tc.want)
		}
	}
}
