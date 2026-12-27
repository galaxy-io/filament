package runner

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
)

// conformSource emits an unbounded decimal column. Every resource holds
// plain numbers except "bad", whose second row is NaN.
type conformSource struct {
	commitTestSource
	extracted []string
}

func TestReviewWaitsWithoutFailureOrEmptyCommit(t *testing.T) {
	for _, resources := range [][]string{{"blocked"}, {"blocked", "good"}} {
		src, sink := &conformSource{}, &blockingSchemaSink{err: &schema.PendingError{BlockError: &schema.BlockError{Resource: "blocked"}}}
		out := runToTerminal(t, src, sink, filament.RunOptions{IsolateResourceFailures: true}, resources...)
		done, ok := out.terminal(t).Data.(events.RunCompletedEvent)
		if !ok || !slices.Equal(done.PendingResources, []string{"blocked"}) || len(done.FailedResources) > 0 {
			t.Fatalf("completion %+v", out.terminal(t).Data)
		}
		if _, failed := out.resourceFailed("blocked"); failed || out.resourceCompleted("blocked") || !slices.Equal(src.extracted, resources[1:]) || sink.commits != len(resources)-1 {
			t.Fatalf("failed=%v read=%v commits=%d", failed, src.extracted, sink.commits)
		}
	}
}

func TestRejectedSchemaHoldsOnlyThatResource(t *testing.T) {
	for _, resources := range [][]string{{"blocked"}, {"blocked", "good"}} {
		src, sink := &conformSource{}, &blockingSchemaSink{err: &schema.RejectedError{BlockError: &schema.BlockError{Resource: "blocked"}}}
		out := runToTerminal(t, src, sink, filament.RunOptions{IsolateResourceFailures: true}, resources...)
		done, ok := out.terminal(t).Data.(events.RunCompletedEvent)
		if !ok || !slices.Equal(done.RejectedResources, []string{"blocked"}) || len(done.PendingResources)+len(done.FailedResources) != 0 || !slices.Equal(src.extracted, resources[1:]) || sink.commits != len(resources)-1 {
			t.Fatalf("unexpected hold %+v", out.terminal(t).Data)
		}
	}
}

func (*conformSource) Schema(_ context.Context, resource string) (filament.RecordSchema, error) {
	return filament.RecordSchema{Resource: resource, Fields: []filament.SchemaField{
		{Name: "id", Logical: filament.LogicalInt64},
		{Name: "amount", Logical: filament.LogicalDecimal, Native: "numeric", Nullable: true},
	}}, nil
}

func (s *conformSource) Extract(ctx context.Context, sink filament.RecordSink, opts filament.ExtractOpts) error {
	s.extracted = slices.Clone(opts.Resources)
	for _, resource := range opts.Resources {
		schema, _ := s.Schema(ctx, resource)
		w, err := sink.Builder(resource, 0, schema)
		if err != nil {
			return err
		}
		amounts := []string{"1.5", "2.25", "3.1234567894"}
		if resource == "bad" {
			amounts[1] = "NaN"
		}
		for i, amount := range amounts {
			w.Int64(int64(i))
			w.String(amount)
			if err := w.EndRow(filament.RowMeta{}); err != nil {
				return err
			}
		}
	}
	return nil
}

// conformSink holds decimals of at most 38 digits and no unbounded one, as
// Iceberg does. It records the schema it was asked to materialize and the
// amount column each batch carried.
type conformSink struct {
	isoSink
	cmu     sync.Mutex
	ensured map[string]rowmodel.Schema
	amounts map[string]arrow.DataType
	nulls   map[string]int
}

func (s *conformSink) Spec() filament.SinkSpec {
	spec := s.isoSink.Spec()
	spec.Types = conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalDecimal: {conform.Decimal{MaxPrecision: 38, MaxScale: 38, DefaultPrecision: 38, DefaultScale: 9}},
	}}
	return spec
}

func (s *conformSink) EnsureSchema(_ context.Context, resource string, schema rowmodel.Schema) error {
	s.cmu.Lock()
	defer s.cmu.Unlock()
	if s.ensured == nil {
		s.ensured = map[string]rowmodel.Schema{}
	}
	s.ensured[resource] = schema
	return nil
}

