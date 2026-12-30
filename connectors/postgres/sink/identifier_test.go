package postgres

import (
	"context"
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/rowmodel"
)

// PostgreSQL truncates identifiers to 63 bytes, so a longer resource or
// column name in legacy mode would silently land in another resource's
// table. EnsureSchema must reject it before any DDL, the way the
// schema-evolution path already does through physicalSchema.
func TestEnsureSchemaRejectsOverlongIdentifiersInLegacyMode(t *testing.T) {
	long := strings.Repeat("a", 63) + "x" // 64 bytes, truncates to 63 a's
	id := rowmodel.Field{Name: "id", Logical: rowmodel.LogicalInt64}
	tests := []struct {
		name     string
		resource string
		schema   rowmodel.Schema
	}{
		{"resource", long, rowmodel.Schema{Fields: []rowmodel.Field{id}}},
		{"column", "items", rowmodel.Schema{Fields: []rowmodel.Field{{Name: long, Logical: rowmodel.LogicalInt64}}}},
		{"primary key", "items", rowmodel.Schema{Fields: []rowmodel.Field{id}, PrimaryKey: []string{long}}},
		// The limit is bytes, not runes: 32 two-byte runes are 64 bytes.
		{"multibyte column", "items", rowmodel.Schema{Fields: []rowmodel.Field{{Name: strings.Repeat("é", 32), Logical: rowmodel.LogicalInt64}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := New().EnsureSchema(context.Background(), tt.resource, tt.schema)
			if err == nil || !strings.Contains(err.Error(), "63-byte") {
				t.Fatalf("EnsureSchema() = %v, want a 63-byte identifier rejection", err)
			}
		})
	}

	// Names at exactly 63 bytes pass validation; the next failure is the
	// unopened pool, which proves no identifier error fired.
	atLimit := strings.Repeat("a", 63)
	err := New().EnsureSchema(context.Background(), atLimit, rowmodel.Schema{
		Fields:     []rowmodel.Field{{Name: atLimit, Logical: rowmodel.LogicalInt64}},
		PrimaryKey: []string{atLimit},
	})
	if err == nil || !strings.Contains(err.Error(), "before open") {
		t.Fatalf("EnsureSchema() at the 63-byte limit = %v, want the before-open error", err)
	}
}

func TestValidateRejectsOverlongSchemaName(t *testing.T) {
	cfg := filament.NewConfig(map[string]any{"schema": strings.Repeat("a", 64)})
	err := New().Validate(cfg)
	if err == nil || !strings.Contains(err.Error(), "63-byte") {
		t.Fatalf("Validate() = %v, want a 63-byte identifier rejection", err)
	}
}
