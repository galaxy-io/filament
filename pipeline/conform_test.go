package pipeline

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/telemetry"
	"github.com/galaxy-io/filament/transform"
)

var ratioSchema = filament.RecordSchema{Fields: []filament.SchemaField{
	{Name: "id", Logical: filament.LogicalInt16},
	{Name: "ratio", Logical: filament.LogicalFloat64, Nullable: true},
}}

// noSpecials is a sink with no int16 and no float special values.
var noSpecials = conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
	rowmodel.LogicalInt16:   {conform.LandsAs{Logical: rowmodel.LogicalInt32}},
	rowmodel.LogicalFloat64: {conform.Float{}},
}}

// landedSink records what reached Apply: per resource, the id column's type
// and how many ratio values were null.
type landedSink struct {
	scopedSink
	lmu     sync.Mutex
	idTypes map[string]arrow.DataType
	nulls   map[string]int
}

func (s *landedSink) Apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	rows := b.Rows()
	s.lmu.Lock()
	if s.idTypes == nil {
		s.idTypes, s.nulls = map[string]arrow.DataType{}, map[string]int{}
	}
	s.idTypes[b.Resource] = rows.Column(0).DataType()
	s.nulls[b.Resource] += rows.Column(1).NullN()
	s.lmu.Unlock()
	return s.scopedSink.Apply(ctx, b, opts)
}

func runConformance(t *testing.T, sink filament.Sink, conformance *Conformance, policy FailurePolicy, feed func(filament.RecordSink) error) (*collector, *Pipeline, error) {
	t.Helper()
	alloc := memory.NewCheckedAllocator(memory.DefaultAllocator)
	t.Cleanup(func() { alloc.AssertSize(t, 0) })
	c := &collector{}
	p := New(Config{
		Tenant: "t1", Run: "r1", Sink: sink, Emit: c.emit,
		WritePolicies: defaultWritePolicies([]row{rec("good", 0), rec("bad", 0)}),
		Options:       filament.RunOptions{BatchMaxRows: 2},
		FlushInterval: time.Hour,
		Allocator:     alloc,
		Failures:      policy,
		Conformance:   conformance,
	})
	p.Start(context.Background())
	err := feed(p.Records())
	p.CloseIngest(err)
	return c, p, p.Wait()
}

func TestConformMergeDeleteIntoRequiredColumn(t *testing.T) {
	model := ratioSchema.Clone()
	model.PrimaryKey = []string{"id"}
	model.Fields[1].Nullable = false
	sink := &landedSink{}
	policy := filament.WritePolicyForIngestion(filament.IngestionCDCMerge)
	policy.Resource = "orders"
	p := New(Config{
		Tenant: "t1", Run: "r1", Sink: sink,
		WritePolicies: map[string]filament.WritePolicy{"orders": policy},
		Options:       filament.RunOptions{BatchMaxRows: 2}, FlushInterval: time.Hour,
		Conformance: &Conformance{Mode: conform.Enforce, Destinations: map[string]conform.Destination{"orders": {Schema: model}}},
	})
	p.Start(context.Background())
	w, err := p.Records().Builder("orders", 0, model)
	if err != nil {
		t.Fatal(err)
	}
	w.Int16(1)
	w.Null()
	if err := w.EndRow(filament.RowMeta{Op: filament.OpDelete}); err != nil {
		t.Fatal(err)
	}
	w.Int16(2)
	w.Float64(3)
	if err := w.EndRow(filament.RowMeta{Op: filament.OpInsert}); err != nil {
		t.Fatal(err)
	}
	p.CloseIngest(nil)
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	if sink.nulls["orders"] != 1 {
		t.Fatal("expected one delete placeholder at the sink")
	}
}

func pushRatios(in filament.RecordSink, resource string, ratios ...float64) error {
	w, err := in.Builder(resource, 0, ratioSchema)
	if err != nil {
		return err
	}
	for i, r := range ratios {
		w.Int16(int16(i)) //nolint:gosec // a handful of test rows
		w.Float64(r)
		if err := w.EndRow(filament.RowMeta{}); err != nil {
			return err
		}
	}
	return nil
}

func conformed(c *collector, resource string) map[string]int64 {
	out := map[string]int64{}
	for _, f := range c.events() {
		ev, ok := f.Data.(events.BatchConformedEvent)
		if !ok || f.Resource != resource {
			continue
		}
		for _, a := range ev.Alterations {
			out[a.Column+"/"+a.Rule+"/"+a.Action] += a.Values
		}
	}
	return out
}

