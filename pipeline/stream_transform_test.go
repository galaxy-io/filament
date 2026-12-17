package pipeline

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/transform"
)

var renameUsers = &transform.Definition{Version: 1, Resources: map[string]transform.Resource{
	"users": {Steps: []transform.Step{{Rename: map[string]string{"n": "name"}}}},
}}

// transformedStream starts a strictly ordered stream pipeline with cfg's
// transform, and binds its first epoch.
func transformedStream(t *testing.T, cfg Config) *Pipeline {
	t.Helper()
	alloc := memory.NewCheckedAllocator(memory.DefaultAllocator)
	cfg.Allocator = alloc
	cfg.Options = filament.RunOptions{BatchMaxRows: 100}
	cfg.FlushInterval = time.Hour
	cfg.WritePolicies = map[string]filament.WritePolicy{"": filament.WritePolicyForIngestion(filament.IngestionFullAppend)}
	p, err := NewStream(cfg, filament.OrderingGlobalStrict)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	p.Start(ctx)
	t.Cleanup(func() {
		p.CloseIngest(p.Err())
		_ = p.Wait()
		cancel()
		alloc.AssertSize(t, 0)
	})
	ref := filament.EpochRef{Attempt: filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: "stream", Generation: 1, Token: 1}, Epoch: 1, MembershipRevision: 1}
	if err := p.BindEpoch(ref); err != nil {
		t.Fatal(err)
	}
	return p
}

// A transformed resource must not fall behind an untransformed one written
// after it: the stream keeps one order across resources, so neither the
// transformer pool nor a pending alchemy pack lets another resource pass.
func TestStreamTransformKeepsCrossResourceOrder(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"transformer", Config{Transform: renameUsers}},
		{"packer", Config{Transform: upperStep, Contracts: transform.ContractMap{upperRef: {Input: nField, Output: nField}}, Functions: functionsFunc(func(in arrow.RecordBatch) (transform.Result, error) { return xNames(in), nil })}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &fakeSink{}
			tc.cfg.Sink = sink
			p := transformedStream(t, tc.cfg)
			users := streamBuilder(t, p, "users")
			orders := streamBuilder(t, p, "orders")
			streamRow(t, users, 1)
			streamRow(t, orders, 2)
			streamRow(t, users, 3)
			if _, err := p.Barrier(context.Background(), boundary(rowmodel.ProgressBoundary)); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, b := range sink.batches() {
				got = append(got, b.resource)
			}
			if want := []string{"users", "orders", "users"}; !slices.Equal(got, want) {
				t.Fatalf("sink saw %v, want %v", got, want)
			}
		})
	}
}

// The destination of a transformed stream resource is prepared with the
// layout the transform produces, not the layout the source supplied.
func TestStreamPreparesTransformedSchema(t *testing.T) {
	prepared := map[string][]string{}
	p := transformedStream(t, Config{Sink: &fakeSink{}, Transform: renameUsers, PrepareSchema: func(_ context.Context, resource string, s rowmodel.Schema) error {
		for _, f := range s.Fields {
			prepared[resource] = append(prepared[resource], f.Name)
		}
		return nil
	}})
	streamRow(t, streamBuilder(t, p, "users"), 1)
	streamRow(t, streamBuilder(t, p, "orders"), 2)
	if _, err := p.Barrier(context.Background(), boundary(rowmodel.ProgressBoundary)); err != nil {
		t.Fatal(err)
	}
	if got := prepared["users"]; !slices.Equal(got, []string{"id", "name"}) {
		t.Fatalf("users prepared as %v", got)
	}
	if got := prepared["orders"]; !slices.Equal(got, []string{"id", "n"}) {
		t.Fatalf("orders prepared as %v", got)
	}
}
