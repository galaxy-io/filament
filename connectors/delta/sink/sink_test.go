package delta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet/file"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/connectors/delta/internal/deltalog"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestSpec(t *testing.T) {
	spec := New().Spec()
	if spec.Name != "delta" || spec.SchemaField != "prefix" || !spec.Capabilities.Schematized || !spec.Capabilities.ReusableSession {
		t.Fatalf("spec = %+v", spec)
	}
	var modes []filament.WriteMode
	for _, c := range spec.Capabilities.WritePolicies {
		if c.Durability != filament.DurabilityAfterCommit || c.Atomicity != filament.AtomicityResource {
			t.Fatalf("capability %+v is not commit-durable per resource", c)
		}
		modes = append(modes, c.Mode)
	}
	if !slices.Equal(modes, []filament.WriteMode{filament.WriteReplace, filament.WriteAppend, filament.WriteAppend}) {
		t.Fatalf("modes = %v", modes)
	}
	for _, ingestion := range []filament.IngestionType{filament.IngestionFullReplace, filament.IngestionFullAppend, filament.IngestionCDCAppend} {
		if err := filament.ValidateSinkIngestion(spec, ingestion); err != nil {
			t.Errorf("%s: %v", ingestion, err)
		}
	}
	for _, ingestion := range []filament.IngestionType{filament.IngestionFullUpsert, filament.IngestionCDCMerge, filament.IngestionIncrementalDelete} {
		if err := filament.ValidateSinkIngestion(spec, ingestion); err == nil {
			t.Errorf("%s: want unsupported", ingestion)
		}
	}
}

func TestAppendCreatesTableAndAppends(t *testing.T) {
	env := newTestEnv(t)
	env.run(t, filament.IngestionFullAppend, 0, 2500)
	env.run(t, filament.IngestionFullAppend, 2500, 2600)

	if got := env.ids(t); !slices.Equal(got, span(0, 2600)) {
		t.Fatalf("ids = %d rows, want 0..2599", len(got))
	}
	snap := env.snapshot(t)
	if snap.Version != 2 || snap.Protocol.MinReaderVersion != 1 || snap.Protocol.MinWriterVersion != 2 {
		t.Fatalf("version %d protocol %+v", snap.Version, snap.Protocol)
	}
	for _, col := range snap.Schema.Fields {
		if !col.Nullable {
			t.Errorf("column %s is NOT NULL; the sink creates nullable columns", col.Name)
		}
	}
	if v0 := env.commit(t, 0); !strings.Contains(v0, `"operation":"CREATE TABLE"`) {
		t.Fatalf("version 0 = %s", v0)
	}
	v1 := env.commit(t, 1)
	for _, want := range []string{`"operation":"WRITE"`, `"mode":"Append"`, `"isBlindAppend":true`, `"numOutputRows":"2500"`, `\"numRecords\":2500`, `"engineInfo":"Filament/`} {
		if !strings.Contains(v1, want) {
			t.Errorf("version 1 lacks %s:\n%s", want, v1)
		}
	}
	if strings.Contains(v1, `"remove"`) {
		t.Errorf("an append removed files:\n%s", v1)
	}
}

func TestReplaceSwapsTheTablesFiles(t *testing.T) {
	env := newTestEnv(t)
	env.run(t, filament.IngestionFullReplace, 0, 50)
	env.run(t, filament.IngestionFullReplace, 50, 60)
	if got := env.ids(t); !slices.Equal(got, span(50, 60)) {
		t.Fatalf("ids = %v", got)
	}
	v2 := env.commit(t, 2)
	if !strings.Contains(v2, `"remove"`) || !strings.Contains(v2, `"mode":"Overwrite"`) || !strings.Contains(v2, `"isBlindAppend":false`) {
		t.Fatalf("version 2 = %s", v2)
	}

	// A replace that receives no rows empties the table.
	env.run(t, filament.IngestionFullReplace, 0, 0)
	if snap := env.snapshot(t); snap.Version != 3 || len(snap.Files()) != 0 {
		t.Fatalf("version %d files %v", snap.Version, snap.Files())
	}
	if got := env.ids(t); len(got) != 0 {
		t.Fatalf("ids = %v", got)
	}
}

