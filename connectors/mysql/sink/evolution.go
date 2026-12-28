package mysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/connectors/internal/dbprofile"
	"github.com/galaxy-io/filament/connectors/mysql/internal/mariadb"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
)

var _ filament.SchemaPolicySink = (*Sink)(nil)

// SchemaPolicy exposes the configured reconciliation rules.
func (t *Sink) SchemaPolicy() schema.Policy { return t.evolution }

func schemaPolicy(value string) (schema.Policy, error) {
	if value == "" || value == "disabled" {
		return "", nil
	}
	p := schema.Policy(value)
	return p, p.Validate()
}

// PreviewModels reads canonical physical models without locking or changing the table.
// Reconciliation repeats inspection under protection before applying a plan.
func (t *Sink) PreviewModels(ctx context.Context, dest string, landed rowmodel.Schema, exists bool) (rowmodel.Schema, rowmodel.Schema, error) {
	layout, err := t.rowLayout(ctx, dest, landed)
	if err != nil {
		return rowmodel.Schema{}, rowmodel.Schema{}, err
	}
	want, err := physicalSchema(t.flavor, dest, landed, layout.columnTypes(t.flavor, landed, false))
	if err != nil || !exists {
		return rowmodel.Schema{}, want, err
	}
	got, err := inspectSchema(ctx, t.db, t.flavor, t.database, dest)
	return got, want, err
}

func blocked(resource, reason string) error {
	return &schema.BlockError{Resource: resource, Reasons: []string{reason}}
}

func validIdentifier(value string) bool {
	return value != "" && utf8.ValidString(value) && utf8.RuneCountInString(value) <= 64 && !strings.ContainsRune(value, 0)
}

// Checked mode uses compiler-owned SQL types, never arbitrary native DDL.
func physicalSchema(fl flavor, resource string, model rowmodel.Schema, types []string) (rowmodel.Schema, error) {
	if err := schema.Validate(model); err != nil {
		return rowmodel.Schema{}, blocked(resource, err.Error())
	}
	if !validIdentifier(resource) || len(model.Fields) == 0 {
		return rowmodel.Schema{}, blocked(resource, "complete schema and valid table name required")
	}
	engine := fl.name()
	out := rowmodel.Schema{Resource: resource, Engine: engine, PrimaryKey: slices.Clone(model.PrimaryKey)}
	for i, f := range model.Fields {
		typ := types[i]
		logical := physicalLogical(typ)
		if !validIdentifier(f.Name) || logical == rowmodel.LogicalUnknown || (logical != f.Logical && f.Logical != rowmodel.LogicalTimestampTZ) {
			return out, blocked(resource, fmt.Sprintf("unsupported field %q of type %q", f.Name, f.Logical))
		}
		if f.Logical == rowmodel.LogicalDecimal && (f.Precision < 0 || f.Precision > 65 || f.Scale < 0 || f.Scale > fl.maxDecimalScale() || f.Precision == 0 && f.Scale != 0 || f.Precision > 0 && f.Scale > f.Precision) {
			return out, blocked(resource, "unsupported decimal precision or scale")
		}
		if model.Engine == engine && f.Native != "" && normalizeType(f.Native) != typ {
			return out, blocked(resource, fmt.Sprintf("unsupported native type %q for %q", f.Native, f.Name))
		}
		out.Fields = append(out.Fields, rowmodel.Field{Name: f.Name, Logical: logical, Native: typ, Nullable: f.Nullable && !slices.Contains(out.PrimaryKey, f.Name)})
	}
	return out, nil
}

func normalizeType(typ string) string {
	typ = strings.ToLower(strings.TrimSpace(typ))
	// Integer display widths do not affect storage. tinyint(1) retains bool meaning.
	for _, base := range []string{"smallint", "int", "bigint"} {
		if width, ok := strings.CutPrefix(typ, base+"("); ok && strings.HasSuffix(width, ")") {
			if _, err := strconv.ParseUint(strings.TrimSuffix(width, ")"), 10, 8); err == nil {
				return base
			}
		}
	}
	return typ
}

