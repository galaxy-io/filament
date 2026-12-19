package mysql

import (
	"testing"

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
		if got := flavorMySQL.columnTypeFrom(tt.engine, field); got != tt.mysql {
			t.Errorf("mysql sink, %s %s = %q, want %q", tt.engine, tt.native, got, tt.mysql)
		}
		if got := flavorMariaDB.columnTypeFrom(tt.engine, field); got != tt.mariadb {
			t.Errorf("mariadb sink, %s %s = %q, want %q", tt.engine, tt.native, got, tt.mariadb)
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
