package iceberg

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

type partialReceiver struct{ apply func(*arrowbatch.Batch) }

func (r partialReceiver) Chunk(b *arrowbatch.Batch) error {
	defer b.Release()
	b.Resource = "events"
	r.apply(b)
	return nil
}
func (partialReceiver) Drained(rowmodel.Meta, int) error { return nil }

func TestPartialMerge(t *testing.T) {
	for _, mode := range updateModes {
		t.Run(mode, func(t *testing.T) {
			env := newTestEnv(t)
			env.updateMode(mode)
			env.cfg["stage_buffer_limit_mb"] = 1
			env.schema.Fields = append([]rowmodel.Field(nil), testSchema.Fields...)
			env.schema.Fields[1].Nullable = true
			env.schema.Fields = append(env.schema.Fields, rowmodel.Field{Name: "payload", Logical: rowmodel.LogicalBytes, Nullable: true})
			payload := bytes.Repeat([]byte{0, 255, 17}, 400000)
			policy := eventsPolicy(filament.IngestionCDCMerge)
			run := func(write func(*arrowbatch.Builder)) {
				env.run(t, policy, func(apply func(*arrowbatch.Batch)) {
					b := arrowbatch.NewBuilder(arrowbatch.Schema(env.schema), nil, arrowbatch.Options{MaxRows: 2}, partialReceiver{apply})
					defer b.Close()
					write(b)
					if err := b.Flush(); err != nil {
						t.Fatal(err)
					}
				})
			}
			end := func(b *arrowbatch.Builder, op rowmodel.Operation, missing ...int) {
				if err := b.EndRow(rowmodel.Meta{Op: op, Unchanged: missing}); err != nil {
					t.Fatal(err)
				}
			}
			run(func(b *arrowbatch.Builder) {
				b.Int64(1)
				b.String("old")
				b.Bytes(payload)
				end(b, rowmodel.OpInsert)
				b.Int64(2)
				b.String("second")
				b.Null()
				end(b, rowmodel.OpInsert)
			})
			update := func(b *arrowbatch.Builder) {
				b.Int64(1)
				b.String("new")
				b.Null()
				end(b, rowmodel.OpUpdate, 2)
				b.Int64(2)
				b.Null()
				b.Null()
				end(b, rowmodel.OpUpdate, 2)
				// Ensure spill before the partial that inherits this insert.
				b.Int64(3)
				b.String("third")
				b.Bytes(payload)
				end(b, rowmodel.OpInsert)
				b.Int64(4)
				b.String("gone")
				b.Null()
				end(b, rowmodel.OpUpdate, 2)
				b.Int64(3)
				b.Null()
				b.Null()
				end(b, rowmodel.OpUpdate, 1, 2)
				b.Int64(4)
				b.Null()
				b.Null()
				end(b, rowmodel.OpDelete)
				b.Int64(5)
				b.String("five")
				b.Bytes([]byte("first"))
				end(b, rowmodel.OpInsert)
				b.Int64(5)
				b.Null()
				b.Bytes([]byte("last"))
				end(b, rowmodel.OpUpdate, 1)
				b.Int64(5)
				b.Null()
				b.Null()
				end(b, rowmodel.OpUpdate, 1, 2)
			}
			run(update)
			run(update) // read through any previous equality deletes
			sink := env.table(t)
			ctx := context.Background()
			tbl, err := sink.cat.LoadTable(ctx, sink.tableIdent("events"))
			if err != nil {
				t.Fatal(err)
			}
			_, records, err := tbl.Scan().ToArrowRecords(ctx)
			if err != nil {
				t.Fatal(err)
			}
			want := map[int64]string{1: "new", 2: "", 3: "third", 5: "five"}
			for rec, err := range records {
				if err != nil {
					t.Fatal(err)
				}
				for i := range int(rec.NumRows()) {
					id := rec.Column(0).(*array.Int64).Value(i)
					note := rec.Column(1).(*array.String)
					data := rec.Column(2).(*array.Binary)
					if expected, ok := want[id]; !ok || note.Value(i) != expected || note.IsNull(i) != (id == 2) {
						t.Fatalf("unexpected id %d note %q", id, note.Value(i))
					}
					if id == 2 && !data.IsNull(i) || id == 5 && string(data.Value(i)) != "last" || (id == 1 || id == 3) && !bytes.Equal(data.Value(i), payload) {
						t.Fatalf("wrong payload for %d", id)
					}
					delete(want, id)
				}
				rec.Release()
			}
			if len(want) != 0 {
				t.Fatalf("missing %v", want)
			}
		})
	}
}