func physicalLogical(typ string) rowmodel.LogicalType {
	switch typ {
	case "tinyint(1)":
		return rowmodel.LogicalBool
	case "smallint":
		return rowmodel.LogicalInt16
	case "int":
		return rowmodel.LogicalInt32
	case "bigint":
		return rowmodel.LogicalInt64
	case "float":
		return rowmodel.LogicalFloat32
	case "double":
		return rowmodel.LogicalFloat64
	case "tinytext", "text", "mediumtext", "longtext":
		return rowmodel.LogicalString
	case "tinyblob", "blob", "mediumblob", "longblob":
		return rowmodel.LogicalBytes
	case "date":
		return rowmodel.LogicalDate
	case "time(6)":
		return rowmodel.LogicalTime
	case "datetime(6)":
		return rowmodel.LogicalTimestamp
	case "json":
		return rowmodel.LogicalJSON
	case "char(36)":
		return rowmodel.LogicalUUID
	}
	if typ == "time" || strings.HasPrefix(typ, "time(") {
		return rowmodel.LogicalTime
	}
	if typ == "timestamp" || strings.HasPrefix(typ, "timestamp(") {
		return rowmodel.LogicalTimestampTZ
	}
	if typ == "datetime" || strings.HasPrefix(typ, "datetime(") {
		return rowmodel.LogicalTimestamp
	}
	if strings.HasPrefix(typ, "binary(") || strings.HasPrefix(typ, "varbinary(") {
		return rowmodel.LogicalBytes
	}
	if strings.HasPrefix(typ, "char(") || strings.HasPrefix(typ, "varchar(") {
		return rowmodel.LogicalString
	}
	if strings.HasPrefix(typ, "decimal(") {
		return rowmodel.LogicalDecimal
	}
	return rowmodel.LogicalUnknown
}

type schemaQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type mysqlSchemaTarget struct {
	flavor             flavor
	conn               *sql.Conn
	database, resource string
}

func (t mysqlSchemaTarget) qualified() string {
	return quoteIdent(t.database) + "." + quoteIdent(t.resource)
}

func (t mysqlSchemaTarget) lock(ctx context.Context) error {
	_, err := t.conn.ExecContext(ctx, "LOCK TABLES "+t.qualified()+" WRITE")
	return err
}

func (t mysqlSchemaTarget) Inspect(ctx context.Context) (rowmodel.Schema, error) {
	return inspectSchema(ctx, t.conn, t.flavor, t.database, t.resource)
}

func (t mysqlSchemaTarget) ApplyChanges(ctx context.Context, changes []schema.Change) error {
	clauses := make([]string, len(changes))
	for i, c := range changes {
		f := c.After
		name := quoteIdent(f.Name)
		if c.Kind == schema.AddField {
			clauses[i] = "ADD COLUMN " + name + " " + f.Native
			continue
		}
		// MODIFY discards any column comment unless it is restated.
		var commented bool
		if err := t.conn.QueryRowContext(ctx, "SELECT COLUMN_COMMENT <> '' FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=? AND TABLE_NAME=? AND COLUMN_NAME=?", t.database, t.resource, f.Name).Scan(&commented); err != nil {
			return err
		}
		if commented {
			return blocked(t.resource, fmt.Sprintf("widening column %q would discard its comment", f.Name))
		}
		definition := f.Native
		if f.Logical == rowmodel.LogicalString {
			definition += " CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"
		}
		if f.Nullable {
			definition += " NULL"
		} else {
			definition += " NOT NULL"
		}
		clauses[i] = "MODIFY COLUMN " + name + " " + definition
	}
	return t.alter(ctx, clauses)
}

func (t mysqlSchemaTarget) AddNullable(ctx context.Context, fields []rowmodel.Field) error {
	clauses := make([]string, len(fields))
	for i, f := range fields {
		clauses[i] = "ADD COLUMN " + quoteIdent(f.Name) + " " + f.Native + " NULL"
	}
	return t.alter(ctx, clauses)
}