func (s *conformSink) Apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	rows := b.Rows()
	s.cmu.Lock()
	if s.amounts == nil {
		s.amounts, s.nulls = map[string]arrow.DataType{}, map[string]int{}
	}
	s.amounts[b.Resource] = rows.Column(1).DataType()
	s.nulls[b.Resource] += rows.Column(1).NullN()
	s.cmu.Unlock()
	return s.isoSink.Apply(ctx, b, opts)
}

func (o isoOutcome) conformed(resource string) map[string]int64 {
	out := map[string]int64{}
	for _, f := range o.facts {
		ev, ok := f.Data.(events.BatchConformedEvent)
		if !ok || f.Resource != resource {
			continue
		}
		for _, a := range ev.Alterations {
			out[a.Column+"/"+a.Rule] += a.Values
		}
	}
	return out
}

func TestRunConformsValuesToTheSinkByDefault(t *testing.T) {
	sink := &conformSink{}
	out := runToTerminal(t, &conformSource{}, sink, filament.RunOptions{BatchMaxRows: 2}, "good", "bad")
	done, ok := out.terminal(t).Data.(events.RunCompletedEvent)
	if !ok || len(done.FailedResources) != 0 || done.Records != 6 {
		t.Fatalf("terminal = %+v, want run.completed with 6 records", out.terminal(t).Data)
	}
	// The DDL and the batches agree on the fitted type.
	for _, resource := range []string{"good", "bad"} {
		if f := sink.ensured[resource].Fields[1]; f.Precision != 38 || f.Scale != 9 {
			t.Errorf("%s materialized amount as %+v, want decimal(38,9)", resource, f)
		}
		if got := sink.amounts[resource]; got.ID() != arrow.DECIMAL128 {
			t.Errorf("%s amount reached the sink as %s, want decimal128", resource, got)
		}
	}
	if sink.nulls["bad"] != 1 || sink.nulls["good"] != 0 {
		t.Errorf("nulls at the sink: %v", sink.nulls)
	}
	bad := out.conformed("bad")
	if bad["amount/decimal.nan"] != 1 || bad["amount/decimal.scale"] != 1 || len(bad) != 2 {
		t.Errorf("bad alterations: %v", bad)
	}
	if good := out.conformed("good"); good["amount/decimal.scale"] != 1 || len(good) != 1 {
		t.Errorf("good alterations: %v", good)
	}
}

func TestDisabledConformanceFailsOnlyTheResourceUnderIsolation(t *testing.T) {
	// A full replace can only lose one resource when the sink can discard it.
	sink := &conformSink{isoSink: isoSink{isolation: true}}
	out := runToTerminal(t, &exactSource{}, sink, filament.RunOptions{BatchMaxRows: 2, IsolateResourceFailures: true, DisableConformance: true}, "good", "bad")
	done, ok := out.terminal(t).Data.(events.RunCompletedEvent)
	if !ok || !slices.Equal(done.FailedResources, []string{"bad"}) {
		t.Fatalf("terminal = %+v, want run.completed with bad failed", out.terminal(t).Data)
	}
	failed, ok := out.resourceFailed("bad")
	if !ok || !strings.Contains(failed.Error, "conformance is disabled") || !strings.Contains(failed.Error, conform.RuleDecimalNaN) {
		t.Fatalf("resource.failed(bad) = %+v, %v", failed, ok)
	}
	if sink.rows["good"] != 3 || sink.rows["bad"] != 0 {
		t.Errorf("rows = %v", sink.rows)
	}
	if got := out.conformed("good"); len(got) != 0 {
		t.Errorf("good alterations: %v", got)
	}
}

func TestDisabledConformanceFailsAStrictRun(t *testing.T) {
	sink := &conformSink{}
	out := runToTerminal(t, &exactSource{}, sink, filament.RunOptions{BatchMaxRows: 2, DisableConformance: true}, "good", "bad")
	failed, ok := out.terminal(t).Data.(events.RunFailedEvent)
	if !ok {
		t.Fatalf("terminal = %T, want run.failed", out.terminal(t).Data)
	}
	if !strings.Contains(failed.Error, "conformance is disabled") {
		t.Errorf("run.failed error: %q", failed.Error)
	}
	if sink.commits != 0 {
		t.Error("sink committed a run that failed conformance")
	}
}

