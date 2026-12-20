package pipeline

import (
	"slices"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/transform"
)

func TestQuarantineTransformKeepsOnlyAlignedRowKeys(t *testing.T) {
	for _, path := range []string{"transformer", "packer"} {
		for _, tc := range []struct {
			name     string
			reshapes bool
			ids      []int64
		}{
			{"aligned", false, []int64{-1, -2}},
			{"reordered", true, []int64{-2, -1}},
			{"expanded", true, []int64{-2, -1, -3}},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				ctx := t.Context()
				alloc := memory.NewCheckedAllocator(memory.DefaultAllocator)
				defer alloc.AssertSize(t, 0)
				sink := new(rowRejectingSink)
				policy := filament.WritePolicyForIngestion(filament.IngestionFullAppend)
				p := New(Config{
					Allocator: alloc, Sink: sink, Run: "run", RowQuarantineLimit: 3,
					Options: filament.RunOptions{BatchMaxRows: 2},
					Transform: &transform.Definition{Version: 1, Resources: map[string]transform.Resource{
						"users": {Steps: []transform.Step{{Alchemy: &transform.AlchemyStep{Function: upperRef.ID, Version: upperRef.Version, Reshapes: tc.reshapes}}}},
					}},
					Contracts: transform.ContractMap{upperRef: {Input: nField, Output: nField}},
					Functions: functionsFunc(func(arrow.RecordBatch) (transform.Result, error) {
						rows := array.NewRecordBuilder(alloc, nField)
						defer rows.Release()
						for _, id := range tc.ids {
							rows.Field(0).(*array.Int64Builder).Append(id)
							rows.Field(1).(*array.StringBuilder).Append("x")
						}
						return transform.Result{Record: rows.NewRecordBatch()}, nil
					}),
				})
				w, err := p.Records().Builder("users", 0, schema)
				if err != nil {
					t.Fatal(err)
				}
				defer w.Close()
				keys := []string{"one", "two"}
				for i, id := range []int64{-1, -2} {
					w.Int64(id)
					w.String("x")
					if err := w.EndRow(filament.RowMeta{Key: keys[i : i+1]}); err != nil {
						t.Fatal(err)
					}
				}
				item := <-p.transformCh
				cursor := item.batch.Cursor
				var out queuedBatch
				if path == "packer" {
					j := &packJob{items: []queuedBatch{item}, plan: p.planOf("users"), done: make(chan struct{})}
					p.runPack(ctx, j)
					if len(j.out) != 1 {
						t.Fatalf("packer output = %v, pipeline error = %v", j.out, p.Err())
					}
					out = j.out[0]
				} else {
					p.transformBatch(ctx, item)
					select {
					case out = <-p.batchCh:
					default:
						t.Fatalf("missing output, pipeline error = %v", p.Err())
					}
				}
				defer out.batch.Release()
				if out.batch.Cursor != cursor || !slices.Equal(out.batch.Last.Key, []string{"two"}) {
					t.Fatal("transform lost the cursor covering the input batch")
				}
				for i := range tc.ids {
					var want []string
					if !tc.reshapes {
						want = keys[i : i+1]
					}
					if got := out.batch.RowKey(i); !slices.Equal(got, want) {
						t.Fatalf("row %d key = %v, want %v", i, got, want)
					}
				}
				filtered, err := p.quarantineRows(ctx, out.batch, policy)
				if err != nil {
					t.Fatal(err)
				}
				defer filtered.Release()
				if filtered.NumRows() != 0 || len(sink.rejected) != len(tc.ids) {
					t.Fatalf("unexpected quarantine result: kept %d, rejected %d", filtered.NumRows(), len(sink.rejected))
				}
			})
		}
	}
}