func TestPartialMissingPredecessor(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	s := New()
	policy := eventsPolicy(filament.IngestionCDCMerge)
	if err := s.Open(ctx, filament.RunSpec{Run: "test", Resources: []string{"events"}, Sink: filament.Ref{Config: env.cfg}, WritePolicies: map[string]filament.WritePolicy{"events": policy}}); err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)
	if err := s.EnsureSchema(ctx, "events", env.schema); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Abort(ctx)
	b := arrowbatch.NewBuilder(arrowbatch.Schema(env.schema), nil, arrowbatch.Options{MaxRows: 1}, partialReceiver{func(batch *arrowbatch.Batch) {
		if _, err := s.Apply(ctx, batch, filament.ApplyOptions{Policy: policy}); err != nil {
			t.Fatal(err)
		}
	}})
	defer b.Close()
	b.Int64(42)
	b.Null()
	if err := b.EndRow(rowmodel.Meta{Op: rowmodel.OpUpdate, Unchanged: []int{1}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(ctx); err == nil || !strings.Contains(err.Error(), "no previous Iceberg row") {
		t.Fatalf("commit = %v", err)
	}
}

func TestInheritFixedWidth(t *testing.T) {
	env := newTestEnv(t)
	env.schema.Fields = append([]rowmodel.Field(nil), testSchema.Fields...)
	for i, kind := range []rowmodel.LogicalType{rowmodel.LogicalBool, rowmodel.LogicalInt16, rowmodel.LogicalInt32, rowmodel.LogicalInt64, rowmodel.LogicalDecimal, rowmodel.LogicalFloat32, rowmodel.LogicalFloat64, rowmodel.LogicalDate, rowmodel.LogicalTime, rowmodel.LogicalTimestamp, rowmodel.LogicalTimestampTZ} {
		f := rowmodel.Field{Name: fmt.Sprintf("c%d", i), Logical: kind, Nullable: true}
		if kind == rowmodel.LogicalDecimal {
			f.Precision = 20
			f.Scale = 2
		}
		env.schema.Fields = append(env.schema.Fields, f)
	}
	policy := eventsPolicy(filament.IngestionCDCMerge)
	for step := range 2 {
		env.run(t, policy, func(apply func(*arrowbatch.Batch)) {
			b := arrowbatch.NewBuilder(arrowbatch.Schema(env.schema), nil, arrowbatch.Options{MaxRows: 2}, partialReceiver{apply})
			defer b.Close()
			for id := int64(1); id <= 2; id++ {
				b.Int64(id)
				b.String(fmt.Sprint(step))
				meta := rowmodel.Meta{Op: rowmodel.OpInsert}
				if step == 1 && id == 1 {
					meta.Op = rowmodel.OpUpdate
					for c := 2; c < len(env.schema.Fields); c++ {
						b.Null()
						meta.Unchanged = append(meta.Unchanged, c)
					}
				} else {
					b.Bool(true)
					b.Int16(-123)
					b.Int32(345)
					b.Int64(99999999999)
					b.Decimal(decimal128.FromI64(123456))
					b.Float32(2.5)
					b.Float64(5.25)
					b.Date(20000)
					b.Time(123456789)
					b.Timestamp(1700000000123456)
					b.Timestamp(1700000000123456)
				}
				if err := b.EndRow(meta); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	ctx := t.Context()
	s := env.table(t)
	tbl, err := s.cat.LoadTable(ctx, s.tableIdent("events"))
	if err != nil {
		t.Fatal(err)
	}
	_, records, err := tbl.Scan().ToArrowRecords(ctx)
	if err != nil {
		t.Fatal(err)
	}
	values := map[int64][]string{}
	for rec, err := range records {
		if err != nil {
			t.Fatal(err)
		}
		for i := range int(rec.NumRows()) {
			id := rec.Column(0).(*array.Int64).Value(i)
			for _, col := range rec.Columns()[1:] {
				if col.IsNull(i) {
					t.Fatal("unexpected null")
				}
				values[id] = append(values[id], col.ValueStr(i))
			}
		}
		rec.Release()
	}
	if len(values) != 2 || !slices.Equal(values[1], values[2]) || values[1][0] != "1" {
		t.Fatalf("fixed-width inheritance: %v", values)
	}
}
