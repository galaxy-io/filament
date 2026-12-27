//go:build integration

package evolution_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/conform/conformtest"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

func TestWidePortableTable(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	for _, policy := range []string{"disabled", "nullable_add"} {
		ctx, s, _, _ := driftSink(t, db, policy, filament.IngestionFullAppend)
		model := rowmodel.Schema{Resource: "items", Fields: []rowmodel.Field{
			{Name: "a", Logical: rowmodel.LogicalString, Length: 16000},
			{Name: "b", Logical: rowmodel.LogicalString, Length: 16000},
			{Name: "c", Logical: rowmodel.LogicalBytes, Length: 40000},
			{Name: "d", Logical: rowmodel.LogicalBytes, Length: 40000},
		}}
		if err := s.EnsureSchema(ctx, "items", model); err != nil {
			t.Fatal(policy, err)
		}
	}
}

func TestRetainedColumnBudget(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	ctx, s, _, table := driftSink(t, db, "disabled", filament.IngestionFullAppend)
	defs := []string{"id bigint PRIMARY KEY"}
	for i := range 16 {
		defs = append(defs, "old"+strconv.Itoa(i)+" varchar(1000) NULL")
	}
	if _, err := db.RootDB.ExecContext(ctx, "CREATE TABLE "+table+" ("+strings.Join(defs, ",")+") ENGINE=InnoDB ROW_FORMAT=DYNAMIC DEFAULT CHARSET=utf8mb4"); err != nil {
		t.Fatal(err)
	}
	model := rowmodel.Schema{Resource: "items", PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "label", Logical: rowmodel.LogicalString, Length: 1000, Nullable: true},
		{Name: "payload", Logical: rowmodel.LogicalBytes, Length: 2000, Nullable: true},
	}}
	if err := s.EnsureSchema(ctx, "items", model); err != nil {
		t.Fatal(err)
	}
	live, err := s.DestinationColumns(ctx, "items")
	if err != nil {
		t.Fatal(err)
	}
	if len(live.Fields) != 19 {
		t.Fatal(live.Fields)
	}
	for _, f := range live.Fields {
		if f.Name == "label" && f.Native != "longtext" || f.Name == "payload" && f.Native != "longblob" {
			t.Fatal(f)
		}
	}
}

func TestInlineRowBudget(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	for _, policy := range []string{"disabled", "nullable_add"} {
		ctx, s, _, _ := driftSink(t, db, policy, filament.IngestionFullAppend)
		model := rowmodel.Schema{Resource: "items"}
		for i := range 50 {
			model.Fields = append(model.Fields, rowmodel.Field{Name: "v" + strconv.Itoa(i), Logical: rowmodel.LogicalBytes, Length: 200})
		}
		if err := s.EnsureSchema(ctx, "items", model); err != nil {
			t.Fatal(policy, err)
		}
		live, err := s.DestinationColumns(ctx, "items")
		if err != nil || len(live.Fields) != 50 || live.Fields[0].Native != "longblob" {
			t.Fatalf("expected off-page storage: %v %v", live, err)
		}
	}
}

func TestEnumBackslash(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	ctx, s, _, table := driftSink(t, db, "disabled", filament.IngestionFullAppend)
	if _, err := db.RootDB.ExecContext(ctx, "CREATE TABLE "+table+` (label enum('A\\b','can''t'))`); err != nil {
		t.Fatal(err)
	}
	live, err := s.DestinationColumns(ctx, "items")
	if err != nil {
		t.Fatal(err)
	}
	labels := live.Extra["label"][0].(conform.Enum).Labels
	if len(labels) != 2 || labels[0] != `A\b` || labels[1] != "can't" {
		t.Fatalf("%q", labels)
	}
}

func TestTimestampUpperBound(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	ctx, s, _, table := driftSink(t, db, "disabled", filament.IngestionFullAppend)
	if _, err := db.RootDB.ExecContext(ctx, "CREATE TABLE "+table+" (stamp timestamp(6) NULL)"); err != nil {
		t.Fatal(err)
	}
	conn, err := db.RootDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "SET time_zone='+00:00'"); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.ExecContext(ctx, "INSERT INTO "+table+" VALUES ('2038-01-19 03:14:07.750000'),('2038-01-19 03:14:07.999999')"); err != nil {
		t.Fatal(err)
	}
	live, err := s.DestinationColumns(ctx, "items")
	if err != nil {
		t.Fatal(err)
	}
	model := rowmodel.Schema{Resource: "items", Fields: []rowmodel.Field{{Name: "stamp", Logical: rowmodel.LogicalTimestampTZ, Nullable: true}}}
	plan, err := conform.Compile(model, conform.Profile{}, s.Spec().Types, conform.WithColumns(live))
	if err != nil {
		t.Fatal(err)
	}
	const end = int64(2147483648) * 1_000_000
	raw := testutil.BuildBatch("items", model, [][]any{{end - 250000}, {end - 1}, {end}}, nil)
	defer raw.Release()
	out, changes, err := plan.Apply(nil, raw.Rows())
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	if out.Column(0).NullN() != 1 || !out.Column(0).IsNull(2) || len(changes) != 1 || changes[0].Rule != conform.RuleTemporalRange || changes[0].Values != 1 {
		t.Fatal(out, changes)
	}
}

func TestDestinationColumns(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	ctx, s, _, table := driftSink(t, db, "disabled", filament.IngestionFullAppend)
	missing, err := s.DestinationColumns(ctx, "items")
	if err != nil || len(missing.Fields) != 0 {
		t.Fatalf("missing table: %+v, %v", missing, err)
	}
	if _, err := db.RootDB.ExecContext(ctx, "CREATE TABLE "+table+" (id bigint PRIMARY KEY, amount decimal(10,2), name varchar(12) NOT NULL, stamp datetime(3))"); err != nil {
		t.Fatal(err)
	}
	live, err := s.DestinationColumns(ctx, "items")
	if err != nil {
		t.Fatal(err)
	}
	if len(live.PrimaryKey) != 1 || live.PrimaryKey[0] != "id" || len(live.Fields) != 4 {
		t.Fatalf("table metadata: %+v", live)
	}
	for _, f := range live.Fields {
		if f.Name == "name" && (f.Nullable || f.Length != 12) {
			t.Fatalf("text bounds: %+v", f)
		}
		if f.Name == "stamp" && f.Resolution != 1000 {
			t.Fatalf("timestamp resolution: %+v", f)
		}
	}
	conformtest.LiveDecimal(t, live, filament.TypeProfileOf(s, s.Spec().Types))
}