func (t mysqlSchemaTarget) alter(ctx context.Context, clauses []string) error {
	if _, err := t.conn.ExecContext(ctx, "ALTER TABLE "+t.qualified()+" "+strings.Join(clauses, ", ")); err != nil {
		return err
	}
	// ALTER can release explicit table locks. Reacquire before verification.
	return t.lock(ctx)
}

// DDL commits independently. Discard this dedicated connection to release all
// explicit locks even after cancellation or an uncertain ALTER response.
func (t *Sink) withLockedTable(ctx context.Context, resource, ddl string, apply func(mysqlSchemaTarget) error) error {
	conn, err := t.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
	}()
	if ddl != "" {
		if _, err := conn.ExecContext(ctx, ddl+" ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin"); err != nil {
			return err
		}
	}
	target := mysqlSchemaTarget{flavor: t.flavor, conn: conn, database: t.database, resource: resource}
	if err := target.lock(ctx); err != nil {
		return err
	}
	return apply(target)
}

func (t *Sink) reconcileSchema(ctx context.Context, desired *rowmodel.Schema, ddl string, pending bool) error {
	return t.withLockedTable(ctx, desired.Resource, ddl, func(target mysqlSchemaTarget) error {
		if err := schema.ReconcileModel(ctx, target, desired, t.evolution); err != nil {
			return err
		}
		if !pending && t.modeFor(desired.Resource) == filament.WriteReplace {
			return target.truncate(ctx)
		}
		return nil
	})
}

func (t mysqlSchemaTarget) truncate(ctx context.Context) error {
	_, err := t.conn.ExecContext(ctx, "TRUNCATE TABLE "+t.qualified())
	return err
}

func deferReplacement(ctx context.Context, t *Sink, resource string) bool {
	return schema.DeferReplacement(ctx, func() error {
		tbl := t.tables[resource]
		if tbl == nil || !tbl.replacementPending {
			return nil
		}
		return t.withLockedTable(ctx, resource, "", func(target mysqlSchemaTarget) error {
			actual, err := target.Inspect(ctx)
			if err != nil {
				return err
			}
			if _, err := schema.ResolveNamed(actual, tbl.model, schema.Strict); err != nil {
				return err
			}
			if err := target.truncate(ctx); err != nil {
				return err
			}
			tbl.replacementPending = false
			return nil
		})
	})
}

