package pipeline

import (
	"fmt"
	"math"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/rowmodel"
)

// Include batching, plan compilation, both integrity checks and in-process
// event handling. No database or network is involved. The baseline omits
// the stage entirely, unlike the user-facing enforcement setting.
func BenchmarkConformancePipeline(b *testing.B) {
	model := rowmodel.Schema{PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "description", Logical: rowmodel.LogicalString, Nullable: true},
		{Name: "ratio", Logical: rowmodel.LogicalFloat64, Nullable: true},
		{Name: "price", Logical: rowmodel.LogicalDecimal, Nullable: true},
		{Name: "created", Logical: rowmodel.LogicalTimestamp, Nullable: true},
	}}
	target := conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalString:    {conform.Text{MaxChars: 32}},
		rowmodel.LogicalFloat64:   {conform.Float{}},
		rowmodel.LogicalDecimal:   {conform.Decimal{DefaultPrecision: 18, DefaultScale: 2}},
		rowmodel.LogicalTimestamp: {conform.Resolution{Micros: 1000}},
	}}
	for _, writers := range []int{1, 4} {
		for _, tc := range []struct {
			name    string
			stage   *Conformance
			percent int
		}{
			{"baseline", nil, 0},
			{"identity", &Conformance{}, 0},
			{"compatible", &Conformance{To: target}, 0},
			{"sparse", &Conformance{To: target}, 1},
			{"dense", &Conformance{To: target}, 100},
		} {
			b.Run(fmt.Sprintf("writers=%d/%s", writers, tc.name), func(b *testing.B) {
				const rows = 100_000
				var total int64
				b.ReportAllocs()
				for b.Loop() {
					// Pipeline.publish serializes callbacks across all writers.
					var written int64
					counts := make(map[string]int64)
					p := New(Config{
						Run:           "scale",
						Sink:          nullSink{},
						Conformance:   tc.stage,
						WritePolicies: appendPolicies(writers),
						FlushInterval: time.Hour,
						Options:       filament.RunOptions{BatchMaxRows: 1000, SnapshotParallelism: writers},
						Emit: func(f events.Fact) {
							switch d := f.Data.(type) {
							case events.BatchWrittenEvent:
								written += d.Records
							case events.BatchConformedEvent:
								for _, a := range d.Alterations {
									counts[a.Rule] += a.Values
								}
							}
						},
					})
					p.Start(b.Context())
					var wg sync.WaitGroup
					for part := range writers {
						wg.Go(func() {
							w, err := p.Records().Builder("res-"+strconv.Itoa(part), 0, model)
							if err != nil {
								b.Error(err)
								return
							}
							for i := range rows / writers {
								w.Int64(int64(i))
								if i%100 < tc.percent {
									w.String(benchPayload + "é")
									w.Float64(math.NaN())
									w.String("123.455")
									w.Timestamp(1704067200123456)
								} else {
									w.String(benchPayload)
									w.Float64(1.25)
									w.String("123.450")
									w.Timestamp(1704067200123000)
								}
								if err := w.EndRow(filament.RowMeta{}); err != nil {
									b.Error(err)
									return
								}
							}
						})
					}
					wg.Wait()
					p.CloseIngest(nil)
					if err := p.Wait(); err != nil {
						b.Fatal(err)
					}
					if written != rows {
						b.Fatalf("wrote %d of %d", written, rows)
					}
					for _, rule := range []string{conform.RuleTextLength, conform.RuleFloatNaN, conform.RuleDecimalScale, conform.RuleTemporalPrecision} {
						if want := int64(rows * tc.percent / 100); counts[rule] != want {
							b.Fatalf("%s: got %d, want %d", rule, counts[rule], want)
						}
						delete(counts, rule)
					}
					if len(counts) > 0 {
						b.Fatalf("unexpected alterations: %v", counts)
					}
					total += rows
				}
				b.ReportMetric(float64(total)/b.Elapsed().Seconds(), "rows/s")
			})
		}
	}
}
