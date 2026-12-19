//go:build integration

package mariadb_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/galaxy-io/filament"
	mysqlsink "github.com/galaxy-io/filament/connectors/mysql/sink"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// evolutionModel has a field of every type checked schema evolution compiles.
func evolutionModel() rowmodel.Schema {
	logical := []rowmodel.LogicalType{
		rowmodel.LogicalBool, rowmodel.LogicalInt16, rowmodel.LogicalInt32, rowmodel.LogicalFloat32,
		rowmodel.LogicalFloat64, rowmodel.LogicalDecimal, rowmodel.LogicalString, rowmodel.LogicalBytes,
		rowmodel.LogicalDate, rowmodel.LogicalTime, rowmodel.LogicalTimestamp, rowmodel.LogicalJSON, rowmodel.LogicalUUID,
	}
	model := rowmodel.Schema{Resource: "items", PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{{Name: "id", Logical: rowmodel.LogicalInt64}}}
	for _, l := range logical {
		model.Fields = append(model.Fields, rowmodel.Field{Name: "f_" + string(l), Logical: l, Nullable: true})
	}
	return model
}

// ensure prepares the items table of database in a new sink session.
func ensure(ctx context.Context, t *testing.T, db *testcontainers.MariaDB, database string, model rowmodel.Schema) error {
	t.Helper()
	sink := mysqlsink.NewMariaDB()
	if err := sink.Open(ctx, filament.RunSpec{
		Run: "run", Resources: []string{"items"},
		Sink:          filament.Ref{Config: map[string]any{"dsn": db.RootDSN, "database": database, "schema_evolution": "nullable_add"}},
		WritePolicies: map[string]filament.WritePolicy{"items": {Capability: filament.WriteCapabilities(filament.IngestionFullAppend)[0]}},
	}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sink.Close(ctx) }()
	return sink.EnsureSchema(ctx, "items", model)
}

// MariaDB reports a nullable column's default as the word NULL and keeps JSON as
// text with a check, neither of which is drift.
func TestMariaDBReconcileConverges(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		database := "drift_" + uuid.NewString()[:8]
		model := evolutionModel()
		for range 2 {
			if err := ensure(ctx, t, db, database, model); err != nil {
				t.Fatal(err)
			}
		}
		model.Fields = append(model.Fields, rowmodel.Field{Name: "later", Logical: rowmodel.LogicalJSON, Nullable: true})
		for range 2 {
			if err := ensure(ctx, t, db, database, model); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestMariaDBUnsupportedTableFeatures(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		model := rowmodel.Schema{Resource: "items", PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{
			{Name: "id", Logical: rowmodel.LogicalInt64},
			{Name: "name", Logical: rowmodel.LogicalString, Nullable: true},
			{Name: "doc", Logical: rowmodel.LogicalJSON, Nullable: true},
			{Name: "raw", Logical: rowmodel.LogicalBytes, Nullable: true},
		}}
		for _, change := range []string{
			"MODIFY COLUMN id BIGINT UNSIGNED NOT NULL",
			"ADD COLUMN derived BIGINT GENERATED ALWAYS AS (id+1)",
			"ADD UNIQUE KEY duplicate_key (id)",
			"ADD CONSTRAINT positive CHECK (id > 0)",
			"MODIFY COLUMN name LONGTEXT COLLATE utf8mb4_general_ci",
			"MODIFY COLUMN name LONGTEXT DEFAULT 'NULL'",
			"MODIFY COLUMN name LONGTEXT CHECK (name <> '')",
			"MODIFY COLUMN doc LONGTEXT",
			// Only a longtext column with this check is a JSON column.
			"MODIFY COLUMN raw LONGBLOB CHECK (json_valid(raw))",
		} {
			database := "drift_" + uuid.NewString()[:8]
			if err := ensure(ctx, t, db, database, model); err != nil {
				t.Fatal(err)
			}
			if _, err := db.RootDB.ExecContext(ctx, "ALTER TABLE `"+database+"`.items "+change); err != nil {
				t.Fatalf("%s: %v", change, err)
			}
			if err := ensure(ctx, t, db, database, model); !errors.Is(err, schema.ErrBlocked) {
				t.Errorf("%s: admitted: %v", change, err)
			}
		}
	})
}

// The server prints a check with the quotes of the reading session's settings.
func TestMariaDBReconcileWithOtherQuotes(t *testing.T) {
	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		for name, value := range map[string]string{"sql_mode": "ANSI_QUOTES,STRICT_TRANS_TABLES", "sql_quote_show_create": "0"} {
			t.Run(name, func(t *testing.T) {
				global(ctx, t, db, name, value)
				database := "quotes_" + uuid.NewString()[:8]
				model := evolutionModel()
				for range 2 {
					if err := ensure(ctx, t, db, database, model); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	})
}
