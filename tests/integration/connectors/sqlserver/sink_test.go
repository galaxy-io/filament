//go:build integration

package sqlserver_test

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/decimal128"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/conform"
	sink "github.com/galaxy-io/filament/connectors/sqlserver/sink"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	"github.com/galaxy-io/filament/tests/testcontainers"
)

var sinkTypesSchema = rowmodel.Schema{
	PrimaryKey: []string{"id"},
	Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "flag", Logical: rowmodel.LogicalBool, Nullable: true},
		{Name: "small", Logical: rowmodel.LogicalInt16, Nullable: true},
		{Name: "num", Logical: rowmodel.LogicalInt32, Nullable: true},
		{Name: "ratio", Logical: rowmodel.LogicalFloat32, Nullable: true},
		{Name: "score", Logical: rowmodel.LogicalFloat64, Nullable: true},
		{Name: "amount", Logical: rowmodel.LogicalDecimal, Precision: 20, Scale: 4, Nullable: true},
		{Name: "big", Logical: rowmodel.LogicalDecimal, Nullable: true},
		{Name: "name", Logical: rowmodel.LogicalString, Nullable: true},
		{Name: "blob", Logical: rowmodel.LogicalBytes, Nullable: true},
		{Name: "day", Logical: rowmodel.LogicalDate, Nullable: true},
		{Name: "tod", Logical: rowmodel.LogicalTime, Nullable: true},
		{Name: "at", Logical: rowmodel.LogicalTimestamp, Nullable: true},
		{Name: "at_tz", Logical: rowmodel.LogicalTimestampTZ, Nullable: true},
		{Name: "uid", Logical: rowmodel.LogicalUUID, Nullable: true},
		{Name: "meta", Logical: rowmodel.LogicalJSON, Nullable: true},
	},
}

var sinkKVSchema = rowmodel.Schema{
	PrimaryKey: []string{"k"},
	Fields: []rowmodel.Field{
		{Name: "k", Logical: rowmodel.LogicalString},
		{Name: "v", Logical: rowmodel.LogicalInt64, Nullable: true},
	},
}