// exactSource is conformSource with values that fit decimal(38,9) exactly,
// so only the NaN in "bad" needs altering.
type exactSource struct{ conformSource }

func (s *exactSource) Extract(ctx context.Context, sink filament.RecordSink, opts filament.ExtractOpts) error {
	for _, resource := range opts.Resources {
		schema, _ := s.Schema(ctx, resource)
		w, err := sink.Builder(resource, 0, schema)
		if err != nil {
			return err
		}
		amounts := []string{"1.5", "2.25", "3"}
		if resource == "bad" {
			amounts[0] = "NaN"
		}
		for i, amount := range amounts {
			w.Int64(int64(i))
			w.String(amount)
			if err := w.EndRow(filament.RowMeta{}); err != nil {
				return err
			}
		}
	}
	return nil
}

type inspectingSink struct{ conformSink }

func TestReplacementWaitsForLaterReview(t *testing.T) {
	for _, isolate := range []bool{false, true} {
		for _, err := range []error{&schema.PendingError{BlockError: &schema.BlockError{Resource: "blocked"}}, &schema.RejectedError{BlockError: &schema.BlockError{Resource: "blocked"}}} {
			sink := &blockingSchemaSink{err: err}
			runToTerminal(t, &conformSource{}, sink, filament.RunOptions{IsolateResourceFailures: isolate}, "good", "blocked")
			if !sink.queued || sink.reset != isolate {
				t.Fatalf("isolate=%v queued=%v reset=%v", isolate, sink.queued, sink.reset)
			}
		}
	}
}

type blockingSchemaSink struct {
	queued, reset bool
	conformSink
	err error
}

func (s *blockingSchemaSink) EnsureSchema(ctx context.Context, resource string, model rowmodel.Schema) error {
	if resource == "blocked" {
		return s.err
	}
	sinkReset := func() error { s.reset = true; return nil }
	s.queued = schema.DeferReplacement(ctx, sinkReset)
	return s.conformSink.EnsureSchema(ctx, resource, model)
}

func TestSchemaBlockIsolation(t *testing.T) {
	block := &schema.BlockError{Resource: "blocked", Reasons: []string{"key changed"}}
	for _, tc := range []struct {
		name        string
		err         error
		isolate     bool
		continueRun bool
	}{
		{"resource", block, true, true},
		{"strict", block, false, false},
		{"session", errors.New("lost connection"), true, false},
		{"different destination", &schema.BlockError{Resource: "other"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, sink := &conformSource{}, &blockingSchemaSink{err: tc.err}
			out := runToTerminal(t, src, sink, filament.RunOptions{IsolateResourceFailures: tc.isolate}, "blocked", "good")
			done, ok := out.terminal(t).Data.(events.RunCompletedEvent)
			if !tc.continueRun {
				if ok || len(src.extracted) != 0 || sink.sinkAborts != 1 {
					t.Fatalf("expected failure before extraction, got %+v", out.terminal(t).Data)
				}
				return
			}
			if !ok || !slices.Equal(done.FailedResources, []string{"blocked"}) || !slices.Equal(src.extracted, []string{"good"}) || done.Records != 3 {
				t.Fatalf("terminal = %+v, extracted = %v", out.terminal(t).Data, src.extracted)
			}
		})
	}
}

func (*inspectingSink) DestinationColumns(_ context.Context, dest string) (conform.Destination, error) {
	if strings.HasPrefix(dest, "blocked") {
		return conform.Destination{}, errors.New("catalog access denied")
	}
	return conform.Destination{}, nil
}

