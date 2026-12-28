package mysql

import (
	"fmt"
	"testing"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestColumnTypeFromEngine(t *testing.T) {
	tests := []struct {
		engine, native string
		logical        rowmodel.LogicalType
		mysql, mariadb string
	}{
		{"mysql", "varchar(64)", rowmodel.LogicalString, "varchar(64)", "varchar(64)"},
		{"mysql", "geomcollection", rowmodel.LogicalString, "geomcollection", "geometrycollection"},
		{"mysql", "vector(3)", rowmodel.LogicalString, "vector(3)", "longblob"},
		{"mariadb", "int(11)", rowmodel.LogicalInt32, "int(11)", "int(11)"},
		{"mariadb", "json", rowmodel.LogicalJSON, "json", "json"},
		{"mariadb", "uuid", rowmodel.LogicalUUID, "char(36)", "uuid"},
		{"mariadb", "inet4", rowmodel.LogicalString, "varchar(15)", "inet4"},
		{"mariadb", "inet6", rowmodel.LogicalString, "varchar(45)", "inet6"},
		{"mariadb", "vector(3)", rowmodel.LogicalBytes, "longblob", "vector(3)"},
		{"mariadb", "xmltype", rowmodel.LogicalString, "longtext", "xmltype"},
		{"postgres", "character varying(20)", rowmodel.LogicalString, "longtext", "longtext"},
	}
	for _, tt := range tests {
		field := rowmodel.Field{Native: tt.native, Logical: tt.logical}
		if got, _ := flavorMySQL.columnTypeFrom(tt.engine, field); got != tt.mysql {
			t.Errorf("mysql sink, %s %s = %q, want %q", tt.engine, tt.native, got, tt.mysql)
		}
		if got, _ := flavorMariaDB.columnTypeFrom(tt.engine, field); got != tt.mariadb {
			t.Errorf("mariadb sink, %s %s = %q, want %q", tt.engine, tt.native, got, tt.mariadb)
		}
	}
}

// A declaration stays as written when another field uses up the row budget, even
// if it reads the same as the portable type. A portable field gives way.
func TestDeclaredTypeEqualToThePortableOne(t *testing.T) {
	label := rowmodel.Field{Name: "label", Logical: rowmodel.LogicalString, Native: "varchar(20)", Length: 20, Nullable: true}
	portable := label
	portable.Name, portable.Native = "portable", ""
	for _, tc := range []struct {
		fl     flavor
		engine string
		want   string
	}{
		{flavorMySQL, "mysql", "varchar(20)"},
		{flavorMySQL, "mariadb", "varchar(20)"},
		{flavorMariaDB, "mariadb", "varchar(20)"},
		{flavorMariaDB, "mysql", "varchar(20)"},
		{flavorMySQL, "postgres", "varchar(20)"},
	} {
		model := rowmodel.Schema{Engine: tc.engine, PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{
			{Name: "id", Logical: rowmodel.LogicalInt32, Native: "int(11)"}, label, portable,
		}}
		types := rowLayout{16384, "Dynamic"}.columnTypes(tc.fl, model, true)
		// Another engine's declarations are not taken, so nothing uses up the budget.
		wantPortable, wantAdded := "longtext", "`label` varchar(20)"
		if tc.engine == "postgres" {
			wantPortable, wantAdded = "varchar(20)", "`label` longtext"
		}
		if types[1] != tc.want || types[2] != wantPortable {
			t.Errorf("%s sink from %s: types %q, want %s and %s", tc.fl.name(), tc.engine, types, tc.want, wantPortable)
		}
		if got := legacyAddition(tc.fl, model, label, columnDefinition(label, types[1])); got != wantAdded {
			t.Errorf("%s sink from %s: added as %q, want %q", tc.fl.name(), tc.engine, got, wantAdded)
		}
	}
}

// MariaDB declares up to 38 fraction digits and MySQL up to 30.
func TestDecimalScaleOfEachServer(t *testing.T) {
	for _, tc := range []struct{ native, mysql string }{
		{"decimal(38,35)", "decimal(33,30)"},
		{"decimal(65,38)", "decimal(57,30)"},
		{"decimal(20,4)", "decimal(20,4)"},
	} {
		var p, s int
		if _, err := fmt.Sscanf(tc.native, "decimal(%d,%d)", &p, &s); err != nil {
			t.Fatal(err)
		}
		model := rowmodel.Schema{Resource: "t", Engine: "mariadb", Fields: []rowmodel.Field{{Name: "d", Logical: rowmodel.LogicalDecimal, Precision: p, Scale: s, Native: tc.native, Nullable: true}}}
		for fl, want := range map[flavor]string{flavorMySQL: tc.mysql, flavorMariaDB: tc.native} {
			plan, err := conform.Compile(model, conform.Profile{}, fl.typeProfile())
			if err != nil {
				t.Fatal(err)
			}
			landed := plan.Schema()
			landed.Engine = "mariadb"
			if got, _ := fl.columnTypeFrom("mariadb", landed.Fields[0]); got != want {
				t.Errorf("%s sink: %s lands as %s, want %s", fl.name(), tc.native, got, want)
			}
		}
		// Checked evolution draws the same line.
		for fl, blocks := range map[flavor]bool{flavorMySQL: s > 30, flavorMariaDB: false} {
			if _, err := physicalSchema(fl, "t", model, rowLayout{}.columnTypes(fl, model, false)); (err != nil) != blocks {
				t.Errorf("%s checked %s: %v", fl.name(), tc.native, err)
			}
		}
	}
}

func TestMariaDBSinkSpec(t *testing.T) {
	sink := NewMariaDB()
	if spec := sink.Spec(); spec.Name != "mariadb" || sink.Name() != "mariadb" || spec.DisplayName != "MariaDB" {
		t.Fatalf("spec %s %s, sink %s", spec.Name, spec.DisplayName, sink.Name())
	}
	if spec := New().Spec(); spec.Name != "mysql" || spec.DisplayName != "MySQL" || spec.Version != "2" {
		t.Fatalf("mysql spec changed: %s %s %s", spec.Name, spec.DisplayName, spec.Version)
	}
}
