package iceberg

import (
	"context"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// A source that gains a NOT NULL column after its table has data used to fail
// every run with "required field ... has no default value". The column is
// added as optional instead, and later rows carry their values.
func TestEvolveAddsNotNullColumnAsOptional(t *testing.T) {
	env := newTestEnv(t)
	policy := eventsPolicy(filament.IngestionIncrementalAppend)
	env.run(t, policy, func(apply func(*arrowbatch.Batch)) { apply(idBatch(t, 0, 3)) })

	env.schema = rowmodel.Schema{
		Fields: append(append([]rowmodel.Field(nil), testSchema.Fields...),
			rowmodel.Field{Name: "withholding", Logical: rowmodel.LogicalBool}), // NOT NULL
		PrimaryKey: testSchema.PrimaryKey,
	}
	env.run(t, policy, func(apply func(*arrowbatch.Batch)) {
		builder := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(env.schema))
		defer builder.Release()
		builder.Field(0).(*array.Int64Builder).Append(10)
		builder.Field(1).(*array.StringBuilder).Append("after-evolve")
		builder.Field(2).(*array.BooleanBuilder).Append(true)
		batch := arrowbatch.NewBatch(builder.NewRecordBatch(), arrowbatch.NewOperations(nil))
		batch.Resource = "events"
		apply(batch)
	})

	sink := env.table(t)
	tbl, err := sink.cat.LoadTable(context.Background(), sink.tableIdent("events"))
	if err != nil {
		t.Fatal(err)
	}
	field, ok := tbl.Schema().FindFieldByName("withholding")
	if !ok {
		t.Fatal("column withholding was not added")
	}
	if field.Required {
		t.Fatal("column withholding was added as required; existing rows have no value for it")
	}
	if rows := tableRows(t, env, "events"); rows != 4 {
		t.Fatalf("rows = %d, want 4", rows)
	}
}
