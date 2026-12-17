package postgres

import (
	"encoding/binary"
	"slices"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/connectors/internal/dbconfig"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestColumnType(t *testing.T) {
	tests := []struct {
		name  string
		field rowmodel.Field
		same  bool
		want  string
	}{
		{"string", rowmodel.Field{Logical: rowmodel.LogicalString, Native: "varchar(20)"}, false, "text"},
		{"same engine keeps native", rowmodel.Field{Logical: rowmodel.LogicalString, Native: "varchar(20)"}, true, "varchar(20)"},
		{"json", rowmodel.Field{Logical: rowmodel.LogicalJSON, Native: "json"}, false, "jsonb"},
		{"bounded decimal", rowmodel.Field{Logical: rowmodel.LogicalDecimal, Precision: 12, Scale: 2}, false, "numeric(12,2)"},
		{"unbounded decimal", rowmodel.Field{Logical: rowmodel.LogicalDecimal}, false, "numeric"},
		{"unknown", rowmodel.Field{}, false, "text"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := columnType(tt.field, tt.same); got != tt.want {
				t.Fatalf("columnType() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestStatements(t *testing.T) {
	spec := New().Spec()
	if !spec.Capabilities.EncodedIntegrity {
		t.Fatal("postgres sink does not advertise encoded integrity")
	}
	found := false
	for _, capability := range spec.Capabilities.WritePolicies {
		if capability.Mode == filament.WriteMerge {
			found = true
		}
	}
	if !found {
		t.Fatal("postgres sink does not advertise CDC merge")
	}
	tbl := &table{
		qualified: `"public"."users"`,
		idents:    []string{`"tenant_id"`, `"id"`, `"name"`},
		types:     []string{"bigint", "uuid", "text"},
		keyIdx:    []int{0, 1},
		temp:      `"_filament_users"`,
		mergeTemp: `"_filament_users_merge"`,
	}
	got := upsertSQL(tbl)
	want := `INSERT INTO "public"."users" ("tenant_id", "id", "name") SELECT DISTINCT ON ("tenant_id", "id") "tenant_id", "id", "name" FROM "_filament_users" ORDER BY "tenant_id", "id", _ord DESC ON CONFLICT ("tenant_id", "id") DO UPDATE SET "name" = excluded."name"`
	if got != want {
		t.Fatalf("upsert\n got %s\nwant %s", got, want)
	}
	merge := mergeSQL(tbl)
	// The delete is its own statement ahead of the upsert, so the upsert sees it.
	wantMerge := `DELETE FROM "public"."users" AS t USING (SELECT DISTINCT ON ("tenant_id", "id") "tenant_id", "id", _op FROM "_filament_users_merge" ORDER BY "tenant_id", "id", _ord DESC) AS s ` +
		`WHERE t."tenant_id" = s."tenant_id" AND t."id" = s."id" AND s._op = 2; ` +
		`INSERT INTO "public"."users" ("tenant_id", "id", "name") SELECT "tenant_id", "id", "name" FROM (SELECT DISTINCT ON ("tenant_id", "id") "tenant_id", "id", "name", _op FROM "_filament_users_merge" ORDER BY "tenant_id", "id", _ord DESC) AS s ` +
		`WHERE s._op <> 2 ON CONFLICT ("tenant_id", "id") DO UPDATE SET "name" = excluded."name"`
	if merge != wantMerge {
		t.Fatalf("merge\n got %s\nwant %s", merge, wantMerge)
	}
	if mt := mergeTempSQL(tbl.mergeTemp, tbl.idents, tbl.types); !strings.HasSuffix(mt, `"name" text, _ord integer, _op smallint); TRUNCATE "_filament_users_merge"`) {
		t.Fatalf("merge temp SQL = %s", mt)
	}
	keysOnly := &table{qualified: tbl.qualified, idents: tbl.idents[:2], types: tbl.types[:2], keyIdx: []int{0, 1}, mergeTemp: tbl.mergeTemp}
	if got := mergeSQL(keysOnly); !strings.HasSuffix(got, "DO NOTHING") {
		t.Fatalf("keys-only merge = %s", got)
	}
	tmp := tempTableSQL(tbl.temp, tbl.idents, tbl.types, true)
	if !strings.HasSuffix(tmp, `"name" text, _ord integer); TRUNCATE "_filament_users"`) {
		t.Fatalf("temp SQL = %s", tmp)
	}
}

// numericWire builds the wire form the tests compare against.
func numericWire(sign uint16, weight int16, dscale uint16, digits ...uint16) []byte {
	b := binary.BigEndian.AppendUint16(nil, uint16(len(digits)))
	b = binary.BigEndian.AppendUint16(b, uint16(weight))
	b = binary.BigEndian.AppendUint16(b, sign)
	b = binary.BigEndian.AppendUint16(b, dscale)
	for _, d := range digits {
		b = binary.BigEndian.AppendUint16(b, d)
	}
	return b
}

func TestNumericWire(t *testing.T) {
	cases := []struct {
		v     decimal128.Num
		scale int
		want  []byte
	}{
		{decimal128.FromI64(150), 2, numericWire(numericPos, 0, 2, 1, 5000)},                     // 1.50
		{decimal128.FromI64(-5), 2, numericWire(numericNeg, -1, 2, 500)},                         // -0.05
		{decimal128.FromI64(0), 2, numericWire(numericPos, 0, 2)},                                // 0.00
		{decimal128.FromI64(123456000), 3, numericWire(numericPos, 1, 3, 12, 3456)},              // 123456.000
		{decimal128.FromI64(100000000), 0, numericWire(numericPos, 2, 0, 1)},                     // 100000000
		{decimal128.FromI64(12345678), 4, numericWire(numericPos, 0, 4, 1234, 5678)},             // 1234.5678
		{decimal128.FromI64(1), 4, numericWire(numericPos, -1, 4, 1)},                            // 0.0001
		{decimal128.FromI64(1234), -2, numericWire(numericPos, 1, 0, 12, 3400)},                  // 1234 at scale -2 is 123400 at scale 0
		{decimal128.FromI64(-1234), -2, numericWire(numericNeg, 1, 0, 12, 3400)},                 // -1234 at scale -2
		{decimal128.FromI64(0), -2, numericWire(numericPos, 0, 0)},                               // 0 at scale -2
		{decimal128.FromI64(5), -3, numericWire(numericPos, 0, 0, 5000)},                         // 5 at scale -3 is one group
		{decimal128.FromI64(1), -1, numericWire(numericPos, 0, 0, 10)},                           // 1 at scale -1
		{decimal128.FromI64(1234), -4, numericWire(numericPos, 1, 0, 1234)},                      // 1234 at scale -4
		{decimal128.FromI64(1), -1000, numericWire(numericPos, 250, 0, 1)},                       // 10^1000, the scale floor
		{decimal128.FromI64(0), -1000, numericWire(numericPos, 0, 0)},                            // 0 at the scale floor
		{decimal128.FromI64(123456789), -1, numericWire(numericPos, 2, 0, 12, 3456, 7890)},       // 123456789 at scale -1 spans three groups
		{decimal128.New(0, 1<<63), 0, numericWire(numericPos, 4, 0, 922, 3372, 368, 5477, 5808)}, // 2^63
	}
	for _, c := range cases {
		got := appendDecimal(nil, c.v, c.scale)
		if string(got) != string(c.want) {
			t.Errorf("%s scale %d: got %x want %x", c.v.ToString(int32(c.scale)), c.scale, got, c.want)
		}
	}
	texts := map[string][]byte{
		"1.50":                           numericWire(numericPos, 0, 2, 1, 5000),
		"-0.05":                          numericWire(numericNeg, -1, 2, 500),
		"0":                              numericWire(numericPos, 0, 0),
		"NaN":                            numericWire(numericNaN, 0, 0),
		"-Infinity":                      numericWire(numericNInf, 0, 0),
		"12345678901234567890.123456789": numericWire(numericPos, 4, 9, 1234, 5678, 9012, 3456, 7890, 1234, 5678, 9000),
		"0.00001":                        numericWire(numericPos, -2, 5, 1000),
		"00042.10":                       numericWire(numericPos, 0, 2, 42, 1000),
		"123456789012345678901234567890123456789012345678901234567890.5": numericWire(numericPos, 14, 1,
			1234, 5678, 9012, 3456, 7890, 1234, 5678, 9012, 3456, 7890, 1234, 5678, 9012, 3456, 7890, 5000),
	}
	for text, want := range texts {
		got, err := appendNumericText(nil, text)
		if err != nil {
			t.Errorf("%s: %v", text, err)
			continue
		}
		if string(got) != string(want) {
			t.Errorf("%s: got %x want %x", text, got, want)
		}
	}
}

// TestFoldCastsStagedColumnsToDestinationTypes covers the cast wiring in
// both folds: the upsert fold casts in its SELECT list, and the merge fold
// casts in both arms, so an enum primary key deletes through the folded
// path and a delete whose key is built-in emits no cast.
func TestFoldCastsStagedColumnsToDestinationTypes(t *testing.T) {
	enum := &table{
		qualified: `"public"."t_enum"`,
		idents:    []string{`"id"`, `"m"`},
		types:     []string{"integer", "text"},
		castTo:    []string{"", `"public"."mood"`},
		keyIdx:    []int{0},
		temp:      `"_filament_t_enum"`,
		mergeTemp: `"_filament_t_enum_merge"`,
	}
	got := upsertSQL(enum)
	want := `INSERT INTO "public"."t_enum" ("id", "m") SELECT DISTINCT ON ("id") "id", CAST("m" AS "public"."mood") FROM "_filament_t_enum" ORDER BY "id", _ord DESC ON CONFLICT ("id") DO UPDATE SET "m" = excluded."m"`
	if got != want {
		t.Fatalf("upsert enum\n got %s\nwant %s", got, want)
	}
	merge := mergeSQL(enum)
	// The non-key cast runs in the outer INSERT SELECT, after the _op
	// filter removes delete rows: a delete carries NULL for m, and the
	// inner select must not cast it.
	wantMerge := `DELETE FROM "public"."t_enum" AS t USING (SELECT DISTINCT ON ("id") "id", _op FROM "_filament_t_enum_merge" ORDER BY "id", _ord DESC) AS s ` +
		`WHERE t."id" = s."id" AND s._op = 2; ` +
		`INSERT INTO "public"."t_enum" ("id", "m") SELECT "id", CAST("m" AS "public"."mood") FROM (SELECT DISTINCT ON ("id") "id", "m", _op FROM "_filament_t_enum_merge" ORDER BY "id", _ord DESC) AS s ` +
		`WHERE s._op <> 2 ON CONFLICT ("id") DO UPDATE SET "m" = excluded."m"`
	if merge != wantMerge {
		t.Fatalf("merge enum\n got %s\nwant %s", merge, wantMerge)
	}

	domain := &table{
		qualified: `"public"."t_dom"`,
		idents:    []string{`"id"`, `"c_pos"`},
		types:     []string{"integer", "text"},
		castTo:    []string{"", `"public"."pos_int"`},
		keyIdx:    []int{0},
		temp:      `"_filament_t_dom"`,
		mergeTemp: `"_filament_t_dom_merge"`,
	}
	got = upsertSQL(domain)
	want = `INSERT INTO "public"."t_dom" ("id", "c_pos") SELECT DISTINCT ON ("id") "id", CAST("c_pos" AS "public"."pos_int") FROM "_filament_t_dom" ORDER BY "id", _ord DESC ON CONFLICT ("id") DO UPDATE SET "c_pos" = excluded."c_pos"`
	if got != want {
		t.Fatalf("upsert domain\n got %s\nwant %s", got, want)
	}
	// Same placement for a domain non-key column: the cast sits outside
	// the DISTINCT ON subquery, behind the delete filter, so a delete
	// with a NULL c_pos never casts it into the NOT NULL domain.
	merge = mergeSQL(domain)
	wantMerge = `DELETE FROM "public"."t_dom" AS t USING (SELECT DISTINCT ON ("id") "id", _op FROM "_filament_t_dom_merge" ORDER BY "id", _ord DESC) AS s ` +
		`WHERE t."id" = s."id" AND s._op = 2; ` +
		`INSERT INTO "public"."t_dom" ("id", "c_pos") SELECT "id", CAST("c_pos" AS "public"."pos_int") FROM (SELECT DISTINCT ON ("id") "id", "c_pos", _op FROM "_filament_t_dom_merge" ORDER BY "id", _ord DESC) AS s ` +
		`WHERE s._op <> 2 ON CONFLICT ("id") DO UPDATE SET "c_pos" = excluded."c_pos"`
	if merge != wantMerge {
		t.Fatalf("merge domain\n got %s\nwant %s", merge, wantMerge)
	}

	enumKey := &table{
		qualified: `"public"."t_enum_pk"`,
		idents:    []string{`"m"`, `"v"`},
		types:     []string{"text", "integer"},
		castTo:    []string{`"public"."mood"`, ""},
		keyIdx:    []int{0},
		temp:      `"_filament_t_enum_pk"`,
		mergeTemp: `"_filament_t_enum_pk_merge"`,
	}
	got = upsertSQL(enumKey)
	want = `INSERT INTO "public"."t_enum_pk" ("m", "v") SELECT DISTINCT ON ("m") CAST("m" AS "public"."mood"), "v" FROM "_filament_t_enum_pk" ORDER BY "m", _ord DESC ON CONFLICT ("m") DO UPDATE SET "v" = excluded."v"`
	if got != want {
		t.Fatalf("upsert enum key\n got %s\nwant %s", got, want)
	}
	// The folded delete casts the staged key to the enum type, so the
	// match compares enum to enum instead of failing across types. The
	// key cast stays in the inner select for dedup and matching.
	merge = mergeSQL(enumKey)
	wantMerge = `DELETE FROM "public"."t_enum_pk" AS t USING (SELECT DISTINCT ON ("m") CAST("m" AS "public"."mood"), _op FROM "_filament_t_enum_pk_merge" ORDER BY "m", _ord DESC) AS s ` +
		`WHERE t."m" = s."m" AND s._op = 2; ` +
		`INSERT INTO "public"."t_enum_pk" ("m", "v") SELECT "m", "v" FROM (SELECT DISTINCT ON ("m") CAST("m" AS "public"."mood"), "v", _op FROM "_filament_t_enum_pk_merge" ORDER BY "m", _ord DESC) AS s ` +
		`WHERE s._op <> 2 ON CONFLICT ("m") DO UPDATE SET "v" = excluded."v"`
	if merge != wantMerge {
		t.Fatalf("merge enum key\n got %s\nwant %s", merge, wantMerge)
	}
}

// TestBinaryStringQualifiedUserType covers the destinationTypes minor: a
// user-defined type that shares a built-in name arrives schema-qualified
// from destinationTypes, so it must not pick the built-in binary renderer.
// The unqualified built-in spelling still does.
func TestBinaryStringQualifiedUserType(t *testing.T) {
	if binaryString("jsonb") == nil {
		t.Fatal("built-in jsonb lost its binary renderer")
	}
	for _, typ := range []string{`"app"."jsonb"`, `"app"."uuid"`, `"app"."numeric"`, `"app"."text"`} {
		if binaryString(typ) != nil {
			t.Fatalf("%s must not pick a built-in binary renderer", typ)
		}
	}
}

func TestCastFor(t *testing.T) {
	tests := []struct {
		staged, dest string
		builtin      bool
		assignable   bool
		want         string
	}{
		{"text", "mood", false, false, "mood"},
		{"text", "pos_int", false, false, "pos_int"},
		{"integer", "pos_int", false, true, ""},
		{"text", "short_text", false, true, ""},
		{"text", "mood[]", false, false, "mood[]"},
		{"text", `"public"."mood"`, false, false, `"public"."mood"`},
		{"text", "text", true, false, ""},
		{"text", "character varying(10)", true, false, ""},
		{"timestamptz", "timestamp with time zone", true, false, ""},
		{"integer", "integer", true, false, ""},
		{"text", "", false, false, ""},
	}
	for _, tt := range tests {
		if got := castFor(tt.staged, tt.dest, tt.builtin, tt.assignable); got != tt.want {
			t.Errorf("castFor(%q, %q, %v, %v) = %q, want %q", tt.staged, tt.dest, tt.builtin, tt.assignable, got, tt.want)
		}
	}
}

func TestAssignmentCheck(t *testing.T) {
	// OIDs are stand-ins: text 25, text[] 1009, mood 16384, mood[] 16385,
	// varchar 1043. Only the choice of which OID is checked matters.
	tests := []struct {
		staged           string
		baseOID, elemOID uint32
		wantType         string
		wantOID          uint32
	}{
		// A scalar staged value against a domain over text[] must check
		// the array type itself: the element (text) would look
		// assignment-compatible while the merge still fails with 42804.
		{"text", 1009, 25, "text", 1009},
		// An array staged value checks the element type, as before.
		{"text[]", 1009, 25, "text", 25},
		{"text[]", 16385, 16384, "text", 16384},
		// Scalar against a scalar destination checks the base type.
		{"text", 1043, 1043, "text", 1043},
		{"text", 16384, 16384, "text", 16384},
	}
	for _, tt := range tests {
		if gotType, gotOID := assignmentCheck(tt.staged, tt.baseOID, tt.elemOID); gotType != tt.wantType || gotOID != tt.wantOID {
			t.Errorf("assignmentCheck(%q, %d, %d) = (%q, %d), want (%q, %d)", tt.staged, tt.baseOID, tt.elemOID, gotType, gotOID, tt.wantType, tt.wantOID)
		}
	}
}

func TestQualifyCastTarget(t *testing.T) {
	tests := []struct {
		schema, formatted, want string
	}{
		{"public", "mood", `"public"."mood"`},
		{"public", "mood[]", `"public"."mood"[]`},
		{"public", "pos_int", `"public"."pos_int"`},
		// format_type qualifies only when the type is not visible on the
		// current search_path, so the schema from pg_type wins.
		{"drift_abc123", `"drift_abc123"."mood"`, `"drift_abc123"."mood"`},
		{"drift_abc123", "mood", `"drift_abc123"."mood"`},
		{"drift_abc123", "mood[]", `"drift_abc123"."mood"[]`},
		// A temp table with the same name as a destination type must not
		// win the unqualified lookup.
		{"public", "_filament_users", `"public"."_filament_users"`},
		{"public", "geometry(Point,4326)", `"public"."geometry"(Point,4326)`},
		// A quoted name may contain dots or parentheses: the scan only
		// splits on dots and parens outside quotes.
		{"public", `"order.status"`, `"public"."order.status"`},
		{"public", `"public"."order.status"`, `"public"."order.status"`},
		{"public", `"weird(name)"`, `"public"."weird(name)"`},
		{"public", `"order.status"[]`, `"public"."order.status"[]`},
	}
	for _, tt := range tests {
		if got := qualifyCastTarget(tt.schema, tt.formatted); got != tt.want {
			t.Errorf("qualifyCastTarget(%q, %q) = %q, want %q", tt.schema, tt.formatted, got, tt.want)
		}
	}
}

type collect struct{ chunks []*arrowbatch.Batch }

func (c *collect) Chunk(ch *arrowbatch.Batch) error { c.chunks = append(c.chunks, ch); return nil }
func (c *collect) Drained(rowmodel.Meta, int) error { return nil }

func TestCopierPicksFormat(t *testing.T) {
	rs := rowmodel.Schema{Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "tags", Logical: rowmodel.LogicalArray, Native: "text[]"},
	}}
	schema := arrowbatch.Schema(rs)
	c := newCopier(schema, []int{0, 1}, []string{"bigint", "text[]"})
	if c.binary {
		t.Fatal("array column must force text COPY")
	}
	c = newCopier(schema, []int{0}, []string{"bigint"})
	if !c.binary {
		t.Fatal("bigint column has a binary form")
	}
	// A direct COPY renders for the destination types: a domain or enum
	// destination has no binary send form for the staged text, so the
	// whole table rides the text format instead of failing the COPY.
	for _, typ := range []string{"pos_int", "mood", "mood[]", "tags"} {
		if c := newCopier(schema, []int{0, 1}, []string{"bigint", typ}); c.binary {
			t.Fatalf("%s destination must force text COPY", typ)
		}
	}
	if c := newCopier(schema, []int{0, 1}, []string{"bigint", "text"}); !c.binary {
		t.Fatal("text destination keeps binary COPY")
	}
	col := &collect{}
	b := arrowbatch.NewBuilder(schema, nil, arrowbatch.Options{MaxRows: 4}, col)
	b.Int64(1)
	b.String("{a,b}")
	if err := b.EndRow(rowmodel.Meta{}); err != nil {
		t.Fatal(err)
	}
	b.Int64(2)
	b.Null()
	if err := b.EndRow(rowmodel.Meta{}); err != nil {
		t.Fatal(err)
	}
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	defer col.chunks[0].Release()
	rows := col.chunks[0].Rows()
	text, textCRC := newCopier(schema, []int{0, 1}, []string{"bigint", "text[]"}).encode(rows, 0, 2, false, nil)
	if string(text) != "1\t{a,b}\n2\t\\N\n" {
		t.Fatalf("text payload = %q", text)
	}
	if err := verifyCopyChecksum(text, textCRC); err != nil {
		t.Fatalf("text checksum: %v", err)
	}
	bin, binCRC := newCopier(schema, []int{0}, []string{"bigint"}).encode(rows, 1, 2, false, nil)
	want := append(append([]byte{}, copyHeader...), 0, 1, 0, 0, 0, 8, 0, 0, 0, 0, 0, 0, 0, 2, 0xff, 0xff)
	if string(bin) != string(want) {
		t.Fatalf("binary payload = %x want %x", bin, want)
	}
	bin[len(bin)-3] ^= 1
	if err := verifyCopyChecksum(bin, binCRC); err == nil {
		t.Fatal("checksum accepted mutated binary COPY payload")
	}
}

func TestCopierRejectsUnpreparedBatchSchema(t *testing.T) {
	schema := arrowbatch.Schema(rowmodel.Schema{Fields: []rowmodel.Field{{Name: "value", Logical: rowmodel.LogicalString}, {Name: "payload_field", Logical: rowmodel.LogicalString}}})
	builder := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer builder.Release()
	rows := builder.NewRecordBatch()
	defer rows.Release()
	for _, tbl := range []*table{
		{idents: []string{`"value"`}, types: []string{"text"}},
		{idents: []string{`"payload_field"`, `"value"`}, types: []string{"text", "text"}},
	} {
		if _, err := tbl.copierFor(rows, false); err == nil {
			t.Fatal("unprepared COPY layout accepted")
		}
	}
}

func TestReverseTunnelHostAddsTheMethod(t *testing.T) {
	methods := func(connector *Sink) []string {
		var values []string
		for _, field := range connector.Spec().Config.Fields {
			if field.Name != dbconfig.TunnelField {
				continue
			}
			for _, option := range field.Fields[0].Enum {
				values = append(values, option.Value)
			}
		}
		return values
	}
	connector := New()
	if got := methods(connector); slices.Contains(got, dbconfig.TunnelReverse) || !slices.Contains(got, dbconfig.TunnelSSH) {
		t.Fatalf("methods without a host = %v", got)
	}
	connector.UseReverseTunnelHost("tunnel.internal")
	if got := methods(connector); !slices.Contains(got, dbconfig.TunnelReverse) {
		t.Fatalf("methods with a host = %v", got)
	}
}