func TestAppendWithoutRowsCommitsNothing(t *testing.T) {
	env := newTestEnv(t)
	env.run(t, filament.IngestionFullAppend, 0, 0)
	if snap := env.snapshot(t); snap.Version != 0 {
		t.Fatalf("version = %d, want only the table's creation", snap.Version)
	}
}

func TestAbortDeletesUncommittedFiles(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	s := env.open(t, filament.IngestionFullAppend)
	if err := s.EnsureSchema(ctx, "orders", ordersSchema); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	// Small row groups and files, so the abort finds finished files as well
	// as an open one.
	s.groupBytes = 1
	defer func(n int64) { targetFileBytes = n }(targetFileBytes)
	targetFileBytes = 1
	for i := range 3 {
		if _, err := s.Apply(ctx, idBatch(t, ordersSchema, i*10, 10), filament.ApplyOptions{Policy: policyFor(filament.IngestionFullAppend)}); err != nil {
			t.Fatal(err)
		}
	}
	// The first two batches fill one finished file, and the third is in an
	// open one.
	if len(env.parquetFiles(t)) != 1 {
		t.Fatalf("files = %v", env.parquetFiles(t))
	}
	if err := s.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(env.dir, "lake", "orders"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "_delta_log" {
			t.Errorf("abort left %s", e.Name())
		}
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if snap := env.snapshot(t); snap.Version != 0 {
		t.Fatalf("version = %d", snap.Version)
	}
}

func TestRowGroupsCutAtTheirShare(t *testing.T) {
	env := newTestEnv(t)
	s := env.open(t, filament.IngestionFullAppend)
	s.groupBytes = 1 // every batch its own row group
	if err := write(t, s, filament.IngestionFullAppend, ordersSchema,
		idBatch(t, ordersSchema, 0, 5), idBatch(t, ordersSchema, 5, 5), idBatch(t, ordersSchema, 10, 5)); err != nil {
		t.Fatal(err)
	}
	files := env.parquetFiles(t)
	if len(files) != 1 {
		t.Fatalf("files = %v", files)
	}
	rdr, err := file.OpenParquetFile(files[0], false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rdr.Close() }()
	if rdr.NumRowGroups() != 3 || rdr.NumRows() != 15 {
		t.Fatalf("row groups %d rows %d", rdr.NumRowGroups(), rdr.NumRows())
	}
	if got := env.ids(t); !slices.Equal(got, span(0, 15)) {
		t.Fatalf("ids = %v", got)
	}
}

func TestReusableSessionCommitsEachBoundary(t *testing.T) {
	env := newTestEnv(t)
	s := env.open(t, filament.IngestionCDCAppend)
	for i := range 3 {
		if err := write(t, s, filament.IngestionCDCAppend, ordersSchema, idBatch(t, ordersSchema, i*10, 10)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if snap := env.snapshot(t); snap.Version != 3 || len(snap.Files()) != 3 {
		t.Fatalf("version %d, %d files", snap.Version, len(snap.Files()))
	}
	if got := env.ids(t); !slices.Equal(got, span(0, 30)) {
		t.Fatalf("ids = %v", got)
	}
}

func TestSchemaEvolutionAddsNullableColumns(t *testing.T) {
	env := newTestEnv(t)
	narrow := rowmodel.Schema{Resource: "orders", Fields: ordersSchema.Fields[:1], PrimaryKey: []string{"id"}}
	s := env.open(t, filament.IngestionFullAppend)
	if err := write(t, s, filament.IngestionFullAppend, narrow, idBatch(t, narrow, 0, 3)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	env.run(t, filament.IngestionFullAppend, 3, 6)

	if v2 := env.commit(t, 2); !strings.Contains(v2, `"operation":"ADD COLUMNS"`) || !strings.Contains(v2, `"metaData"`) {
		t.Fatalf("version 2 = %s", v2)
	}
	snap := env.snapshot(t)
	note, ok := snap.Schema.Field("note")
	if typ, _ := note.Primitive(); !ok || typ != "string" || !note.Nullable {
		t.Fatalf("note = %+v", note)
	}
	if got := env.ids(t); !slices.Equal(got, span(0, 6)) {
		t.Fatalf("ids = %v", got)
	}

	// A source that drops the column again still writes. Its files leave the
	// column out, and readers see nulls.
	s = env.open(t, filament.IngestionFullAppend)
	if err := write(t, s, filament.IngestionFullAppend, narrow, idBatch(t, narrow, 6, 2)); err != nil {
		t.Fatal(err)
	}
	if got := env.ids(t); !slices.Equal(got, span(0, 8)) {
		t.Fatalf("ids = %v", got)
	}
	if snap := env.snapshot(t); len(snap.Schema.Fields) != 2 {
		t.Fatalf("schema lost a column: %s", snap.Metadata.SchemaString)
	}
}

func TestEnsureSchemaRefusesTablesItCannotWrite(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name     string
		protocol deltalog.Protocol
		fields   []deltalog.SchemaField
		config   map[string]string
		ingest   filament.IngestionType
		want     string
	}{
		{name: "deletion vectors", protocol: deltalog.Protocol{MinReaderVersion: 3, MinWriterVersion: 7, ReaderFeatures: []string{"deletionVectors"}, WriterFeatures: []string{"deletionVectors"}}, fields: []deltalog.SchemaField{deltalog.Column("id", "long")}, ingest: filament.IngestionFullAppend, want: "writer version 7"},
		{name: "append-only replace", protocol: deltalog.NewProtocol(), fields: []deltalog.SchemaField{deltalog.Column("id", "long")}, config: map[string]string{"delta.appendOnly": "true"}, ingest: filament.IngestionFullReplace, want: "delta.appendOnly"},
		{name: "narrower column", protocol: deltalog.NewProtocol(), fields: []deltalog.SchemaField{deltalog.Column("id", "integer")}, ingest: filament.IngestionFullAppend, want: `"id" is integer in the table`},
		{name: "nested column", protocol: deltalog.NewProtocol(), fields: []deltalog.SchemaField{{Name: "id", Type: []byte(`{"type":"array","elementType":"long","containsNull":true}`), Nullable: true}}, ingest: filament.IngestionFullAppend, want: "nested type"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestEnv(t)
			tbl := deltalog.NewTable(env.localStore(t), "lake/orders")
			if err := tbl.Commit(ctx, 0, []deltalog.Action{
				{CommitInfo: &deltalog.CommitInfo{Operation: "CREATE TABLE", TxnID: "other"}},
				{Protocol: &tt.protocol},
				{MetaData: &deltalog.Metadata{ID: "x", Format: deltalog.Format{Provider: "parquet"}, SchemaString: deltalog.NewSchema(tt.fields...).String(), PartitionColumns: []string{}, Configuration: tt.config}},
			}); err != nil {
				t.Fatal(err)
			}
			s := env.open(t, tt.ingest)
			err := s.EnsureSchema(ctx, "orders", ordersSchema)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}

func TestEnsureSchemaRejectsNamesDeltaCannotHold(t *testing.T) {
	ctx := context.Background()
	s := newTestEnv(t).open(t, filament.IngestionFullAppend)
	for _, schema := range []rowmodel.Schema{
		{Fields: []rowmodel.Field{{Name: "first name", Logical: rowmodel.LogicalString}}},
		{Fields: []rowmodel.Field{{Name: "id", Logical: rowmodel.LogicalInt64}, {Name: "ID", Logical: rowmodel.LogicalInt64}}},
		{},
	} {
		if err := s.EnsureSchema(ctx, "orders", schema); err == nil {
			t.Errorf("%+v: want an error", schema.Fields)
		}
	}
	for _, resource := range []string{"", ".", "..", "a/b", "__0x61__", "a__0x2e__b"} {
		if err := s.EnsureSchema(ctx, resource, ordersSchema); err == nil {
			t.Errorf("resource %q: want an error", resource)
		}
	}
}

func TestAddColumnsKeepsFormatOptionsAMap(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	// Another engine wrote metaData without format.options. A new column must
	// not turn it into null, which some readers refuse.
	narrow := deltalog.NewSchema(deltalog.Column("id", "long")).String()
	quoted, _ := json.Marshal(narrow)
	v0 := `{"commitInfo":{"operation":"CREATE TABLE","txnId":"other"}}` + "\n" +
		`{"protocol":{"minReaderVersion":1,"minWriterVersion":2}}` + "\n" +
		`{"metaData":{"id":"x","format":{"provider":"parquet"},"schemaString":` + string(quoted) + `,"partitionColumns":[],"configuration":{}}}` + "\n"
	if err := env.localStore(t).PutIfAbsent(ctx, "lake/orders/_delta_log/00000000000000000000.json", []byte(v0)); err != nil {
		t.Fatal(err)
	}
	env.run(t, filament.IngestionFullAppend, 0, 3)
	if v1 := env.commit(t, 1); !strings.Contains(v1, `"operation":"ADD COLUMNS"`) || !strings.Contains(v1, `"format":{"provider":"parquet","options":{}}`) {
		t.Fatalf("version 1 = %s", v1)
	}
}

func TestNotNullColumnsOfExistingTablesAreEnforced(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	id := deltalog.Column("id", "long")
	id.Nullable = false
	note := deltalog.Column("note", "string")
	note.Nullable = false
	protocol := deltalog.NewProtocol()
	if err := deltalog.NewTable(env.localStore(t), "lake/orders").Commit(ctx, 0, []deltalog.Action{
		{CommitInfo: &deltalog.CommitInfo{Operation: "CREATE TABLE", TxnID: "other"}},
		{Protocol: &protocol},
		{MetaData: &deltalog.Metadata{ID: "x", Format: deltalog.Format{Provider: "parquet"}, SchemaString: deltalog.NewSchema(id, note).String(), PartitionColumns: []string{}}},
	}); err != nil {
		t.Fatal(err)
	}
	env.run(t, filament.IngestionFullAppend, 0, 3)

	s := env.open(t, filament.IngestionFullAppend)
	narrow := rowmodel.Schema{Resource: "orders", Fields: ordersSchema.Fields[:1]}
	if err := s.EnsureSchema(ctx, "orders", narrow); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	_, err := s.Apply(ctx, idBatch(t, narrow, 3, 1), filament.ApplyOptions{Policy: policyFor(filament.IngestionFullAppend)})
	if err == nil || !strings.Contains(err.Error(), `"note" is NOT NULL`) {
		t.Fatalf("err = %v", err)
	}
}

func TestNotNullSetDuringTheRunFailsTheCommit(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	env.run(t, filament.IngestionFullAppend, 0, 3)
	s := env.open(t, filament.IngestionFullAppend)
	if err := s.EnsureSchema(ctx, "orders", ordersSchema); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	builder := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(ordersSchema))
	builder.Field(0).(*array.Int64Builder).Append(100)
	builder.Field(1).AppendNull()
	batch := arrowbatch.NewBatch(builder.NewRecordBatch(), arrowbatch.NewOperations(nil))
	builder.Release()
	batch.Resource = "orders"
	if _, err := s.Apply(ctx, batch, filament.ApplyOptions{Policy: policyFor(filament.IngestionFullAppend)}); err != nil {
		t.Fatal(err)
	}
	// Another engine runs ALTER COLUMN note SET NOT NULL before the commit.
	snap := env.snapshot(t)
	meta := snap.Metadata
	var fields []deltalog.SchemaField
	for _, f := range snap.Schema.Fields {
		f.Nullable = f.Nullable && f.Name != "note"
		fields = append(fields, f)
	}
	meta.SchemaString = deltalog.NewSchema(fields...).String()
	if err := deltalog.NewTable(env.localStore(t), "lake/orders").Commit(ctx, snap.Version+1, []deltalog.Action{
		{CommitInfo: &deltalog.CommitInfo{Operation: "CHANGE COLUMN", TxnID: "other"}},
		{MetaData: &meta},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(ctx); err == nil || !strings.Contains(err.Error(), `"note" is now NOT NULL`) {
		t.Fatalf("err = %v, want the null note refused", err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if v := env.snapshot(t).Version; v != snap.Version+1 {
		t.Fatalf("version = %d, want only the other writer's change", v)
	}
}

// racingStore lets another writer take the next version just before the
// sink's first data commit.
type racingStore struct {
	deltalog.Store
	once  sync.Once
	other func(ctx context.Context, key string) error
}

func (r *racingStore) PutIfAbsent(ctx context.Context, key string, data []byte) error {
	if strings.Contains(string(data), `"operation":"WRITE"`) {
		var err error
		r.once.Do(func() { err = r.other(ctx, key) })
		if err != nil {
			return err
		}
	}
	return r.Store.PutIfAbsent(ctx, key, data)
}

func foreignAppend(store deltalog.Store) func(context.Context, string) error {
	return func(ctx context.Context, key string) error {
		return store.PutIfAbsent(ctx, key, []byte(`{"commitInfo":{"operation":"WRITE","isBlindAppend":true,"txnId":"other"}}`+"\n"+
			`{"add":{"path":"other.parquet","partitionValues":{},"size":1,"modificationTime":1,"dataChange":true}}`+"\n"))
	}
}

func TestAppendRetriesAfterLosingItsVersion(t *testing.T) {
	env := newTestEnv(t)
	env.run(t, filament.IngestionFullAppend, 0, 10)
	s := env.open(t, filament.IngestionFullAppend)
	s.logStore = &racingStore{Store: s.logStore, other: foreignAppend(s.logStore)}
	if err := write(t, s, filament.IngestionFullAppend, ordersSchema, idBatch(t, ordersSchema, 10, 10)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	snap := env.snapshot(t)
	if snap.Version != 3 || len(snap.Files()) != 3 {
		t.Fatalf("version %d files %v", snap.Version, snap.Files())
	}
	if v2 := env.commit(t, 2); !strings.Contains(v2, `"txnId":"other"`) {
		t.Fatalf("version 2 = %s", v2)
	}
}

func TestReplaceDoesNotRetryAfterLosingItsVersion(t *testing.T) {
	env := newTestEnv(t)
	env.run(t, filament.IngestionFullReplace, 0, 10)
	s := env.open(t, filament.IngestionFullReplace)
	s.logStore = &racingStore{Store: s.logStore, other: foreignAppend(s.logStore)}
	err := write(t, s, filament.IngestionFullReplace, ordersSchema, idBatch(t, ordersSchema, 10, 10))
	if !errors.Is(err, deltalog.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	// Nothing landed, so the session closes clean and deletes the files.
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if snap := env.snapshot(t); snap.Version != 2 {
		t.Fatalf("version = %d", snap.Version)
	}
	if files := env.parquetFiles(t); len(files) != 1 {
		t.Fatalf("files = %v, want only the first run's file", files)
	}
}

func TestReplaceFailsWhenAnotherWriterCommitsDuringIt(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	env.run(t, filament.IngestionFullReplace, 0, 10)
	s := env.open(t, filament.IngestionFullReplace)
	if err := s.EnsureSchema(ctx, "orders", ordersSchema); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(ctx, idBatch(t, ordersSchema, 10, 10), filament.ApplyOptions{Policy: policyFor(filament.IngestionFullReplace)}); err != nil {
		t.Fatal(err)
	}
	// Another writer appends after the sink read the table and before it
	// commits. The replace must not drop that file unseen.
	if err := foreignAppend(env.localStore(t))(ctx, "lake/orders/_delta_log/00000000000000000002.json"); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(ctx); !errors.Is(err, deltalog.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	snap := env.snapshot(t)
	if snap.Version != 2 || len(snap.Files()) != 2 {
		t.Fatalf("version %d files %v, want the other writer's append kept", snap.Version, snap.Files())
	}
	if files := env.parquetFiles(t); len(files) != 1 {
		t.Fatalf("files = %v, want the replace's file deleted", files)
	}
}

func TestReplaceFailsWhenAnotherWriterCommitsBeforeALaterEnsureSchema(t *testing.T) {
	withExtra := ordersSchema
	withExtra.Fields = append(slices.Clone(ordersSchema.Fields), rowmodel.Field{Name: "extra", Logical: rowmodel.LogicalString, Nullable: true})
	for name, later := range map[string]rowmodel.Schema{"same schema": ordersSchema, "added column": withExtra} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			env := newTestEnv(t)
			env.run(t, filament.IngestionFullReplace, 0, 10)
			s := env.open(t, filament.IngestionFullReplace)
			if err := s.EnsureSchema(ctx, "orders", ordersSchema); err != nil {
				t.Fatal(err)
			}
			if err := s.Begin(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Apply(ctx, idBatch(t, ordersSchema, 10, 10), filament.ApplyOptions{Policy: policyFor(filament.IngestionFullReplace)}); err != nil {
				t.Fatal(err)
			}
			if err := foreignAppend(env.localStore(t))(ctx, "lake/orders/_delta_log/00000000000000000002.json"); err != nil {
				t.Fatal(err)
			}
			// The pipeline prepares the table again before the commit. That
			// reads the other writer's append and must not accept it.
			if err := s.EnsureSchema(ctx, "orders", later); err != nil {
				t.Fatal(err)
			}
			if err := s.Commit(ctx); !errors.Is(err, deltalog.ErrConflict) {
				t.Fatalf("err = %v, want ErrConflict", err)
			}
			if err := s.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if snap := env.snapshot(t); len(snap.Files()) != 2 {
				t.Fatalf("version %d files %v, want the other writer's append kept", snap.Version, snap.Files())
			}
		})
	}
}

func TestReplaceAddingAColumnDuringTheRunStillCommits(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	env.run(t, filament.IngestionFullReplace, 0, 10)
	s := env.open(t, filament.IngestionFullReplace)
	if err := s.EnsureSchema(ctx, "orders", ordersSchema); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(ctx, idBatch(t, ordersSchema, 10, 10), filament.ApplyOptions{Policy: policyFor(filament.IngestionFullReplace)}); err != nil {
		t.Fatal(err)
	}
	withExtra := ordersSchema
	withExtra.Fields = append(slices.Clone(ordersSchema.Fields), rowmodel.Field{Name: "extra", Logical: rowmodel.LogicalString, Nullable: true})
	// The sink's own ADD COLUMNS commit is not another writer's.
	if err := s.EnsureSchema(ctx, "orders", withExtra); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if snap := env.snapshot(t); snap.Version != 3 || len(snap.Files()) != 1 {
		t.Fatalf("version %d files %v, want the replace after the added column", snap.Version, snap.Files())
	}
}

func TestReplaceAcrossEpochsSeesItsOwnCommits(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	s := env.open(t, filament.IngestionFullReplace)
	if err := write(t, s, filament.IngestionFullReplace, ordersSchema, idBatch(t, ordersSchema, 0, 10)); err != nil {
		t.Fatal(err)
	}
	// The next epoch reads the first epoch's commit as its own, not as
	// another writer's.
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(ctx, idBatch(t, ordersSchema, 10, 10), filament.ApplyOptions{Policy: policyFor(filament.IngestionFullReplace)}); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(ctx); err != nil {
		t.Fatalf("second epoch: %v", err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCancelledCommitStopsTheUpload(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	env.run(t, filament.IngestionFullAppend, 0, 10)
	s := env.open(t, filament.IngestionFullAppend)
	if err := s.EnsureSchema(ctx, "orders", ordersSchema); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(ctx, idBatch(t, ordersSchema, 10, 10), filament.ApplyOptions{Policy: policyFor(filament.IngestionFullAppend)}); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.Commit(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the upload stopped", err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if snap := env.snapshot(t); snap.Version != 1 || len(env.parquetFiles(t)) != 1 {
		t.Fatalf("version %d files %v, want nothing new", snap.Version, env.parquetFiles(t))
	}
}

// busyStore answers the sink's first data commit the way S3 answers a
// conditional write that races one still in progress. It stores nothing, and
// the other write is not readable yet.
type busyStore struct {
	deltalog.Store
	once sync.Once
}

func (b *busyStore) PutIfAbsent(ctx context.Context, key string, data []byte) error {
	busy := false
	if strings.Contains(string(data), `"operation":"WRITE"`) {
		b.once.Do(func() { busy = true })
	}
	if busy {
		return fmt.Errorf("%s: %w", key, deltalog.ErrBusy)
	}
	return b.Store.PutIfAbsent(ctx, key, data)
}

func TestAppendRetriesWhileAnotherCommitIsInProgress(t *testing.T) {
	env := newTestEnv(t)
	env.run(t, filament.IngestionFullAppend, 0, 10)
	s := env.open(t, filament.IngestionFullAppend)
	s.logStore = &busyStore{Store: s.logStore}
	if err := write(t, s, filament.IngestionFullAppend, ordersSchema, idBatch(t, ordersSchema, 10, 10)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if snap := env.snapshot(t); snap.Version != 2 || len(snap.Files()) != 2 {
		t.Fatalf("version %d files %v", snap.Version, snap.Files())
	}
}

func TestEmptyBatchAddsNoFile(t *testing.T) {
	env := newTestEnv(t)
	env.run(t, filament.IngestionFullAppend, 0, 10)
	s := env.open(t, filament.IngestionFullAppend)
	// A transform that drops every row leaves a slice with no rows.
	full := idBatch(t, ordersSchema, 10, 5)
	defer full.Release()
	empty := arrowbatch.NewBatch(full.Rows().NewSlice(0, 0), arrowbatch.NewOperations(nil))
	empty.Resource = "orders"
	if err := write(t, s, filament.IngestionFullAppend, ordersSchema, empty); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if snap := env.snapshot(t); snap.Version != 1 || len(env.parquetFiles(t)) != 1 {
		t.Fatalf("version %d files %v, want no new version or file", snap.Version, env.parquetFiles(t))
	}
}

func TestUncertainCommitFailsClose(t *testing.T) {
	env := newTestEnv(t)
	s := env.open(t, filament.IngestionFullAppend)
	s.logStore = &racingStore{Store: s.logStore, other: func(context.Context, string) error {
		return errors.New("connection reset")
	}}
	err := write(t, s, filament.IngestionFullAppend, ordersSchema, idBatch(t, ordersSchema, 0, 10))
	var uncertain *deltalog.UncertainError
	if !errors.As(err, &uncertain) {
		t.Fatalf("err = %v, want *UncertainError", err)
	}
	err = s.Close(context.Background())
	if err == nil || !strings.Contains(err.Error(), "quiescence is unproven") {
		t.Fatalf("close err = %v", err)
	}
	if len(env.parquetFiles(t)) != 1 {
		t.Fatalf("files a commit may reference must stay: %v", env.parquetFiles(t))
	}
}

func TestConcurrentWritersAppendToOneTable(t *testing.T) {
	env := newTestEnv(t)
	env.run(t, filament.IngestionFullAppend, 0, 0)
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for w := range 4 {
		wg.Go(func() {
			s := env.open(t, filament.IngestionCDCAppend)
			for i := range 5 {
				from := (w*5 + i) * 10
				if err := write(t, s, filament.IngestionCDCAppend, ordersSchema, idBatch(t, ordersSchema, from, 10)); err != nil {
					errs <- err
					return
				}
			}
			errs <- s.Close(context.Background())
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if snap := env.snapshot(t); snap.Version != 20 {
		t.Fatalf("version = %d, want 20 commits after the creation", snap.Version)
	}
	if got := env.ids(t); !slices.Equal(got, span(0, 200)) {
		t.Fatalf("ids = %d rows", len(got))
	}
}

func TestApplyRejectsModesItDoesNotWrite(t *testing.T) {
	ctx := context.Background()
	s := newTestEnv(t).open(t, filament.IngestionFullAppend)
	if err := s.EnsureSchema(ctx, "orders", ordersSchema); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	batch := idBatch(t, ordersSchema, 0, 1)
	defer batch.Release()
	if _, err := s.Apply(ctx, batch, filament.ApplyOptions{Policy: policyFor(filament.IngestionCDCMerge)}); err == nil {
		t.Fatal("merge: want an error")
	}
}

func TestCommitInfoIsValidJSON(t *testing.T) {
	env := newTestEnv(t)
	env.run(t, filament.IngestionFullAppend, 0, 3)
	for v := range 2 {
		for _, line := range strings.Split(strings.TrimSpace(env.commit(t, v)), "\n") {
			var action map[string]json.RawMessage
			if err := json.Unmarshal([]byte(line), &action); err != nil || len(action) != 1 {
				t.Fatalf("version %d line %q: %v", v, line, err)
			}
		}
	}
}

// afterSchemaCommitStore lets another writer take the next version right
// after the sink commits its ADD COLUMNS.
type afterSchemaCommitStore struct {
	deltalog.Store
	once  sync.Once
	other func(ctx context.Context, key string) error
}

func (a *afterSchemaCommitStore) PutIfAbsent(ctx context.Context, key string, data []byte) error {
	if err := a.Store.PutIfAbsent(ctx, key, data); err != nil {
		return err
	}
	if !strings.Contains(string(data), `"operation":"ADD COLUMNS"`) {
		return nil
	}
	var err error
	a.once.Do(func() {
		// The next version is the one after the key's number.
		base := filepath.Base(key)
		var v int
		if _, scanErr := fmt.Sscanf(base, "%d.json", &v); scanErr != nil {
			err = scanErr
			return
		}
		err = a.other(ctx, filepath.Join(filepath.Dir(key), fmt.Sprintf("%020d.json", v+1)))
	})
	return err
}

// beforeSchemaCommitStore lets another writer take the version of the
// sink's first n ADD COLUMNS commits.
type beforeSchemaCommitStore struct {
	deltalog.Store
	n     int
	other func(ctx context.Context, key string) error
}

func (b *beforeSchemaCommitStore) PutIfAbsent(ctx context.Context, key string, data []byte) error {
	if b.n > 0 && strings.Contains(string(data), `"operation":"ADD COLUMNS"`) {
		b.n--
		if err := b.other(ctx, key); err != nil {
			return err
		}
	}
	return b.Store.PutIfAbsent(ctx, key, data)
}

func TestEnsureSchemaKeepsTheColumnsItAddsOnItsLastTry(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	env.run(t, filament.IngestionFullAppend, 0, 10)
	s := env.open(t, filament.IngestionFullAppend)
	// The sink loses its version commitRetries times and wins the next.
	s.logStore = &beforeSchemaCommitStore{Store: s.logStore, n: commitRetries, other: foreignAppend(s.logStore)}
	withExtra := ordersSchema
	withExtra.Fields = append(slices.Clone(ordersSchema.Fields), rowmodel.Field{Name: "extra", Logical: rowmodel.LogicalString, Nullable: true})
	if err := s.EnsureSchema(ctx, "orders", withExtra); err != nil {
		t.Fatalf("EnsureSchema = %v, want the commit that won on the last try kept", err)
	}
	if s.tables["orders"] == nil {
		t.Fatal("the table was not registered")
	}
	if _, ok := env.snapshot(t).Schema.Field("extra"); !ok {
		t.Fatal("the column was not added")
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestReplaceFailsWhenAnotherWriterCommitsAfterTheSinksOwnSchemaCommit(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	env.run(t, filament.IngestionFullReplace, 0, 10)
	s := env.open(t, filament.IngestionFullReplace)
	s.logStore = &afterSchemaCommitStore{Store: s.logStore, other: foreignAppend(s.logStore)}
	withExtra := ordersSchema
	withExtra.Fields = append(slices.Clone(ordersSchema.Fields), rowmodel.Field{Name: "extra", Logical: rowmodel.LogicalString, Nullable: true})
	// The sink adds the column at version 2, and another writer commits
	// version 3 before the sink reads its own commit back. The read-back is
	// a retry of the same first EnsureSchema, and it must not take that
	// commit as one the run has seen.
	if err := s.EnsureSchema(ctx, "orders", withExtra); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(ctx, idBatch(t, withExtra, 10, 10), filament.ApplyOptions{Policy: policyFor(filament.IngestionFullReplace)}); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(ctx); !errors.Is(err, deltalog.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if snap := env.snapshot(t); snap.Version != 3 || len(snap.Files()) != 2 {
		t.Fatalf("version %d files %v, want the other writer's append kept", snap.Version, snap.Files())
	}
}