func TestInspectionFailureIsolatedBeforePreparation(t *testing.T) {
	for _, isolation := range []bool{false, true} {
		src, sink := &conformSource{}, &inspectingSink{}
		sink.isolation = isolation
		out := runToTerminal(t, src, sink, filament.RunOptions{IsolateResourceFailures: true}, "blocked", "good")
		done, ok := out.terminal(t).Data.(events.RunCompletedEvent)
		if !ok || !slices.Equal(done.FailedResources, []string{"blocked"}) || done.Records != 3 {
			t.Fatalf("terminal = %+v", out.terminal(t).Data)
		}
		if failed, ok := out.resourceFailed("blocked"); !ok || !strings.Contains(failed.Error, "catalog access denied") || out.resourceCompleted("blocked") {
			t.Fatalf("blocked failure = %+v", failed)
		}
		if !slices.Equal(src.extracted, []string{"good"}) || len(sink.ensured) != 1 || sink.ensured["good"].Resource != "good" {
			t.Fatalf("extracted = %v, ensured = %v", src.extracted, sink.ensured)
		}
		if sink.commits != 1 || len(sink.aborted) != 0 || sink.rows["good"] != 3 {
			t.Fatalf("commits=%d aborted=%v rows=%v", sink.commits, sink.aborted, sink.rows)
		}
	}
}

func TestInspectionFailureStopsBeforeDDL(t *testing.T) {
	for _, tc := range []struct {
		name      string
		opts      filament.RunOptions
		resources []string
		want      string
	}{
		{"strict", filament.RunOptions{}, []string{"good", "blocked"}, "catalog access denied"},
		{"all", filament.RunOptions{IsolateResourceFailures: true}, []string{"blocked", "blocked2"}, "every resource failed"},
		{"limit", filament.RunOptions{IsolateResourceFailures: true, MaxFailedResources: 1}, []string{"good", "blocked", "blocked2"}, "more than the limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, sink := &conformSource{}, &inspectingSink{}
			out := runToTerminal(t, src, sink, tc.opts, tc.resources...)
			failed, ok := out.terminal(t).Data.(events.RunFailedEvent)
			if !ok || !strings.Contains(failed.Error, tc.want) {
				t.Fatalf("terminal = %+v", out.terminal(t).Data)
			}
			if src.extracted != nil || len(sink.ensured) != 0 || sink.commits != 0 || sink.sinkAborts != 1 {
				t.Fatalf("extracted=%v ensured=%v commits=%d aborts=%d", src.extracted, sink.ensured, sink.commits, sink.sinkAborts)
			}
		})
	}
}

func TestTerminalConformanceRestoresPriorCounts(t *testing.T) {
	e := newEmitter(t.Context(), nil, nil, "t", "r")
	e.seedProgress(filament.RunState{Resources: []filament.ResourceState{{Resource: "users", Conformed: []filament.ConformedValues{{Column: "name", Rule: "text.length", Action: "truncate", Values: 3}}}}})
	totals := e.changeTotals()
	if len(totals) != 1 || totals[0].Conformed[0].Values != 3 {
		t.Fatal(totals)
	}
}

type missingChangeBus struct {
	eventbus.Bus
	terminal events.RunCompletedEvent
}

func (b *missingChangeBus) Publish(_ context.Context, _ string, payload any) error {
	switch d := payload.(events.Fact).Data.(type) {
	case events.BatchConformedEvent:
		return errors.New("publish failed")
	case events.RunCompletedEvent:
		b.terminal = d
	}
	return nil
}

func TestTerminalRestoresMissingChangeFact(t *testing.T) {
	bus := &missingChangeBus{}
	e := newEmitter(t.Context(), bus, nil, "tenant", "run")
	err := e.publish(events.NewFact(events.BatchConformed, events.Envelope{Tenant: "tenant", Run: "run", Resource: "users"}, events.BatchConformedEvent{Alterations: []events.ConformedColumn{{Column: "name", Rule: "text.length", Action: "truncate", Values: 3}}}))
	if err == nil {
		t.Fatal("expected failed publication")
	}
	e.completed([]string{"users"})
	got := bus.terminal.Resources
	if len(got) != 1 || len(got[0].Conformed) != 1 || got[0].Conformed[0].Values != 3 {
		t.Fatalf("terminal totals: %+v", got)
	}
}
