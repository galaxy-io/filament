package iceberg

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/extensions"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go/table"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// TestMutationsChangeExactlyTheirKeys checks table contents, not just counts,
// after an upsert and a merge, for single-column keys of each kind and for
// composite keys, under both update modes. Updated keys carry their last
// value, deleted keys are gone, new keys appear, and every other row is
// untouched. Composite tables repeat each id under several tenants, so a
// filter that matched each column separately would hit the trap rows.
func TestMutationsChangeExactlyTheirKeys(t *testing.T) {
	uuid := func(n int) string { return fmt.Sprintf("00000000-0000-0000-0000-%012d", n) }
	for _, tc := range []struct {
		name string
		keys []rowmodel.Field
		key  func(tenant, id int) []any
	}{
		{
			"int64",
			[]rowmodel.Field{{Name: "id", Logical: rowmodel.LogicalInt64}},
			func(tenant, id int) []any { return []any{int64(tenant*100 + id)} },
		},
		{
			"string",
			[]rowmodel.Field{{Name: "id", Logical: rowmodel.LogicalString}},
			func(tenant, id int) []any { return []any{fmt.Sprint(tenant*100 + id)} },
		},
		{
			"uuid",
			[]rowmodel.Field{{Name: "id", Logical: rowmodel.LogicalUUID}},
			func(tenant, id int) []any { return []any{uuid(tenant*100 + id)} },
		},
		{"string-int64", []rowmodel.Field{
			{Name: "tenant", Logical: rowmodel.LogicalString}, {Name: "id", Logical: rowmodel.LogicalInt64},
		}, func(tenant, id int) []any { return []any{fmt.Sprintf("t%d", tenant), int64(id)} }},
		{"int64-uuid", []rowmodel.Field{
			{Name: "id", Logical: rowmodel.LogicalInt64}, {Name: "tenant", Logical: rowmodel.LogicalUUID},
		}, func(tenant, id int) []any { return []any{int64(id), uuid(tenant)} }},
	} {
		for _, mode := range updateModes {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				env := newTestEnv(t)
				env.updateMode(mode)
				fields := append(append([]rowmodel.Field(nil), tc.keys...), rowmodel.Field{Name: "value", Logical: rowmodel.LogicalString})
				env.schema = rowmodel.Schema{Fields: fields}
				for _, key := range tc.keys {
					env.schema.PrimaryKey = append(env.schema.PrimaryKey, key.Name)
				}
				policy := func(ingestion filament.IngestionType) filament.WritePolicy {
					p := eventsPolicy(ingestion)
					p.Keys = env.schema.PrimaryKey
					return p
				}
				name := func(tenant, id int) string { return fmt.Sprint(tc.key(tenant, id)...) }
				want := map[string]string{}

				var base []mutationRow
				for tenant := range 3 {
					for id := range 20 {
						base = append(base, mutationRow{tc.key(tenant, id), "base", rowmodel.OpInsert})
						want[name(tenant, id)] = "base"
					}
				}
				env.run(t, policy(filament.IngestionFullAppend), applyRows(t, env.schema, base, false))

				// Upsert: one key twice (last wins), one once, one new.
				upsert := []mutationRow{
					{tc.key(1, 5), "first", rowmodel.OpInsert},
					{tc.key(1, 5), "second", rowmodel.OpInsert},
					{tc.key(2, 6), "upserted", rowmodel.OpInsert},
					{tc.key(7, 5), "new", rowmodel.OpInsert},
				}
				env.run(t, policy(filament.IngestionIncrementalUpsert), applyRows(t, env.schema, upsert, false))
				want[name(1, 5)], want[name(2, 6)], want[name(7, 5)] = "second", "upserted", "new"
				assertTable(t, env, want)

				// Merge: delete one, update one, delete then reinsert one.
				merge := []mutationRow{
					{tc.key(0, 5), "", rowmodel.OpDelete},
					{tc.key(2, 7), "merged", rowmodel.OpUpdate},
					{tc.key(1, 9), "", rowmodel.OpDelete},
					{tc.key(1, 9), "back", rowmodel.OpInsert},
				}
				env.run(t, policy(filament.IngestionCDCMerge), applyRows(t, env.schema, merge, true))
				delete(want, name(0, 5))
				want[name(2, 7)], want[name(1, 9)] = "merged", "back"
				assertTable(t, env, want)
			})
		}
	}
}

