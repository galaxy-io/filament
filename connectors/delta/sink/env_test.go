package delta

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/connectors/delta/internal/deltalog"
	"github.com/galaxy-io/filament/rowmodel"
)

// testEnv is a local directory of Delta tables under the "lake" prefix.
type testEnv struct {
	dir string
	cfg map[string]any
}

func newTestEnv(t testing.TB) *testEnv {
	t.Helper()
	dir := t.TempDir()
	return &testEnv{dir: dir, cfg: map[string]any{"storage": "local", "directory": dir, "prefix": "lake"}}
}

var ordersSchema = rowmodel.Schema{
	Resource: "orders",
	Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "note", Logical: rowmodel.LogicalString, Nullable: true},
	},
	PrimaryKey: []string{"id"},
}

func policyFor(ingestion filament.IngestionType) filament.WritePolicy {
	policy := filament.WritePolicyForIngestion(ingestion)
	policy.Resource = "orders"
	policy.Keys = []string{"id"}
	return policy
}

// open returns a sink opened for orders under ingestion.
func (e *testEnv) open(t testing.TB, ingestion filament.IngestionType) *Sink {
	t.Helper()
	ctx := context.Background()
	s := New()
	if err := s.Open(ctx, filament.RunSpec{
		Run: "run", StartedAt: time.Now(), Resources: []string{"orders"},
		Sink:          filament.Ref{Connector: "delta", Config: e.cfg},
		WritePolicies: map[string]filament.WritePolicy{"orders": policyFor(ingestion)},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close(ctx) })
	return s
}

// write runs one boundary on s applying batches, and returns the Commit
// error.
func write(t testing.TB, s *Sink, ingestion filament.IngestionType, schema rowmodel.Schema, batches ...*arrowbatch.Batch) error {
	t.Helper()
	ctx := context.Background()
	if err := s.EnsureSchema(ctx, "orders", schema); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	for _, b := range batches {
		if _, err := s.Apply(ctx, b, filament.ApplyOptions{Policy: policyFor(ingestion)}); err != nil {
			t.Fatal(err)
		}
		b.Release()
	}
	return s.Commit(ctx)
}

// run writes ids [start, end) in one bounded run and closes the sink.
func (e *testEnv) run(t testing.TB, ingestion filament.IngestionType, start, end int) {
	t.Helper()
	s := e.open(t, ingestion)
	var batches []*arrowbatch.Batch
	for from := start; from < end; from += 1000 {
		batches = append(batches, idBatch(t, ordersSchema, from, min(1000, end-from)))
	}
	if err := write(t, s, ingestion, ordersSchema, batches...); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// idBatch builds rows with ids start..start+count-1 for schema's first two
// columns, an int64 and a string.
func idBatch(t testing.TB, schema rowmodel.Schema, start, count int) *arrowbatch.Batch {
	t.Helper()
	builder := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(schema))
	defer builder.Release()
	for id := start; id < start+count; id++ {
		builder.Field(0).(*array.Int64Builder).Append(int64(id))
		for i := 1; i < len(schema.Fields); i++ {
			builder.Field(i).(*array.StringBuilder).Append("note-" + strconv.Itoa(id))
		}
	}
	batch := arrowbatch.NewBatch(builder.NewRecordBatch(), arrowbatch.NewOperations(nil))
	batch.Resource = "orders"
	return batch
}

// localStore opens the env's directory as the sink does.
func (e *testEnv) localStore(t testing.TB) *store {
	t.Helper()
	st, err := openStore(context.Background(), storageConfig{kind: storageLocal, directory: e.dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// snapshot reads the orders table's log.
func (e *testEnv) snapshot(t testing.TB) *deltalog.Snapshot {
	t.Helper()
	snap, err := deltalog.NewTable(e.localStore(t), "lake/orders").Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// commit reads one version of the orders log.
func (e *testEnv) commit(t testing.TB, version int) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(e.dir, "lake", "orders", "_delta_log", strings.Repeat("0", 20-len(strconv.Itoa(version)))+strconv.Itoa(version)+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// readTable reads every live data file of the orders table.
func (e *testEnv) readTable(t testing.TB) []arrow.Table {
	t.Helper()
	var out []arrow.Table
	for _, add := range e.snapshot(t).Files() {
		out = append(out, readParquet(t, filepath.Join(e.dir, "lake", "orders", add.Path)))
	}
	return out
}

func readParquet(t testing.TB, name string) arrow.Table {
	t.Helper()
	rdr, err := file.OpenParquetFile(name, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rdr.Close() }()
	fr, err := pqarrow.NewFileReader(rdr, pqarrow.ArrowReadProperties{}, memory.DefaultAllocator)
	if err != nil {
		t.Fatal(err)
	}
	tbl, err := fr.ReadTable(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tbl.Release)
	return tbl
}

// ids is every id in the orders table, sorted.
func (e *testEnv) ids(t testing.TB) []int64 {
	t.Helper()
	var ids []int64
	for _, tbl := range e.readTable(t) {
		idx := tbl.Schema().FieldIndices("id")
		if len(idx) != 1 {
			t.Fatalf("data file schema %s has no id", tbl.Schema())
		}
		for _, chunk := range tbl.Column(idx[0]).Data().Chunks() {
			ids = append(ids, chunk.(*array.Int64).Int64Values()...)
		}
	}
	slices.Sort(ids)
	return ids
}

func span(start, end int) []int64 {
	out := make([]int64, 0, end-start)
	for i := start; i < end; i++ {
		out = append(out, int64(i))
	}
	return out
}

// parquetFiles lists the data files in the orders folder, live or not.
func (e *testEnv) parquetFiles(t testing.TB) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(e.dir, "lake", "orders", "*.parquet"))
	if err != nil {
		t.Fatal(err)
	}
	return matches
}
