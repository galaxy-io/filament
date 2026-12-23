package tracker

import (
	"fmt"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/module"
)

// Each batch changes three columns and generates two facts. Drive the
// persistence clock independently of the machine running the benchmark.
func BenchmarkConformanceTracker(b *testing.B) {
	const batches = 4096
	for _, resources := range []int{1, 64, 512} {
		b.Run(fmt.Sprintf("resources=%d", resources), func(b *testing.B) {
			ds := &countingStore{Store: sqlite.NewMemory()}
			defer func() { _ = ds.Close() }()
			m := New()
			ctx := b.Context()
			if err := m.Mount(ctx, module.Deps{DataStore: ds}); err != nil {
				b.Fatal(err)
			}
			now := time.Unix(1_700_000_000, 0)
			m.now = func() time.Time { return now }
			envs := make([]events.Envelope, resources)
			for i := range envs {
				envs[i] = events.Envelope{Tenant: "bench", Run: "scale", Resource: fmt.Sprintf("orders_%d", i)}
			}
			var seq uint64
			apply := func(f events.Fact) {
				seq++
				if err := m.onFact(ctx, fakeMsg{fact: f, seq: seq}); err != nil {
					b.Fatal(err)
				}
			}
			var processed int64
			b.ReportAllocs()
			for b.Loop() {
				for i := range batches {
					env := envs[i%resources]
					if processed%1024 == 0 {
						now = now.Add(totalsFlushInterval)
					}
					n := (processed/int64(resources) + 1) * 100
					changes := []filament.ConformedValues{
						{Column: "price", Rule: "decimal.scale", Action: "round", Values: n},
						{Column: "description", Rule: "text.length", Action: "truncate", Values: n},
						{Column: "ratio", Rule: "float.nan", Action: "null", Values: n},
					}
					apply(events.NewFact(events.BatchConformed, env, events.BatchConformedEvent{Totals: changes}))
					apply(events.NewFact(events.BatchWritten, env, events.BatchWrittenEvent{Records: 1000}))
					processed++
				}
				if err := m.flushTotals(ctx, "bench", "scale"); err != nil {
					b.Fatal(err)
				}
			}
			state, err := ds.LoadRun(ctx, "bench", "scale")
			if err != nil {
				b.Fatal(err)
			}
			if len(state.Resources) != resources || state.Records != processed*1000 {
				b.Fatalf("got %d resources and %d records", len(state.Resources), state.Records)
			}
			for _, r := range state.Resources {
				if r.AlteredValues() != processed/int64(resources)*300 {
					b.Fatalf("bad total for %s: %d", r.Resource, r.AlteredValues())
				}
			}
			b.ReportMetric(float64(processed)/b.Elapsed().Seconds(), "batches/s")
			b.ReportMetric(float64(ds.saves)/float64(b.N), "saves/op")
		})
	}
}
