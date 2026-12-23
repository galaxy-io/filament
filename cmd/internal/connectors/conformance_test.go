package connectors

import (
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/conform/conformtest"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/rowmodel"
)

// Every shipped source profile and the conservative transform profile
// must produce the same landed schema as the destination alone.
func TestConnectorConformanceMatrix(t *testing.T) {
	sources := map[string]conform.Profile{"unbounded": {}}
	for _, s := range registry.DefaultSources.Specs() {
		if s.Types.Declared() {
			sources[s.Name] = s.Types
		}
	}
	schema := rowmodel.Schema{Resource: "matrix", Fields: conformtest.Fields()}
	builder := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(schema))
	defer builder.Release()
	for i, b := range builder.Fields() {
		b.AppendNull()
		switch col := b.(type) {
		case *array.StringBuilder:
			switch schema.Fields[i].Logical {
			case rowmodel.LogicalDecimal:
				// Decimal(50,10) has no fractional capacity after fitting
				// forty integer digits to Iceberg's 38-digit ceiling.
				if schema.Fields[i].Name == "wide" {
					col.Append("12")
				} else {
					col.Append("12.5")
				}
			case rowmodel.LogicalUUID:
				col.Append("12345678-1234-1234-1234-123456789012")
			case rowmodel.LogicalArray:
				col.Append("{a,b}")
			case rowmodel.LogicalJSON:
				col.Append("{}")
			default:
				col.Append("héllo")
			}
		default:
			b.AppendEmptyValue()
		}
	}
	rec := builder.NewRecordBatch()
	defer rec.Release()
	for _, s := range registry.DefaultSinks.Specs() {
		t.Run(s.Name, func(t *testing.T) {
			sink, err := registry.DefaultSinks.Resolve(s.Name)
			if err != nil {
				t.Fatal(err)
			}
			to := filament.TypeProfileOf(sink, s.Types)
			conformtest.Declares(t, to)
			base, err := conform.Compile(schema, conform.Profile{}, to)
			if err != nil {
				t.Fatal(err)
			}
			for name, from := range sources {
				t.Run(name, func(t *testing.T) {
					plan, err := conform.Compile(schema, from, to, conform.WithMode(conform.Enforce))
					if err != nil {
						t.Fatal(err)
					}
					if !plan.Schema().Equal(base.Schema()) {
						t.Fatal("source changed landed schema")
					}
					out, changes, err := plan.Apply(nil, rec)
					if err != nil {
						t.Fatal(err)
					}
					defer out.Release()
					if len(changes) != 0 || !out.Schema().Equal(arrowbatch.Schema(base.Schema())) {
						t.Fatalf("unexpected result: %v %v", out.Schema(), changes)
					}
				})
			}
		})
	}
}