func TestSQLServerSink(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	ms := testcontainers.MSSQLContainer(t)

	open := func(t *testing.T, ingestion filament.IngestionType, resource string, schema rowmodel.Schema) (*sink.Sink, filament.WritePolicy) {
		t.Helper()
		policy := filament.WritePolicyForIngestion(ingestion)
		policy.Keys = schema.PrimaryKey
		s := sink.New()
		run := filament.RunSpec{
			Run:           "sink-test",
			Sink:          filament.Ref{Connector: "sqlserver", Config: map[string]any{"connection_method": "url", "dsn": ms.DSN, "schema": "landing"}},
			WritePolicies: map[string]filament.WritePolicy{resource: policy},
		}
		if err := s.Validate(filament.NewConfig(run.Sink.Config)); err != nil {
			t.Fatal(err)
		}
		if err := s.Open(ctx, run); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close(ctx) })
		if err := s.EnsureSchema(ctx, resource, schema); err != nil {
			t.Fatal(err)
		}
		if err := s.Begin(ctx); err != nil {
			t.Fatal(err)
		}
		return s, policy
	}
	apply := func(t *testing.T, s *sink.Sink, policy filament.WritePolicy, b *arrowbatch.Batch) error {
		t.Helper()
		defer b.Release()
		_, err := s.Apply(ctx, b, filament.ApplyOptions{Policy: policy})
		return err
	}
	kv := func(t *testing.T, table string) map[string]int64 {
		t.Helper()
		rows, err := ms.DB.QueryContext(ctx, "SELECT k, v FROM landing."+table)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		out := map[string]int64{}
		for rows.Next() {
			var k string
			var v int64
			if err := rows.Scan(&k, &v); err != nil {
				t.Fatal(err)
			}
			out[k] = v
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// ensure prepares resource on the database dsn names and returns
	// EnsureSchema's error.
	ensure := func(t *testing.T, dsn, resource string, schema rowmodel.Schema, ingestion filament.IngestionType) error {
		t.Helper()
		s := sink.New()
		run := filament.RunSpec{
			Run: "sink-test", Sink: filament.Ref{Connector: "sqlserver", Config: map[string]any{"connection_method": "url", "dsn": dsn, "schema": "landing"}},
			WritePolicies: map[string]filament.WritePolicy{resource: filament.WritePolicyForIngestion(ingestion)},
		}
		if err := s.Open(ctx, run); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close(ctx) }()
		return s.EnsureSchema(ctx, resource, schema)
	}

	t.Run("column code pages and CLR metadata", func(t *testing.T) {
		if _, err := ms.DB.ExecContext(ctx, `IF SCHEMA_ID('landing') IS NULL EXEC('CREATE SCHEMA landing');
		CREATE TABLE landing.code_pages (
			place geography NULL,
			west varchar(20) COLLATE Latin1_General_100_CI_AS NULL,
			unicode_text varchar(20) COLLATE Latin1_General_100_CI_AS_SC_UTF8 NULL,
			east varchar(3) COLLATE Japanese_CI_AS NULL)`); err != nil {
			t.Fatal(err)
		}
		model := rowmodel.Schema{Resource: "code_pages", Fields: []rowmodel.Field{
			{Name: "west", Logical: rowmodel.LogicalString, Nullable: true},
			{Name: "unicode_text", Logical: rowmodel.LogicalString, Nullable: true},
			{Name: "east", Logical: rowmodel.LogicalString, Nullable: true},
		}}
		s, _ := open(t, filament.IngestionFullAppend, model.Resource, model)
		live, err := s.DestinationColumns(ctx, model.Resource)
		if err != nil || len(live.Fields) != 4 {
			t.Fatalf("columns: %v %v", live, err)
		}
		plan, err := conform.Compile(model, conform.Profile{}, s.Spec().Types, conform.WithColumns(live))
		if err != nil {
			t.Fatal(err)
		}
		v := strings.Repeat("é", 20)
		raw := testutil.BuildBatch(model.Resource, model, [][]any{{v, v, "日本"}, {"日", "x", "a日"}}, nil)
		defer raw.Release()
		out, changes, err := plan.Apply(nil, raw.Rows())
		if err != nil {
			t.Fatal(err)
		}
		defer out.Release()
		if len(changes) != 3 || out.Column(0).ValueStr(0) != v || !out.Column(0).IsNull(1) || out.Column(1).ValueStr(0) != strings.Repeat("é", 10) || out.Column(2).ValueStr(0) != "日" || out.Column(2).ValueStr(1) != "a日" {
			t.Fatalf("code pages: %v %v", out, changes)
		}
	})

	t.Run("legacy text code page", func(t *testing.T) {
		if _, err := ms.DB.ExecContext(ctx, `IF SCHEMA_ID('landing') IS NULL EXEC('CREATE SCHEMA landing');
		CREATE TABLE landing.legacy_text (note text COLLATE Latin1_General_100_CI_AS NULL)`); err != nil {
			t.Fatal(err)
		}
		model := rowmodel.Schema{Resource: "legacy_text", Fields: []rowmodel.Field{{Name: "note", Logical: rowmodel.LogicalString, Nullable: true}}}
		s, policy := open(t, filament.IngestionFullAppend, model.Resource, model)
		live, err := s.DestinationColumns(ctx, model.Resource)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := conform.Compile(model, conform.Profile{}, s.Spec().Types, conform.WithColumns(live))
		if err != nil {
			t.Fatal(err)
		}
		v := strings.Repeat("é", 40)
		raw := testutil.BuildBatch(model.Resource, model, [][]any{{v}, {"日"}}, nil)
		defer raw.Release()
		out, changes, err := plan.Apply(nil, raw.Rows())
		if err != nil {
			t.Fatal(err)
		}
		batch := raw.WithRows(out)
		if len(changes) != 1 || changes[0].Rule != conform.RuleTextEncoding || changes[0].Action != conform.ActionNull || changes[0].Values != 1 {
			batch.Release()
			t.Fatal(changes)
		}
		if err := apply(t, s, policy, batch); err != nil {
			t.Fatal(err)
		}
		if err := s.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		var got string
		var nulls int
		if err := ms.DB.QueryRowContext(ctx, `SELECT MAX(CONVERT(nvarchar(max),note)),SUM(CASE WHEN note IS NULL THEN 1 ELSE 0 END) FROM landing.legacy_text`).Scan(&got, &nulls); err != nil {
			t.Fatal(err)
		}
		if got != v || nulls != 1 {
			t.Fatalf("value %q, nulls %d", got, nulls)
		}
	})

	t.Run("legacy datetime bounds", func(t *testing.T) {
		if _, err := ms.DB.ExecContext(ctx, `IF SCHEMA_ID('landing') IS NULL EXEC('CREATE SCHEMA landing');
		CREATE TABLE landing.legacy_dates (dt datetime NULL, sm smalldatetime NULL)`); err != nil {
			t.Fatal(err)
		}
		model := rowmodel.Schema{Resource: "legacy_dates", Fields: []rowmodel.Field{
			{Name: "dt", Logical: rowmodel.LogicalTimestamp, Nullable: true},
			{Name: "sm", Logical: rowmodel.LogicalTimestamp, Nullable: true},
		}}
		s, _ := open(t, filament.IngestionFullAppend, model.Resource, model)
		live, err := s.DestinationColumns(ctx, model.Resource)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := conform.Compile(model, conform.Profile{}, s.Spec().Types, conform.WithColumns(live))
		if err != nil {
			t.Fatal(err)
		}
		start := func(year int) int64 { return time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC).UnixMicro() }
		raw := testutil.BuildBatch(model.Resource, model, [][]any{{start(1), start(1899)}, {start(1753), start(1900)}, {start(9999), start(2080)}}, nil)
		defer raw.Release()
		out, changes, err := plan.Apply(nil, raw.Rows())
		if err != nil {
			t.Fatal(err)
		}
		defer out.Release()
		if len(changes) != 2 || !out.Column(0).IsNull(0) || out.Column(0).NullN() != 1 || !out.Column(1).IsValid(1) || out.Column(1).NullN() != 2 {
			t.Fatalf("legacy dates: %v %v", out, changes)
		}
	})

	t.Run("every type round trips", func(t *testing.T) {
		s, policy := open(t, filament.IngestionFullReplace, "types", sinkTypesSchema)
		at := time.Date(2026, 8, 1, 12, 34, 56, 123456000, time.UTC).UnixMicro()
		rows := [][]any{
			{
				int64(1), true, int16(-7), int32(42), float32(1.5), 2.25, decimal128.FromI64(12345678), "123456789012345678901234567890.123456789",
				"héllo\t\"wörld\"",
				[]byte{0, 0xff, 0x10},
				int32(20666), int64(3723000001), at, at,
				"00112233-4455-6677-8899-aabbccddeeff", `{"tier":"gold"}`,
			},
			{int64(2), nil, nil, nil, nil, math.NaN(), nil, nil, nil, nil, int32(-800000), nil, int64(math.MaxInt64), nil, nil, nil},
		}
		live, err := s.DestinationColumns(ctx, "types")
		if err != nil || !slices.Equal(live.PrimaryKey, []string{"id"}) {
			t.Fatalf("live columns: %+v, %v", live, err)
		}
		plan, err := conform.Compile(sinkTypesSchema, conform.Profile{}, s.Spec().Types, conform.WithColumns(live))
		if err != nil {
			t.Fatal(err)
		}
		raw := testutil.BuildBatch("types", sinkTypesSchema, rows, nil)
		defer raw.Release()
		fitted, changes, err := plan.Apply(nil, raw.Rows())
		if err != nil {
			t.Fatal(err)
		}
		batch := raw.WithRows(fitted)
		if len(changes) != 3 {
			batch.Release()
			t.Fatalf("expected float, date and timestamp changes, got %v", changes)
		}
		if err := apply(t, s, policy, batch); err != nil {
			t.Fatal(err)
		}
		if err := s.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		var got []string
		r, err := ms.DB.QueryContext(ctx, `SELECT CONCAT_WS('|', id, ISNULL(CAST(flag AS varchar), 'null'), ISNULL(CAST(small AS varchar), 'null'),
			ISNULL(CAST(num AS varchar), 'null'), ISNULL(CAST(ratio AS varchar), 'null'), ISNULL(CAST(score AS varchar), 'null'),
			ISNULL(CAST(amount AS varchar), 'null'), ISNULL(big, 'null'), ISNULL(name, 'null'), ISNULL(CONVERT(varchar, blob, 2), 'null'),
			ISNULL(CONVERT(varchar, day, 23), 'null'), ISNULL(CAST(tod AS varchar(16)), 'null'), ISNULL(CONVERT(varchar, at, 126), 'null'),
			ISNULL(CONVERT(varchar, at_tz, 127), 'null'), ISNULL(LOWER(CAST(uid AS varchar(36))), 'null'), ISNULL(meta, 'null'))
			FROM landing.types ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		for r.Next() {
			var line string
			if err := r.Scan(&line); err != nil {
				t.Fatal(err)
			}
			got = append(got, line)
		}
		if err := r.Err(); err != nil {
			t.Fatal(err)
		}
		want := []string{
			"1|1|-7|42|1.5|2.25|1234.5678|123456789012345678901234567890.123456789|héllo\t\"wörld\"|00FF10|2026-08-01|01:02:03.000001|2026-08-01T12:34:56.123456|2026-08-01T12:34:56.123456Z|00112233-4455-6677-8899-aabbccddeeff|{\"tier\":\"gold\"}",
			"2|null|null|null|null|null|null|null|null|null|null|null|null|null|null|null",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("rows:\n got %q\nwant %q", got, want)
		}
	})

	t.Run("replace truncates before loading", func(t *testing.T) {
		for range 2 {
			s, policy := open(t, filament.IngestionFullReplace, "replaced", sinkKVSchema)
			if err := apply(t, s, policy, testutil.BuildBatch("replaced", sinkKVSchema, [][]any{{"a", int64(1)}, {"b", int64(2)}}, nil)); err != nil {
				t.Fatal(err)
			}
		}
		if got := kv(t, "replaced"); len(got) != 2 {
			t.Fatalf("replace kept %v", got)
		}
	})

	t.Run("upsert keeps the last row per key and keys are case sensitive", func(t *testing.T) {
		s, policy := open(t, filament.IngestionFullUpsert, "upserted", sinkKVSchema)
		if err := apply(t, s, policy, testutil.BuildBatch("upserted", sinkKVSchema, [][]any{{"a", int64(1)}, {"A", int64(2)}}, nil)); err != nil {
			t.Fatal(err)
		}
		if err := apply(t, s, policy, testutil.BuildBatch("upserted", sinkKVSchema, [][]any{{"a", int64(10)}, {"b", int64(20)}, {"a", int64(11)}}, nil)); err != nil {
			t.Fatal(err)
		}
		got := kv(t, "upserted")
		if want := map[string]int64{"a": 11, "A": 2, "b": 20}; !mapsEqual(got, want) {
			t.Fatalf("upsert = %v, want %v", got, want)
		}
	})

	t.Run("merge applies the last operation per key", func(t *testing.T) {
		s, policy := open(t, filament.IngestionCDCMerge, "merged", sinkKVSchema)
		ins, upd, del := rowmodel.OpInsert, rowmodel.OpUpdate, rowmodel.OpDelete
		if err := apply(t, s, policy, testutil.BuildBatch("merged", sinkKVSchema,
			[][]any{{"1", int64(1)}, {"2", int64(2)}, {"3", int64(3)}}, nil)); err != nil {
			t.Fatal(err)
		}
		// A delete carries only its key; the rest of the row is null.
		if err := apply(t, s, policy, testutil.BuildBatch("merged", sinkKVSchema,
			[][]any{{"1", int64(10)}, {"2", nil}, {"3", nil}, {"3", int64(30)}, {"4", int64(4)}, {"4", nil}},
			[]rowmodel.Operation{upd, del, del, ins, ins, del})); err != nil {
			t.Fatal(err)
		}
		got := kv(t, "merged")
		if want := map[string]int64{"1": 10, "3": 30}; !mapsEqual(got, want) {
			t.Fatalf("merge = %v, want %v", got, want)
		}
	})

	t.Run("a failed append lands nothing", func(t *testing.T) {
		s, policy := open(t, filament.IngestionFullAppend, "appended", sinkKVSchema)
		err := apply(t, s, policy, testutil.BuildBatch("appended", sinkKVSchema, [][]any{{"x", int64(1)}, {"x", int64(2)}}, nil))
		if err == nil || !strings.Contains(err.Error(), "PRIMARY KEY") {
			t.Fatalf("duplicate append error = %v", err)
		}
		if got := kv(t, "appended"); len(got) != 0 {
			t.Fatalf("failed append left %v", got)
		}
		// The pool still works after the failed connection was discarded.
		if err := apply(t, s, policy, testutil.BuildBatch("appended", sinkKVSchema, [][]any{{"y", int64(1)}}, nil)); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("an existing table with other column types", func(t *testing.T) {
		if _, err := ms.DB.ExecContext(ctx, `IF SCHEMA_ID('landing') IS NULL EXEC('CREATE SCHEMA landing');
			CREATE TABLE landing.legacy (id int NOT NULL PRIMARY KEY, at datetime NULL, amount money NULL, name varchar(20) NULL, ratio decimal(10,4) NULL)`); err != nil {
			t.Fatal(err)
		}
		schema := rowmodel.Schema{PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{
			{Name: "id", Logical: rowmodel.LogicalInt64},
			{Name: "at", Logical: rowmodel.LogicalTimestamp, Nullable: true},
			{Name: "amount", Logical: rowmodel.LogicalDecimal, Precision: 12, Scale: 2, Nullable: true},
			{Name: "name", Logical: rowmodel.LogicalString, Nullable: true},
			{Name: "ratio", Logical: rowmodel.LogicalDecimal, Precision: 10, Scale: 2, Nullable: true},
		}}
		s, policy := open(t, filament.IngestionFullUpsert, "legacy", schema)
		at := time.Date(2026, 8, 1, 12, 34, 56, 0, time.UTC).UnixMicro()
		if err := apply(t, s, policy, testutil.BuildBatch("legacy", schema, [][]any{
			{int64(1), at, decimal128.FromI64(1250), "abc", decimal128.FromI64(-725)},
		}, nil)); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := ms.DB.QueryRowContext(ctx, `SELECT CONCAT_WS('|', id, CONVERT(varchar, at, 126), amount, name, ratio) FROM landing.legacy`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if want := "1|2026-08-01T12:34:56|12.50|abc|-7.2500"; got != want {
			t.Fatalf("legacy row = %q, want %q", got, want)
		}
	})

	t.Run("receipts carry the CRC of the encoded rows", func(t *testing.T) {
		crcOf := func(ingestion filament.IngestionType, rows [][]any) uint32 {
			s, policy := open(t, ingestion, "crc", sinkKVSchema)
			b := testutil.BuildBatch("crc", sinkKVSchema, rows, nil)
			defer b.Release()
			r, err := s.Apply(ctx, b, filament.ApplyOptions{Policy: policy})
			if err != nil {
				t.Fatal(err)
			}
			if r.EncodedCRC == nil {
				t.Fatal("receipt has no EncodedCRC")
			}
			return *r.EncodedCRC
		}
		first := crcOf(filament.IngestionFullReplace, [][]any{{"a", int64(1)}, {"b", nil}})
		if other := crcOf(filament.IngestionFullReplace, [][]any{{"a", int64(2)}, {"b", nil}}); other == first {
			t.Fatal("different rows share an encoded CRC")
		}
	})

	t.Run("uuid keys differing only in case are one key", func(t *testing.T) {
		schema := rowmodel.Schema{PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{
			{Name: "id", Logical: rowmodel.LogicalUUID}, {Name: "v", Logical: rowmodel.LogicalInt64, Nullable: true},
		}}
		s, policy := open(t, filament.IngestionFullUpsert, "uuid_keys", schema)
		if err := apply(t, s, policy, testutil.BuildBatch("uuid_keys", schema, [][]any{
			{"AAAAAAAA-0000-0000-0000-000000000001", int64(1)}, {"aaaaaaaa-0000-0000-0000-000000000001", int64(2)},
		}, nil)); err != nil {
			t.Fatal(err)
		}
		var n, v int64
		if err := ms.DB.QueryRowContext(ctx, `SELECT COUNT(*), MAX(v) FROM landing.uuid_keys`).Scan(&n, &v); err != nil {
			t.Fatal(err)
		}
		if n != 1 || v != 2 {
			t.Fatalf("uuid upsert left %d rows, v %d", n, v)
		}
	})

	t.Run("binary keys differing only in trailing zero bytes are one key", func(t *testing.T) {
		schema := rowmodel.Schema{PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{
			{Name: "id", Logical: rowmodel.LogicalBytes}, {Name: "v", Logical: rowmodel.LogicalInt64, Nullable: true},
		}}
		s, policy := open(t, filament.IngestionFullUpsert, "binary_keys", schema)
		if err := apply(t, s, policy, testutil.BuildBatch("binary_keys", schema, [][]any{
			{[]byte{1}, int64(1)}, {[]byte{1, 0}, int64(2)}, {[]byte{0, 1}, int64(3)},
		}, nil)); err != nil {
			t.Fatal(err)
		}
		var n int64
		if err := ms.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM landing.binary_keys`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 2 {
			t.Fatalf("binary upsert left %d rows, want 2", n)
		}
	})

	t.Run("composite string keys fit the index key", func(t *testing.T) {
		schema := rowmodel.Schema{PrimaryKey: []string{"a", "b"}, Fields: []rowmodel.Field{
			{Name: "a", Logical: rowmodel.LogicalString}, {Name: "b", Logical: rowmodel.LogicalString}, {Name: "v", Logical: rowmodel.LogicalInt64, Nullable: true},
		}}
		s, policy := open(t, filament.IngestionCDCMerge, "composite", schema)
		long := strings.Repeat("x", 225)
		if err := apply(t, s, policy, testutil.BuildBatch("composite", schema, [][]any{{long, long, int64(1)}, {long, "b", int64(2)}}, nil)); err != nil {
			t.Fatal(err)
		}
		err := apply(t, s, policy, testutil.BuildBatch("composite", schema, [][]any{{long + "x", "b", int64(3)}}, nil))
		if err == nil || !strings.Contains(err.Error(), "exceeds the column") {
			t.Fatalf("over-wide key error = %v", err)
		}
	})

	t.Run("composite keys from SQL Server keep widths that fit the index key", func(t *testing.T) {
		schema := rowmodel.Schema{Engine: "sqlserver", PrimaryKey: []string{"a", "b"}, Fields: []rowmodel.Field{
			{Name: "a", Logical: rowmodel.LogicalString, Native: "nvarchar(400)"},
			{Name: "b", Logical: rowmodel.LogicalString, Native: "nvarchar(50)"},
			{Name: "v", Logical: rowmodel.LogicalInt64, Nullable: true},
		}}
		s, policy := open(t, filament.IngestionCDCMerge, "knownkey", schema)
		a := strings.Repeat("x", 300)
		if err := apply(t, s, policy, testutil.BuildBatch("knownkey", schema, [][]any{{a, strings.Repeat("y", 50), int64(1)}}, nil)); err != nil {
			t.Fatal(err)
		}
		var n, alen int
		if err := ms.DB.QueryRowContext(ctx, `SELECT COUNT(*), MAX(LEN(a)) FROM landing.knownkey`).Scan(&n, &alen); err != nil {
			t.Fatal(err)
		}
		if n != 1 || alen != 300 {
			t.Fatalf("rows %d, key length %d", n, alen)
		}
	})

	t.Run("an existing table with a case-insensitive key", func(t *testing.T) {
		if _, err := ms.DB.ExecContext(ctx, `IF SCHEMA_ID('landing') IS NULL EXEC('CREATE SCHEMA landing');
			CREATE TABLE landing.ci (k nvarchar(50) COLLATE SQL_Latin1_General_CP1_CI_AS NOT NULL PRIMARY KEY, v bigint NULL)`); err != nil {
			t.Fatal(err)
		}
		s, policy := open(t, filament.IngestionCDCMerge, "ci", sinkKVSchema)
		ins, del := rowmodel.OpInsert, rowmodel.OpDelete
		if err := apply(t, s, policy, testutil.BuildBatch("ci", sinkKVSchema, [][]any{{"a", int64(1)}, {"b", int64(2)}, {"c", int64(3)}}, nil)); err != nil {
			t.Fatal(err)
		}
		// The table's collation decides which keys are one: "B" and "b" in a
		// batch collapse, and "A" updates "a".
		if err := apply(t, s, policy, testutil.BuildBatch("ci", sinkKVSchema,
			[][]any{{"A", int64(10)}, {"B", int64(20)}, {"b", int64(21)}, {"C", nil}},
			[]rowmodel.Operation{ins, ins, ins, del})); err != nil {
			t.Fatal(err)
		}
		got := kv(t, "ci")
		if want := map[string]int64{"a": 10, "b": 21}; len(got) != 2 || got["a"]+got["A"] != 10 || got["b"]+got["B"] != 21 {
			t.Fatalf("ci merge = %v, want %v by case-insensitive key", got, want)
		}
	})

	t.Run("an existing table whose column names differ in case", func(t *testing.T) {
		// The test database's collation is case-insensitive, so [ID] is the
		// column the schema calls id.
		if _, err := ms.DB.ExecContext(ctx, `IF SCHEMA_ID('landing') IS NULL EXEC('CREATE SCHEMA landing');
			CREATE TABLE landing.cased (ID bigint NOT NULL PRIMARY KEY, Name nvarchar(20) NULL)`); err != nil {
			t.Fatal(err)
		}
		schema := rowmodel.Schema{PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{
			{Name: "id", Logical: rowmodel.LogicalInt64},
			{Name: "name", Logical: rowmodel.LogicalString, Nullable: true},
			{Name: "extra", Logical: rowmodel.LogicalInt64, Nullable: true},
		}}
		// Append bulk loads into the table, upsert folds through the stage.
		s, policy := open(t, filament.IngestionFullAppend, "cased", schema)
		if err := apply(t, s, policy, testutil.BuildBatch("cased", schema, [][]any{{int64(1), "a", int64(10)}}, nil)); err != nil {
			t.Fatal(err)
		}
		s, policy = open(t, filament.IngestionFullUpsert, "cased", schema)
		if err := apply(t, s, policy, testutil.BuildBatch("cased", schema, [][]any{{int64(1), "b", nil}, {int64(2), "c", int64(20)}}, nil)); err != nil {
			t.Fatal(err)
		}
		var cols int
		if err := ms.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sys.columns WHERE object_id = OBJECT_ID('landing.cased')`).Scan(&cols); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := ms.DB.QueryRowContext(ctx, `SELECT STRING_AGG(CONCAT_WS('|', ID, Name, ISNULL(CAST(extra AS varchar), 'null')), ';') WITHIN GROUP (ORDER BY ID) FROM landing.cased`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if want := "1|b|null;2|c|20"; cols != 3 || got != want {
			t.Fatalf("cased table has %d columns and rows %q, want 3 and %q", cols, got, want)
		}
	})

	t.Run("an existing table with an identity key keeps the source's keys", func(t *testing.T) {
		if _, err := ms.DB.ExecContext(ctx, `IF SCHEMA_ID('landing') IS NULL EXEC('CREATE SCHEMA landing');
			CREATE TABLE landing.ident (id bigint IDENTITY(1,1) NOT NULL PRIMARY KEY, v bigint NULL)`); err != nil {
			t.Fatal(err)
		}
		schema := rowmodel.Schema{PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{
			{Name: "id", Logical: rowmodel.LogicalInt64}, {Name: "v", Logical: rowmodel.LogicalInt64, Nullable: true},
		}}
		// Append bulk loads the key as given. Upsert and merge insert new keys
		// through the fold.
		s, policy := open(t, filament.IngestionFullAppend, "ident", schema)
		if err := apply(t, s, policy, testutil.BuildBatch("ident", schema, [][]any{{int64(5), int64(50)}}, nil)); err != nil {
			t.Fatal(err)
		}
		s, policy = open(t, filament.IngestionFullUpsert, "ident", schema)
		if err := apply(t, s, policy, testutil.BuildBatch("ident", schema, [][]any{{int64(5), int64(51)}, {int64(9), int64(90)}}, nil)); err != nil {
			t.Fatal(err)
		}
		s, policy = open(t, filament.IngestionCDCMerge, "ident", schema)
		if err := apply(t, s, policy, testutil.BuildBatch("ident", schema, [][]any{{int64(9), nil}, {int64(12), int64(120)}},
			[]rowmodel.Operation{rowmodel.OpDelete, rowmodel.OpInsert})); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := ms.DB.QueryRowContext(ctx, `SELECT STRING_AGG(CONCAT(id, '|', v), ';') WITHIN GROUP (ORDER BY id) FROM landing.ident`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if want := "5|51;12|120"; got != want {
			t.Fatalf("identity rows = %q, want %q", got, want)
		}
	})

	t.Run("an existing computed column cannot take the source's values", func(t *testing.T) {
		if _, err := ms.DB.ExecContext(ctx, `IF SCHEMA_ID('landing') IS NULL EXEC('CREATE SCHEMA landing');
			CREATE TABLE landing.computed (id bigint NOT NULL PRIMARY KEY, qty int NULL, total AS (qty * 2))`); err != nil {
			t.Fatal(err)
		}
		withKey := func(fields ...rowmodel.Field) rowmodel.Schema {
			return rowmodel.Schema{PrimaryKey: []string{"id"}, Fields: append([]rowmodel.Field{{Name: "id", Logical: rowmodel.LogicalInt64}}, fields...)}
		}
		qty := rowmodel.Field{Name: "qty", Logical: rowmodel.LogicalInt32, Nullable: true}
		total := rowmodel.Field{Name: "total", Logical: rowmodel.LogicalInt32, Nullable: true}
		note := rowmodel.Field{Name: "note", Logical: rowmodel.LogicalString, Nullable: true}
		if err := ensure(t, ms.DSN, "computed", withKey(qty, note, total), filament.IngestionFullUpsert); err == nil || !strings.Contains(err.Error(), "computed") {
			t.Fatalf("computed column error = %v", err)
		}
		// The refused schema added nothing, not even its missing column.
		var cols int
		if err := ms.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sys.columns WHERE object_id = OBJECT_ID('landing.computed')`).Scan(&cols); err != nil {
			t.Fatal(err)
		}
		if cols != 3 {
			t.Fatalf("refused schema left %d columns, want 3", cols)
		}
		if err := ensure(t, ms.DSN, "computed", withKey(qty), filament.IngestionFullUpsert); err != nil {
			t.Fatalf("a schema without the computed column: %v", err)
		}
	})

	t.Run("two source columns naming one table column are refused", func(t *testing.T) {
		if _, err := ms.DB.ExecContext(ctx, `IF SCHEMA_ID('landing') IS NULL EXEC('CREATE SCHEMA landing');
			CREATE TABLE landing.dup (ID bigint NOT NULL PRIMARY KEY, v int NULL)`); err != nil {
			t.Fatal(err)
		}
		// The test database ignores case, so v and V are both the column v.
		schema := rowmodel.Schema{PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{
			{Name: "id", Logical: rowmodel.LogicalInt64},
			{Name: "v", Logical: rowmodel.LogicalInt32, Nullable: true},
			{Name: "V", Logical: rowmodel.LogicalInt32, Nullable: true},
		}}
		if err := ensure(t, ms.DSN, "dup", schema, filament.IngestionFullUpsert); err == nil || !strings.Contains(err.Error(), "both name") {
			t.Fatalf("ambiguous columns error = %v", err)
		}
	})

	t.Run("a case-sensitive database stages columns that differ only in case", func(t *testing.T) {
		// tempdb keeps the server's case-insensitive collation, where [Code]
		// and [code] would be one temp table column.
		if _, err := ms.DB.ExecContext(ctx, `CREATE DATABASE filament_cs COLLATE Latin1_General_100_CS_AS`); err != nil {
			t.Fatal(err)
		}
		dsn := testcontainers.MSSQLDSN(ms.Host, ms.Port, "filament_cs", nil)
		cs, err := sql.Open("sqlserver", dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cs.Close() }()
		if _, err := cs.ExecContext(ctx, `EXEC('CREATE SCHEMA landing');
			CREATE TABLE landing.cased (id bigint NOT NULL PRIMARY KEY, Code int NULL, code int NULL)`); err != nil {
			t.Fatal(err)
		}
		schema := rowmodel.Schema{PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{
			{Name: "id", Logical: rowmodel.LogicalInt64},
			{Name: "Code", Logical: rowmodel.LogicalInt32, Nullable: true},
			{Name: "code", Logical: rowmodel.LogicalInt32, Nullable: true},
		}}
		policy := filament.WritePolicyForIngestion(filament.IngestionFullUpsert)
		policy.Keys = schema.PrimaryKey
		s := sink.New()
		run := filament.RunSpec{
			Run: "sink-test", Sink: filament.Ref{Connector: "sqlserver", Config: map[string]any{"connection_method": "url", "dsn": dsn, "schema": "landing"}},
			WritePolicies: map[string]filament.WritePolicy{"cased": policy},
		}
		if err := s.Open(ctx, run); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close(ctx) }()
		if err := s.EnsureSchema(ctx, "cased", schema); err != nil {
			t.Fatal(err)
		}
		if err := apply(t, s, policy, testutil.BuildBatch("cased", schema, [][]any{{int64(1), int32(10), int32(20)}}, nil)); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := cs.QueryRowContext(ctx, `SELECT CONCAT(id, '|', Code, '|', code) FROM landing.cased`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != "1|10|20" {
			t.Fatalf("case-sensitive row = %q, want 1|10|20", got)
		}
	})

	t.Run("bulk loads enforce the table's check constraints", func(t *testing.T) {
		if _, err := ms.DB.ExecContext(ctx, `IF SCHEMA_ID('landing') IS NULL EXEC('CREATE SCHEMA landing');
			CREATE TABLE landing.checked (id bigint NOT NULL PRIMARY KEY, v int NULL CONSTRAINT v_positive CHECK (v > 0))`); err != nil {
			t.Fatal(err)
		}
		schema := rowmodel.Schema{PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{
			{Name: "id", Logical: rowmodel.LogicalInt64}, {Name: "v", Logical: rowmodel.LogicalInt32, Nullable: true},
		}}
		s, policy := open(t, filament.IngestionFullAppend, "checked", schema)
		err := apply(t, s, policy, testutil.BuildBatch("checked", schema, [][]any{{int64(1), int32(5)}, {int64(2), int32(-1)}}, nil))
		if err == nil || !strings.Contains(err.Error(), "v_positive") {
			t.Fatalf("check constraint error = %v", err)
		}
		var n, untrusted int
		if err := ms.DB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM landing.checked), CAST(is_not_trusted AS int) FROM sys.check_constraints WHERE name = 'v_positive'`).Scan(&n, &untrusted); err != nil {
			t.Fatal(err)
		}
		if n != 0 || untrusted != 0 {
			t.Fatalf("after a violating load: %d rows, constraint untrusted %d; want 0 and 0", n, untrusted)
		}
	})

	t.Run("a refused replace schema keeps the table's rows", func(t *testing.T) {
		if _, err := ms.DB.ExecContext(ctx, `IF SCHEMA_ID('landing') IS NULL EXEC('CREATE SCHEMA landing');
			CREATE TABLE landing.kept (id bigint NOT NULL PRIMARY KEY, qty int NULL, total AS (qty * 2));
			INSERT INTO landing.kept (id, qty) VALUES (1, 3)`); err != nil {
			t.Fatal(err)
		}
		schema := rowmodel.Schema{PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{
			{Name: "id", Logical: rowmodel.LogicalInt64},
			{Name: "qty", Logical: rowmodel.LogicalInt32, Nullable: true},
			{Name: "total", Logical: rowmodel.LogicalInt32, Nullable: true},
		}}
		if err := ensure(t, ms.DSN, "kept", schema, filament.IngestionFullReplace); err == nil || !strings.Contains(err.Error(), "computed") {
			t.Fatalf("computed column error = %v", err)
		}
		var n int
		if err := ms.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM landing.kept`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("refused replace left %d rows, want the 1 it had", n)
		}
	})

	t.Run("a temporal table's period columns are refused and the rest load", func(t *testing.T) {
		if _, err := ms.DB.ExecContext(ctx, `IF SCHEMA_ID('landing') IS NULL EXEC('CREATE SCHEMA landing');
			CREATE TABLE landing.temporal (id bigint NOT NULL PRIMARY KEY, v int NULL,
				ValidFrom datetime2 GENERATED ALWAYS AS ROW START HIDDEN NOT NULL,
				ValidTo datetime2 GENERATED ALWAYS AS ROW END HIDDEN NOT NULL,
				PERIOD FOR SYSTEM_TIME (ValidFrom, ValidTo))
			WITH (SYSTEM_VERSIONING = ON (HISTORY_TABLE = landing.temporal_history))`); err != nil {
			t.Fatal(err)
		}
		id := rowmodel.Field{Name: "id", Logical: rowmodel.LogicalInt64}
		v := rowmodel.Field{Name: "v", Logical: rowmodel.LogicalInt32, Nullable: true}
		from := rowmodel.Field{Name: "ValidFrom", Logical: rowmodel.LogicalTimestamp, Nullable: true}
		if err := ensure(t, ms.DSN, "temporal", rowmodel.Schema{PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{id, v, from}}, filament.IngestionFullUpsert); err == nil ||
			!strings.Contains(err.Error(), "generated always") {
			t.Fatalf("period column error = %v", err)
		}
		schema := rowmodel.Schema{PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{id, v}}
		s, policy := open(t, filament.IngestionFullUpsert, "temporal", schema)
		if err := apply(t, s, policy, testutil.BuildBatch("temporal", schema, [][]any{{int64(1), int32(10)}}, nil)); err != nil {
			t.Fatal(err)
		}
		if err := apply(t, s, policy, testutil.BuildBatch("temporal", schema, [][]any{{int64(1), int32(11)}}, nil)); err != nil {
			t.Fatal(err)
		}
		var cur, hist int
		if err := ms.DB.QueryRowContext(ctx, `SELECT (SELECT v FROM landing.temporal WHERE id = 1), (SELECT COUNT(*) FROM landing.temporal_history)`).Scan(&cur, &hist); err != nil {
			t.Fatal(err)
		}
		if cur != 11 || hist != 1 {
			t.Fatalf("temporal table v = %d with %d history rows, want 11 and 1", cur, hist)
		}
	})

	t.Run("resources the sink cannot give a table of their own are refused", func(t *testing.T) {
		kvSchema := sinkKVSchema
		if err := ensure(t, ms.DSN, "#orders", kvSchema, filament.IngestionFullAppend); err == nil || !strings.Contains(err.Error(), "temporary") {
			t.Fatalf("# table name error = %v", err)
		}
		// A keyed write stages every column plus two of its own.
		wide := rowmodel.Schema{PrimaryKey: []string{"c0"}}
		for i := range 1023 {
			wide.Fields = append(wide.Fields, rowmodel.Field{Name: fmt.Sprintf("c%d", i), Logical: rowmodel.LogicalInt32, Nullable: i > 0})
		}
		if err := ensure(t, ms.DSN, "wide", wide, filament.IngestionFullUpsert); err == nil || !strings.Contains(err.Error(), "at most 1022") {
			t.Fatalf("wide keyed schema error = %v", err)
		}
		// The test database ignores case, so orders and Orders are one table.
		s := sink.New()
		run := filament.RunSpec{Run: "sink-test", Sink: filament.Ref{Connector: "sqlserver", Config: map[string]any{"connection_method": "url", "dsn": ms.DSN, "schema": "landing"}}}
		if err := s.Open(ctx, run); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close(ctx) }()
		if err := s.EnsureSchema(ctx, "orders", kvSchema); err != nil {
			t.Fatal(err)
		}
		if err := s.EnsureSchema(ctx, "orders", kvSchema); err != nil {
			t.Fatalf("ensuring one resource twice: %v", err)
		}
		if err := s.EnsureSchema(ctx, "Orders", kvSchema); err == nil || !strings.Contains(err.Error(), "both name") {
			t.Fatalf("shared table error = %v", err)
		}
	})

	t.Run("a run naming one table twice is refused before it empties anything", func(t *testing.T) {
		if _, err := ms.DB.ExecContext(ctx, `IF SCHEMA_ID('landing') IS NULL EXEC('CREATE SCHEMA landing');
			CREATE TABLE landing.twice (k nvarchar(10) NOT NULL PRIMARY KEY, v bigint NULL);
			INSERT INTO landing.twice VALUES (N'a', 1)`); err != nil {
			t.Fatal(err)
		}
		openRun := func(dsn string, resources ...string) error {
			policies := map[string]filament.WritePolicy{}
			for _, r := range resources {
				policies[r] = filament.WritePolicyForIngestion(filament.IngestionFullReplace)
			}
			s := sink.New()
			run := filament.RunSpec{
				Run: "sink-test", Resources: resources, WritePolicies: policies,
				Sink: filament.Ref{Connector: "sqlserver", Config: map[string]any{"connection_method": "url", "dsn": dsn, "schema": "landing"}},
			}
			err := s.Open(ctx, run)
			_ = s.Close(ctx)
			return err
		}
		// The test database ignores case, so twice and TWICE are one table.
		if err := openRun(ms.DSN, "twice", "other", "TWICE"); err == nil || !strings.Contains(err.Error(), "same table") {
			t.Fatalf("shared table error = %v", err)
		}
		if got := kv(t, "twice"); len(got) != 1 {
			t.Fatalf("refused run left %v, want the 1 row it had", got)
		}
		if err := openRun(ms.DSN, "twice", "other"); err != nil {
			t.Fatalf("distinct tables: %v", err)
		}
		// Case-sensitive data with a case-insensitive catalog, as Azure SQL
		// and SQL Server 2019 and later allow: the names still name one table.
		if _, err := ms.DB.ExecContext(ctx, `CREATE DATABASE filament_split COLLATE Latin1_General_100_CS_AS WITH CATALOG_COLLATION = SQL_Latin1_General_CP1_CI_AS`); err != nil {
			t.Fatal(err)
		}
		if err := openRun(testcontainers.MSSQLDSN(ms.Host, ms.Port, "filament_split", nil), "twice", "TWICE"); err == nil || !strings.Contains(err.Error(), "same table") {
			t.Fatalf("split catalog shared table error = %v", err)
		}
	})

	t.Run("a key the encoder cannot keep fails staging instead of landing as null", func(t *testing.T) {
		// A nullable key column, where a NULL key would match nothing and a
		// replay could add it again.
		if _, err := ms.DB.ExecContext(ctx, `IF SCHEMA_ID('landing') IS NULL EXEC('CREATE SCHEMA landing');
			CREATE TABLE landing.nullkey (d date NULL, v bigint NULL);
			CREATE UNIQUE INDEX nullkey_d ON landing.nullkey (d)`); err != nil {
			t.Fatal(err)
		}
		schema := rowmodel.Schema{PrimaryKey: []string{"d"}, Fields: []rowmodel.Field{
			{Name: "d", Logical: rowmodel.LogicalDate}, {Name: "v", Logical: rowmodel.LogicalInt64, Nullable: true},
		}}
		s, policy := open(t, filament.IngestionFullUpsert, "nullkey", schema)
		// -800000 days is before year 1, which date cannot hold.
		if err := apply(t, s, policy, testutil.BuildBatch("nullkey", schema, [][]any{{int32(-800000), int64(1)}}, nil)); err == nil {
			t.Fatal("an unrepresentable key loaded")
		}
		var n int
		if err := ms.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM landing.nullkey`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("an unrepresentable key left %d rows", n)
		}
	})

	t.Run("a keyed write needs a key that matches at most one row", func(t *testing.T) {
		if _, err := ms.DB.ExecContext(ctx, `IF SCHEMA_ID('landing') IS NULL EXEC('CREATE SCHEMA landing');
			CREATE TABLE landing.tenants (tenant_id int NOT NULL, id bigint NOT NULL, v bigint NULL, PRIMARY KEY (tenant_id, id))`); err != nil {
			t.Fatal(err)
		}
		schema := rowmodel.Schema{PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{
			{Name: "id", Logical: rowmodel.LogicalInt64},
			{Name: "v", Logical: rowmodel.LogicalInt64, Nullable: true},
			{Name: "payload", Logical: rowmodel.LogicalString, Nullable: true},
		}}
		// A delete of id 7 would remove id 7 for every tenant.
		if err := ensure(t, ms.DSN, "tenants", schema, filament.IngestionCDCMerge); err == nil || !strings.Contains(err.Error(), "no unique key") {
			t.Fatalf("non-unique fold key error = %v", err)
		}
		// The refusal comes before the table changes.
		var added int
		if err := ms.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sys.columns WHERE object_id = OBJECT_ID('landing.tenants') AND name = 'payload'`).Scan(&added); err != nil {
			t.Fatal(err)
		}
		if added != 0 {
			t.Fatal("a refused keyed write added the payload column")
		}
		// Append matches no rows by key, so it needs no unique key.
		if err := ensure(t, ms.DSN, "tenants", schema, filament.IngestionFullAppend); err != nil {
			t.Fatalf("append: %v", err)
		}
		if _, err := ms.DB.ExecContext(ctx, `CREATE UNIQUE INDEX tenants_id ON landing.tenants (id)`); err != nil {
			t.Fatal(err)
		}
		if err := ensure(t, ms.DSN, "tenants", schema, filament.IngestionCDCMerge); err != nil {
			t.Fatalf("with a unique index on the key: %v", err)
		}
	})

	t.Run("a table at the fixed-width row limit stages its keyed writes", func(t *testing.T) {
		// 4 + 8,000 + 49 fixed bytes plus row overhead fill the 8,060 a row
		// holds. Staged with the same types and the bookkeeping columns, the
		// temp table would not fit.
		if _, err := ms.DB.ExecContext(ctx, `IF SCHEMA_ID('landing') IS NULL EXEC('CREATE SCHEMA landing');
			CREATE TABLE landing.widerow (id int NOT NULL PRIMARY KEY, payload binary(8000) NULL, padding binary(49) NULL)`); err != nil {
			t.Fatal(err)
		}
		schema := rowmodel.Schema{PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{
			{Name: "id", Logical: rowmodel.LogicalInt32},
			{Name: "payload", Logical: rowmodel.LogicalBytes, Nullable: true},
			{Name: "padding", Logical: rowmodel.LogicalBytes, Nullable: true},
		}}
		s, policy := open(t, filament.IngestionFullUpsert, "widerow", schema)
		rows := [][]any{{int32(1), []byte{1, 2}, []byte{3}}, {int32(1), []byte{4, 5}, nil}}
		if err := apply(t, s, policy, testutil.BuildBatch("widerow", schema, rows, nil)); err != nil {
			t.Fatal(err)
		}
		// The value lands padded to the column's width, as a direct load pads it.
		var n, size int
		var head []byte
		if err := ms.DB.QueryRowContext(ctx, `SELECT COUNT(*), MAX(DATALENGTH(payload)), MAX(SUBSTRING(payload, 1, 3)) FROM landing.widerow`).Scan(&n, &size, &head); err != nil {
			t.Fatal(err)
		}
		if n != 1 || size != 8000 || string(head) != string([]byte{4, 5, 0}) {
			t.Fatalf("rows %d, payload size %d, head %v", n, size, head)
		}
	})

	t.Run("existing varchar columns get their own code page", func(t *testing.T) {
		if _, err := ms.DB.ExecContext(ctx, `IF SCHEMA_ID('landing') IS NULL EXEC('CREATE SCHEMA landing');
			CREATE TABLE landing.codepages (k nvarchar(50) COLLATE Latin1_General_100_BIN2 NOT NULL PRIMARY KEY,
			latin varchar(20) COLLATE SQL_Latin1_General_CP1_CI_AS NULL, greek varchar(20) COLLATE Greek_CI_AS NULL, utf varchar(40) COLLATE Latin1_General_100_CI_AS_SC_UTF8 NULL)`); err != nil {
			t.Fatal(err)
		}
		schema := rowmodel.Schema{PrimaryKey: []string{"k"}, Fields: []rowmodel.Field{
			{Name: "k", Logical: rowmodel.LogicalString},
			{Name: "latin", Logical: rowmodel.LogicalString, Nullable: true},
			{Name: "greek", Logical: rowmodel.LogicalString, Nullable: true},
			{Name: "utf", Logical: rowmodel.LogicalString, Nullable: true},
		}}
		read := func() string {
			var got string
			if err := ms.DB.QueryRowContext(ctx, `SELECT STRING_AGG(CONCAT_WS('|', k, CAST(latin AS nvarchar(20)) COLLATE DATABASE_DEFAULT,
				CAST(greek AS nvarchar(20)) COLLATE DATABASE_DEFAULT, CAST(utf AS nvarchar(40)) COLLATE DATABASE_DEFAULT), ';') WITHIN GROUP (ORDER BY k) FROM landing.codepages`).Scan(&got); err != nil {
				t.Fatal(err)
			}
			return got
		}
		// Append bulk loads into the table, upsert into the staged copy of it.
		for _, ingestion := range []filament.IngestionType{filament.IngestionFullAppend, filament.IngestionFullUpsert} {
			s, policy := open(t, ingestion, "codepages", schema)
			k := string(ingestion)
			if err := apply(t, s, policy, testutil.BuildBatch("codepages", schema, [][]any{{k, "héllo€", "αβγ", "日本😀"}}, nil)); err != nil {
				t.Fatalf("%s: %v", ingestion, err)
			}
			err := apply(t, s, policy, testutil.BuildBatch("codepages", schema, [][]any{{k + "2", "日本", nil, nil}}, nil))
			if err == nil || !strings.Contains(err.Error(), "not representable") {
				t.Fatalf("%s: unrepresentable text error = %v", ingestion, err)
			}
		}
		want := string(filament.IngestionFullAppend) + "|héllo€|αβγ|日本😀;" + string(filament.IngestionFullUpsert) + "|héllo€|αβγ|日本😀"
		if got := read(); got != want {
			t.Fatalf("code page rows:\n got %q\nwant %q", got, want)
		}
	})
}

func mapsEqual(a, b map[string]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}