func inspectSchema(ctx context.Context, q schemaQuerier, f flavor, database, resource string) (rowmodel.Schema, error) {
	model := rowmodel.Schema{Resource: resource, Engine: f.name()}
	var kind, storage string
	if err := q.QueryRowContext(ctx, `SELECT TABLE_TYPE, COALESCE(ENGINE,'') FROM information_schema.TABLES WHERE TABLE_SCHEMA=? AND TABLE_NAME=?`, database, resource).Scan(&kind, &storage); err != nil {
		return model, err
	}
	if kind != "BASE TABLE" || storage != "InnoDB" {
		return model, blocked(resource, "only ordinary InnoDB tables are supported")
	}
	var unsupported int
	err := q.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM information_schema.TRIGGERS WHERE EVENT_OBJECT_SCHEMA=? AND EVENT_OBJECT_TABLE=?) +
 (SELECT count(*) FROM information_schema.PARTITIONS WHERE TABLE_SCHEMA=? AND TABLE_NAME=? AND PARTITION_NAME IS NOT NULL) +
 (SELECT count(*) FROM information_schema.TABLE_CONSTRAINTS WHERE TABLE_SCHEMA=? AND TABLE_NAME=? AND CONSTRAINT_TYPE <> 'PRIMARY KEY') +
 (SELECT count(*) FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE UNIQUE_CONSTRAINT_SCHEMA=? AND REFERENCED_TABLE_NAME=?)`, database, resource, database, resource, database, resource, database, resource).Scan(&unsupported)
	if err != nil {
		return model, err
	}
	// MariaDB's JSON columns are longtext with a check, which is not a
	// constraint the schema declared.
	var isJSON map[string]bool
	if f == flavorMariaDB {
		if isJSON, err = mariadb.JSONColumns(ctx, q, database, resource); err != nil {
			return model, err
		}
	}
	if unsupported != len(isJSON) {
		return model, blocked(resource, "triggers, partitions and non-primary constraints are unsupported")
	}
	rows, err := q.QueryContext(ctx, `SELECT COLUMN_NAME,COLUMN_TYPE,IS_NULLABLE,EXTRA,COLUMN_DEFAULT,COALESCE(COLLATION_NAME,'') FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=? AND TABLE_NAME=? ORDER BY ORDINAL_POSITION`, database, resource)
	if err != nil {
		return model, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var col rowmodel.Field
		var nullable, extra, collation string
		var def sql.NullString
		if err := rows.Scan(&col.Name, &col.Native, &nullable, &extra, &def, &collation); err != nil {
			return model, err
		}
		col.Native = normalizeType(col.Native)
		if isJSON[col.Name] && col.Native == "longtext" {
			col.Native = "json"
		}
		col.Logical, col.Nullable = physicalLogical(col.Native), nullable == "YES"
		// MariaDB reports a nullable column without a default as defaulting to
		// the word NULL; a string default reads quoted.
		hasDefault := def.Valid && (f != flavorMariaDB || def.String != "NULL")
		if extra != "" || hasDefault || col.Logical == rowmodel.LogicalUnknown || collation != "" && collation != "utf8mb4_bin" {
			return model, blocked(resource, fmt.Sprintf("column %q has unsupported type, default, generation or collation", col.Name))
		}
		model.Fields = append(model.Fields, col)
	}
	if err := rows.Err(); err != nil {
		return model, err
	}
	_ = rows.Close()
	keys, err := q.QueryContext(ctx, `SELECT COLUMN_NAME FROM information_schema.KEY_COLUMN_USAGE WHERE TABLE_SCHEMA=? AND TABLE_NAME=? AND CONSTRAINT_NAME='PRIMARY' ORDER BY ORDINAL_POSITION`, database, resource)
	if err != nil {
		return model, err
	}
	defer func() { _ = keys.Close() }()
	for keys.Next() {
		var name string
		if err := keys.Scan(&name); err != nil {
			return model, err
		}
		model.PrimaryKey = append(model.PrimaryKey, name)
	}
	return model, keys.Err()
}

func (t *Sink) validateTable(ctx context.Context, tx *sql.Tx, tbl *table, b *arrowbatch.Batch) error {
	if t.evolution == "" {
		return nil
	}
	if !tbl.input.Equal(b.Rows().Schema()) {
		return blocked(b.Resource, "batch layout differs from prepared schema")
	}
	// Referencing the table acquires a metadata lock held until transaction end.
	rows, err := tx.QueryContext(ctx, "SELECT * FROM "+tbl.qualified+" LIMIT 0") //nolint:gosec // qualified contains only quoteIdent-escaped identifiers
	if err != nil {
		var server *mysql.MySQLError
		if errors.As(err, &server) && server.Number == 1146 {
			return blocked(b.Resource, "prepared destination table no longer exists")
		}
		return err
	}
	_ = rows.Close()
	actual, err := inspectSchema(ctx, tx, t.flavor, t.database, b.Resource)
	if err != nil {
		return err
	}
	diff, err := schema.CompareNamed(actual, tbl.model)
	if err != nil {
		return err
	}
	schema.Observe(ctx, "sink", b.Resource, schema.Strict, diff)
	return schema.Strict.Check(b.Resource, diff)
}

// DestinationColumns reads sizing and protection metadata independently of
// schema policy. Reconciliation still verifies the table under its lock.
func (t *Sink) DestinationColumns(ctx context.Context, resource string) (conform.Destination, error) {
	model := conform.Destination{Schema: rowmodel.Schema{Resource: resource, Engine: t.flavor.name()}, FoldNames: true}
	rows, err := t.db.QueryContext(ctx, `SELECT COLUMN_NAME,COLUMN_TYPE,IS_NULLABLE='YES',COLUMN_KEY='PRI'
 FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=? AND TABLE_NAME=?`, t.database, resource)
	if err != nil {
		return model, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var f rowmodel.Field
		var key bool
		if err := rows.Scan(&f.Name, &f.Native, &f.Nullable, &key); err != nil {
			return model, err
		}
		if strings.HasPrefix(f.Native, "enum(") {
			labels, err := dbprofile.MySQLEnumLabels(f.Native)
			if err != nil {
				return model, err
			}
			model.Add(f.Name, conform.Enum{Labels: labels})
		}
		if key {
			model.PrimaryKey = append(model.PrimaryKey, f.Name)
		}
		if err := addLiveColumn(&model, f); err != nil {
			return model, err
		}
	}
	return model, rows.Err()
}

func addLiveColumn(model *conform.Destination, f rowmodel.Field) error {
	f.Native = normalizeType(f.Native)
	f.Logical = physicalLogical(f.Native)
	if f.Logical == rowmodel.LogicalTimestampTZ {
		model.Add(f.Name, conform.Temporal{Min: new(time.Unix(1, 0)), Max: new(time.Unix(2147483647, 999_999_000))})
	}
	if bounds, ok := integerBounds(f.Native); ok {
		model.Add(f.Name, bounds)
	}
	switch {
	case f.Logical == rowmodel.LogicalTime || f.Logical == rowmodel.LogicalTimestamp || f.Logical == rowmodel.LogicalTimestampTZ:
		digits := 0
		if _, mod, ok := strings.Cut(f.Native, "("); ok {
			if _, err := fmt.Sscanf(mod, "%d)", &digits); err != nil {
				return err
			}
		}
		f.Resolution = 1
		for i := digits; i < 6; i++ {
			f.Resolution *= 10
		}
	case strings.HasPrefix(f.Native, "char("), strings.HasPrefix(f.Native, "binary("):
		kind, size, _ := strings.Cut(f.Native, "(")
		var width int
		if _, err := fmt.Sscanf(size, "%d)", &width); err != nil {
			return err
		}
		if kind == "char" {
			model.Add(f.Name, conform.Text{NUL: true, MaxChars: width, TrimSpaces: true})
		} else {
			model.Add(f.Name, conform.Binary{MaxBytes: width, Fixed: true})
		}
	case f.Native == "tinytext" || f.Native == "text" || f.Native == "mediumtext":
		model.Add(f.Name, conform.Text{NUL: true, MaxBytes: lobLimit(f.Native)})
	case f.Native == "tinyblob" || f.Native == "blob" || f.Native == "mediumblob":
		model.Add(f.Name, conform.Binary{MaxBytes: lobLimit(f.Native)})
	case strings.HasPrefix(f.Native, "varbinary("):
		if _, err := fmt.Sscanf(f.Native, "varbinary(%d)", &f.Length); err != nil {
			return err
		}
	case strings.HasPrefix(f.Native, "varchar("):
		if _, err := fmt.Sscanf(f.Native, "varchar(%d)", &f.Length); err != nil {
			return err
		}
	case strings.HasPrefix(f.Native, "decimal("):
		if _, err := fmt.Sscanf(f.Native, "decimal(%d,%d)", &f.Precision, &f.Scale); err != nil {
			return err
		}
	}
	model.Fields = append(model.Fields, f)
	return nil
}

func lobLimit(native string) int {
	switch native {
	case "tinytext", "tinyblob":
		return 1<<8 - 1
	case "mediumtext", "mediumblob":
		return 1<<24 - 1
	default:
		return 1<<16 - 1
	}
}

func integerBounds(native string) (conform.IntegerRange, bool) {
	base, _, _ := strings.Cut(native, " ")
	base, _, _ = strings.Cut(base, "(")
	bits := map[string]int{"tinyint": 8, "smallint": 16, "mediumint": 24, "int": 32, "bigint": 64}[base]
	if bits == 0 || native == "tinyint(1)" {
		return conform.IntegerRange{}, false
	}
	if strings.Contains(native, "unsigned") {
		if bits == 64 {
			return conform.IntegerRange{Unsigned64: true}, true
		}
		return conform.IntegerRange{Max: 1<<bits - 1}, true
	}
	if bits == 8 || bits == 24 {
		return conform.IntegerRange{Min: -(1 << (bits - 1)), Max: 1<<(bits-1) - 1}, true
	}
	return conform.IntegerRange{}, false
}