func TestConformanceFitsBatchesAndCountsAlterations(t *testing.T) {
	sink := &landedSink{}
	c, _, err := runConformance(t, sink, &Conformance{To: noSpecials}, FailurePolicy{}, func(in filament.RecordSink) error {
		if err := pushRatios(in, "good", 1.5, 2.5, 3.5); err != nil {
			return err
		}
		return pushRatios(in, "bad", 1, math.NaN(), math.Inf(1), math.NaN(), 5)
	})
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if got := sink.rowsFor("bad"); got != 5 {
		t.Fatalf("bad rows written: got %d, want 5", got)
	}
	if got := sink.nulls["bad"]; got != 3 {
		t.Errorf("bad nulls at the sink: got %d, want 3", got)
	}
	if got := sink.idTypes["bad"]; got.ID() != arrow.INT32 {
		t.Errorf("id reached the sink as %s, want int32", got)
	}
	got := conformed(c, "bad")
	if got["ratio/float.nan/null"] != 2 || got["ratio/float.infinity/null"] != 1 || len(got) != 2 {
		t.Errorf("bad alterations: %v", got)
	}
	if got := conformed(c, "good"); len(got) != 0 {
		t.Errorf("a batch that fits must publish no alteration, got %v", got)
	}
	// The CRC is taken over the fitted rows, so every batch still verifies.
	if n := c.count(events.IntegrityVerified.Name()); n != 5 {
		t.Errorf("integrity verified %d times, want 5", n)
	}
}

func TestDisabledConformanceQuarantinesTheResource(t *testing.T) {
	sink := &landedSink{}
	c, p, err := runConformance(t, sink, &Conformance{To: noSpecials, Mode: conform.Enforce}, FailurePolicy{Isolate: true}, func(in filament.RecordSink) error {
		if err := pushRatios(in, "good", 1.5, 2.5, 3.5); err != nil {
			return err
		}
		return pushRatios(in, "bad", math.NaN(), 2)
	})
	if err != nil {
		t.Fatalf("an isolating run must finish, got %v", err)
	}
	quarantined := p.Quarantined()
	q, ok := quarantined["bad"]
	if !ok || len(quarantined) != 1 {
		t.Fatalf("quarantined: %v, want only bad", quarantined)
	}
	var violation *conform.ViolationError
	if !errors.As(q.Err, &violation) || violation.Cause != conform.CauseDisabled || violation.Column != "ratio" || violation.Rule != conform.RuleFloatNaN {
		t.Fatalf("cause: %v", q.Err)
	}
	if got := telemetry.ErrorType(q.Err); got != telemetry.ErrorTypeConformance {
		t.Errorf("error type: got %q", got)
	}
	if q.Applied {
		t.Error("a resource that failed conformance on its first batch never reached the sink")
	}
	if sink.rowsFor("bad") != 0 || sink.rowsFor("good") != 3 {
		t.Errorf("rows written: bad %d, good %d", sink.rowsFor("bad"), sink.rowsFor("good"))
	}
	// Lossless widening still applies with conformance disabled.
	if got := sink.idTypes["good"]; got.ID() != arrow.INT32 {
		t.Errorf("id reached the sink as %s, want int32", got)
	}
	if n := c.count(events.BatchConformed.Name()); n != 0 {
		t.Errorf("a refused alteration must not be reported as made, got %d facts", n)
	}
}

func TestDisabledConformanceStopsAStrictRun(t *testing.T) {
	sink := &landedSink{}
	_, _, err := runConformance(t, sink, &Conformance{To: noSpecials, Mode: conform.Enforce}, FailurePolicy{}, func(in filament.RecordSink) error {
		return pushRatios(in, "bad", 1, math.NaN())
	})
	if !errors.Is(err, conform.ErrViolation) {
		t.Fatalf("got %v, want a conformance violation", err)
	}
	if got := telemetry.ErrorType(err); got != telemetry.ErrorTypeConformance {
		t.Errorf("error type: got %q", got)
	}
}

// pushFlagged writes rows whose ratio the source could not carry.
func pushFlagged(in filament.RecordSink, resource string, n int) error {
	w, err := in.Builder(resource, 0, ratioSchema)
	if err != nil {
		return err
	}
	for i := range n {
		w.Int16(int16(i)) //nolint:gosec // a handful of test rows
		w.NullBecause(conform.RuleDecimalNaN)
		if err := w.EndRow(filament.RowMeta{}); err != nil {
			return err
		}
	}
	return nil
}

func TestSourceFlaggedNullsAreCountedOrRefused(t *testing.T) {
	// No sink bound is declared: the flags alone carry the alteration.
	sink := &landedSink{}
	c, _, err := runConformance(t, sink, &Conformance{}, FailurePolicy{}, func(in filament.RecordSink) error {
		return pushFlagged(in, "bad", 3)
	})
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if got := conformed(c, "bad"); got["ratio/decimal.nan/null"] != 3 || len(got) != 1 {
		t.Errorf("alterations: %v", got)
	}
	if sink.rowsFor("bad") != 3 {
		t.Errorf("rows written: %d", sink.rowsFor("bad"))
	}

	sink = &landedSink{}
	_, _, err = runConformance(t, sink, &Conformance{Mode: conform.Enforce}, FailurePolicy{}, func(in filament.RecordSink) error {
		return pushFlagged(in, "bad", 3)
	})
	if !errors.Is(err, conform.ErrViolation) {
		t.Fatalf("got %v, want a conformance violation", err)
	}
}