type mutationRow struct {
	key   []any
	value string
	op    rowmodel.Operation
}

func applyRows(t *testing.T, schema rowmodel.Schema, rows []mutationRow, withOps bool) func(func(*arrowbatch.Batch)) {
	return func(apply func(*arrowbatch.Batch)) {
		builder := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(schema))
		defer builder.Release()
		ops := make([]rowmodel.Operation, 0, len(rows))
		for _, row := range rows {
			for c, value := range row.key {
				switch v := value.(type) {
				case int64:
					builder.Field(c).(*array.Int64Builder).Append(v)
				case string: // UUID keys travel as strings too
					builder.Field(c).(*array.StringBuilder).Append(v)
				default:
					t.Fatalf("unexpected key value %T", value)
				}
			}
			builder.Field(len(row.key)).(*array.StringBuilder).Append(row.value)
			ops = append(ops, row.op)
		}
		if !withOps {
			ops = nil
		}
		batch := arrowbatch.NewBatch(builder.NewRecordBatch(), arrowbatch.NewOperations(ops))
		batch.Resource = "events"
		defer batch.Release()
		apply(batch)
	}
}

// assertTable compares the events table, keyed by its primary key columns
// rendered as fmt.Sprint does, with want.
func assertTable(t *testing.T, env *testEnv, want map[string]string) {
	t.Helper()
	ctx := context.Background()
	sink := env.table(t)
	tbl, err := sink.cat.LoadTable(ctx, sink.tableIdent("events"))
	if err != nil {
		t.Fatal(err)
	}
	_, records, err := tbl.Scan().ToArrowRecords(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keys := len(env.schema.PrimaryKey)
	got := map[string]string{}
	for rec, err := range records {
		if err != nil {
			t.Fatal(err)
		}
		for i := range int(rec.NumRows()) {
			parts := make([]any, keys)
			for c := range keys {
				parts[c] = keyValue(rec.Column(c), i)
			}
			k := fmt.Sprint(parts...)
			if _, dup := got[k]; dup {
				t.Fatalf("key %s appears twice", k)
			}
			got[k] = rec.Column(keys).(*array.String).Value(i)
		}
		rec.Release()
	}
	if !maps.Equal(got, want) {
		for k, v := range want {
			if got[k] != v {
				t.Errorf("key %s = %q, want %q", k, got[k], v)
			}
		}
		for k := range got {
			if _, ok := want[k]; !ok {
				t.Errorf("unexpected key %s", k)
			}
		}
		t.FailNow()
	}
}

func keyValue(col arrow.Array, i int) any {
	switch c := col.(type) {
	case *array.Int64:
		return c.Value(i)
	case *extensions.UUIDArray:
		return c.Value(i).String()
	default:
		return col.ValueStr(i)
	}
}

// updateModes runs a mutation test against both ways the sink applies changes:
// equality deletes and the copy-on-write rewrite behind the key filter.
var updateModes = []string{table.WriteModeMergeOnRead, table.WriteModeCopyOnWrite}

func TestCreatePropertiesFollowUpdateMode(t *testing.T) {
	for mode, want := range map[string]string{
		"":                         table.WriteModeCopyOnWrite,
		table.WriteModeMergeOnRead: table.WriteModeMergeOnRead,
		table.WriteModeCopyOnWrite: table.WriteModeCopyOnWrite,
	} {
		props := createProperties(mode)
		if props[writeMergeModeKey] != want || props[table.WriteDeleteModeKey] != want {
			t.Fatalf("update mode %q: merge %q, delete %q, want %q", mode, props[writeMergeModeKey], props[table.WriteDeleteModeKey], want)
		}
	}
}

// TestMutationRowsStreamFromSpilledBuffer folds a buffer that spilled to disk
// and reads its rows back. The fold and the deletes read the key spill file,
// so no key is retained in memory, and the live rows come from the row spill. Last-write-wins
// crosses batch boundaries, a key deleted and then reinserted survives, and
// one deleted at the end does not. The sequence stops cleanly when its
// consumer does and can be ranged again, as a retried commit does.
func TestMutationRowsStreamFromSpilledBuffer(t *testing.T) {
	rb := newRecordBuf(newStageBudget(0)) // every batch spills
	keyed(t, rb)
	defer func() { _ = rb.close(context.Background()) }()
	batches := [][]mutationRow{
		{{[]any{int64(1)}, "a1", rowmodel.OpInsert}, {[]any{int64(2)}, "a2", rowmodel.OpInsert}, {[]any{int64(3)}, "a3", rowmodel.OpInsert}},
		{{[]any{int64(1)}, "b1", rowmodel.OpUpdate}, {[]any{int64(2)}, "", rowmodel.OpDelete}},
		{{[]any{int64(2)}, "c2", rowmodel.OpInsert}, {[]any{int64(3)}, "", rowmodel.OpDelete}},
	}
	for _, rows := range batches {
		applyRows(t, testSchema, rows, true)(func(b *arrowbatch.Batch) {
			if err := rb.append(b, arrowbatch.Bytes(b.Rows())); err != nil {
				t.Fatal(err)
			}
		})
	}
	if rb.file == nil || rb.keys == nil || len(rb.mem) != 0 {
		t.Fatal("buffer did not spill its rows and keys")
	}

	m, err := foldMutations(nil, rb, []string{"id"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if m.touched != 3 {
		t.Fatalf("touched = %d, want 3", m.touched)
	}
	target := arrowbatch.Schema(testSchema)
	collect := func(live bool) map[int64]string {
		got := map[int64]string{}
		rows := m.deletes(context.Background(), target)
		if live {
			rows = m.live(context.Background(), target)
		}
		for rec, err := range rows {
			if err != nil {
				t.Fatal(err)
			}
			for i := range int(rec.NumRows()) {
				got[rec.Column(0).(*array.Int64).Value(i)] = rec.Column(1).(*array.String).Value(i)
			}
		}
		return got
	}
	if got, want := collect(true), map[int64]string{1: "b1", 2: "c2"}; !maps.Equal(got, want) {
		t.Fatalf("live rows = %v, want %v", got, want)
	}
	if got, want := collect(false), map[int64]string{1: "", 2: "", 3: ""}; !maps.Equal(got, want) {
		t.Fatalf("delete keys = %v, want %v", got, want)
	}

	for rec, err := range m.live(context.Background(), target) {
		if err != nil || rec.NumRows() == 0 {
			t.Fatalf("first batch: rows %v, err %v", rec, err)
		}
		break
	}
	if got := collect(true); len(got) != 2 {
		t.Fatalf("after an early stop, live rows = %v", got)
	}

	// Writers queue batches, so wide rows reach them in small slices.
	defer func(old int64) { writeChunkBytes = old }(writeChunkBytes)
	writeChunkBytes = 1
	for rec, err := range m.live(context.Background(), target) {
		if err != nil || rec.NumRows() != 1 {
			t.Fatalf("chunked live batch: rows %d, err %v", rec.NumRows(), err)
		}
	}
	if got, want := collect(true), map[int64]string{1: "b1", 2: "c2"}; !maps.Equal(got, want) {
		t.Fatalf("chunked live rows = %v, want %v", got, want)
	}
}

// TestDeleteGroupsBoundWhatAWriteHolds folds a spilled buffer and hands its
// keys out in groups. Every key reaches exactly one group, no group outgrows
// its size by more than the batch that filled it, and a key file that fails
// to read ends the groups with its error instead of handing it to a writer.
func TestDeleteGroupsBoundWhatAWriteHolds(t *testing.T) {
	rb := newRecordBuf(newStageBudget(0)) // every batch spills
	keyed(t, rb)
	defer func() { _ = rb.close(context.Background()) }()
	const batches, perBatch = 8, 50
	for b := range batches {
		var rows []mutationRow
		for i := range perBatch {
			rows = append(rows, mutationRow{[]any{int64(b*perBatch + i)}, "v", rowmodel.OpInsert})
		}
		applyRows(t, testSchema, rows, true)(func(batch *arrowbatch.Batch) {
			if err := rb.append(batch, arrowbatch.Bytes(batch.Rows())); err != nil {
				t.Fatal(err)
			}
		})
	}
	m, err := foldMutations(nil, rb, []string{"id"}, true)
	if err != nil {
		t.Fatal(err)
	}
	target := arrowbatch.Schema(testSchema)
	batchBytes := int64(perBatch * 8) // one int64 key per row
	groupBytes := 3 * batchBytes

	seen := map[int64]int{}
	groups := 0
	err = m.deleteGroups(context.Background(), target, groupBytes, func(keys iter.Seq2[arrow.RecordBatch, error]) error {
		groups++
		var size int64
		for rec, err := range keys {
			if err != nil {
				t.Fatalf("group %d carries an error: %v", groups, err)
			}
			size += arrowbatch.Bytes(rec)
			for i := range int(rec.NumRows()) {
				seen[rec.Column(0).(*array.Int64).Value(i)]++
			}
		}
		if size > groupBytes+batchBytes {
			t.Errorf("group %d holds %d bytes, over %d", groups, size, groupBytes+batchBytes)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if groups < 2 {
		t.Fatalf("groups = %d, want several", groups)
	}
	if len(seen) != batches*perBatch {
		t.Fatalf("keys = %d, want %d", len(seen), batches*perBatch)
	}
	for k, n := range seen {
		if n != 1 {
			t.Fatalf("key %d reached %d groups", k, n)
		}
	}

	stop := errors.New("writer failed")
	if err := m.deleteGroups(context.Background(), target, groupBytes, func(iter.Seq2[arrow.RecordBatch, error]) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("writer error = %v, want %v", err, stop)
	}

	// Cut the key file short, so reading it back fails partway.
	info, err := rb.keys.file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := rb.keys.file.Truncate(info.Size() / 2); err != nil {
		t.Fatal(err)
	}
	err = m.deleteGroups(context.Background(), target, groupBytes, func(keys iter.Seq2[arrow.RecordBatch, error]) error {
		for _, err := range keys {
			if err != nil {
				t.Fatalf("group carries the read error: %v", err)
			}
		}
		return nil
	})
	if err == nil {
		t.Fatal("a truncated key file read back without an error")
	}
}

// TestMergeOverSpilledEpoch commits a merge whose buffer spilled across many
// batches, under both update modes, so the writers read every row back from
// disk. Keys change in several batches, some are deleted and some reinserted.
func TestMergeOverSpilledEpoch(t *testing.T) {
	const keys, batches = 4000, 12
	// Small row groups split the equality deletes across several writes.
	previous := rowGroupBytes
	rowGroupBytes = 64 << 10
	t.Cleanup(func() { rowGroupBytes = previous })
	for _, mode := range updateModes {
		t.Run(mode, func(t *testing.T) {
			env := newTestEnv(t)
			env.updateMode(mode)
			env.cfg["stage_buffer_limit_mb"] = 1
			want := map[string]string{}
			var base []mutationRow
			for id := range keys {
				base = append(base, mutationRow{[]any{int64(id)}, "base", rowmodel.OpInsert})
				want[fmt.Sprint(int64(id))] = "base"
			}
			env.run(t, eventsPolicy(filament.IngestionFullAppend), applyRows(t, testSchema, base, false))

			// Batch b updates every key, deletes keys = b mod 7, and reinserts
			// keys = (b-1) mod 7. A padded value pushes the epoch past 1 MiB.
			pad := strings.Repeat("x", 40)
			env.run(t, eventsPolicy(filament.IngestionCDCMerge), func(apply func(*arrowbatch.Batch)) {
				for b := range batches {
					var rows []mutationRow
					for id := range keys {
						k := fmt.Sprint(int64(id))
						switch {
						case id%7 == b%7:
							rows = append(rows, mutationRow{[]any{int64(id)}, "", rowmodel.OpDelete})
							delete(want, k)
						case b > 0 && id%7 == (b-1)%7:
							v := fmt.Sprintf("re%d-%s", b, pad)
							rows = append(rows, mutationRow{[]any{int64(id)}, v, rowmodel.OpInsert})
							want[k] = v
						default:
							v := fmt.Sprintf("up%d-%s", b, pad)
							rows = append(rows, mutationRow{[]any{int64(id)}, v, rowmodel.OpUpdate})
							want[k] = v
						}
					}
					applyRows(t, testSchema, rows, true)(apply)
				}
			})
			assertTable(t, env, want)
		})
	}
}