func TestConformanceCompileErrorFailsTheBuilder(t *testing.T) {
	// int64 cannot land as int32 without loss, so the profile is unusable.
	bad := conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalInt64: {conform.LandsAs{Logical: rowmodel.LogicalInt32}},
	}}
	p := New(Config{Tenant: "t1", Run: "r1", Sink: &fakeSink{}, Conformance: &Conformance{To: bad}, Options: filament.RunOptions{BatchMaxRows: 2}})
	_, err := p.Records().Builder("users", 0, schema)
	if err == nil || telemetry.ErrorType(err) != telemetry.ErrorTypeConformance {
		t.Fatalf("got %v, want a conformance error", err)
	}
}

func TestLandedSchemaMatchesWhatBatchesCarry(t *testing.T) {
	landed, err := (&Conformance{To: noSpecials}).Landed(ratioSchema)
	if err != nil {
		t.Fatal(err)
	}
	if landed.Fields[0].Logical != rowmodel.LogicalInt32 || landed.Fields[1].Logical != rowmodel.LogicalFloat64 {
		t.Fatalf("landed: %+v", landed.Fields)
	}
}

func TestFlaggedNullReportsOutputName(t *testing.T) {
	c := &collector{}
	p := New(Config{
		Tenant: "t1", Run: "r1", Sink: &landedSink{}, Emit: c.emit,
		WritePolicies: defaultWritePolicies([]row{rec("bad", 0)}),
		Conformance:   &Conformance{},
		Transform: &transform.Definition{Resources: map[string]transform.Resource{
			"bad": {Steps: []transform.Step{
				{Rename: map[string]string{"ratio": "middle"}},
				{Rename: map[string]string{"middle": "new"}},
			}},
		}},
	})
	p.Start(t.Context())
	p.CloseIngest(pushFlagged(p.Records(), "bad", 1))
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	if got := conformed(c, "bad"); len(got) != 1 || got["new/decimal.nan/null"] != 1 {
		t.Fatalf("alterations: %v", got)
	}
}

func TestFlaggedNullFollowsRenames(t *testing.T) {
	src := rowmodel.Schema{Resource: "orders", Fields: []rowmodel.Field{{Name: "old", Logical: rowmodel.LogicalTime, Nullable: true}}}
	def := &transform.Definition{Resources: map[string]transform.Resource{"orders": {Steps: []transform.Step{{Rename: map[string]string{"old": "middle"}}, {Rename: map[string]string{"middle": "new"}}}}}}
	tr, err := transform.Compile(def, src)
	if err != nil {
		t.Fatal(err)
	}
	for _, cause := range []string{conform.CauseKey, conform.CauseNotNull, ""} {
		dst := tr.Schema()
		if cause == conform.CauseKey {
			dst.PrimaryKey = []string{"new"}
		}
		dst.Fields[0].Nullable = cause != conform.CauseNotNull
		c := Conformance{Destinations: map[string]conform.Destination{"orders": {Schema: dst}}}
		plan, err := c.compile(tr.Schema(), conform.Profile{}, src, tr)
		if err != nil {
			t.Fatal(err)
		}
		err = plan.Admit([]conform.ColumnAlteration{{Column: "old", Alteration: conform.Alteration{Rule: conform.RuleTimeRange, Action: conform.ActionNull, Values: 1}}})
		if cause == "" && err == nil {
			continue
		}
		var violation *conform.ViolationError
		if !errors.As(err, &violation) || violation.Cause != cause || violation.Column != "new" {
			t.Fatalf("cause %q: %v", cause, err)
		}
	}
}

func TestWidenTextBackedDecimal(t *testing.T) {
	for _, native := range []string{"numeric(50,2)", "decimal(50,2)"} {
		f := rowmodel.Field{Name: "amount", Logical: rowmodel.LogicalDecimal, Native: native}
		old := rowmodel.Field{Name: f.Name, Logical: f.Logical, Precision: 38, Scale: 2}
		c := Conformance{SafeWiden: true, To: conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{f.Logical: {conform.Decimal{Unbounded: true}}}}, Destinations: map[string]conform.Destination{"items": {Schema: rowmodel.Schema{Fields: []rowmodel.Field{old}}}}}
		got, err := c.Landed(rowmodel.Schema{Resource: "items", Fields: []rowmodel.Field{f}})
		if err != nil {
			t.Fatal(err)
		}
		if field := got.Fields[0]; field.Precision != 50 || field.Scale != 2 {
			t.Fatal(field)
		}
	}
}
