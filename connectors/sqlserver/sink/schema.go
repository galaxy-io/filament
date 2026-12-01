package sqlserver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// Bookkeeping columns of the fold's temp table: the row's operation and its
// position in the batch, which orders repeated keys.
const (
	stageTable = "#filament_stage"
	opColumn   = "_filament_op"
	ordColumn  = "_filament_ord"
)

// EnsureSchema creates resource's typed table when missing, adds columns the
// live table lacks as nullable, empties it for replace, and prepares the
// resource's keyed fold.
func (t *Sink) EnsureSchema(ctx context.Context, resource string, schema rowmodel.Schema) error {
	if t.db == nil {
		return t.errorf("ensure schema before open")
	}
	if !validIdentifier(resource) {
		return t.errorf("invalid table name %q", resource)
	}
	if len(schema.Fields) == 0 {
		return t.errorf("resource %q has no columns", resource)
	}
	keyTypes, err := keyColumnTypes(schema.Fields, schema.PrimaryKey)
	if err != nil {
		return t.errorf("%s: %w", resource, err)
	}
	qualified := quoteIdent(t.schema) + "." + quoteIdent(resource)
	tbl := &table{
		qualified: qualified,
		fields:    schema.Fields,
		names:     make([]string, len(schema.Fields)),
		input:     arrowbatch.Schema(schema),
		resumable: t.modeFor(resource) != filament.WriteReplace,
	}
	cols := make([]string, len(schema.Fields)) // [name] type [NOT NULL]
	add := make([]string, len(schema.Fields))  // [name] type NULL
	idents := make([]string, len(schema.Fields))
	for i, f := range schema.Fields {
		if !validIdentifier(f.Name) {
			return t.errorf("%s: invalid column name %q", resource, f.Name)
		}
		tbl.names[i] = f.Name
		idents[i] = quoteIdent(f.Name)
		typ, key := keyTypes[f.Name]
		if !key {
			typ = columnType(f, schema.Engine == sourceEngine)
		}
		add[i] = idents[i] + " " + typ + " NULL"
		cols[i] = idents[i] + " " + typ
		if !f.Nullable || key {
			cols[i] += " NOT NULL"
		} else {
			cols[i] += " NULL"
		}
	}
	keyIdents := make([]string, len(schema.PrimaryKey))
	for i, k := range schema.PrimaryKey {
		if indexOf(tbl.names, k) < 0 {
			return t.errorf("%s: primary key column %q is not in the schema", resource, k)
		}
		keyIdents[i] = quoteIdent(k)
	}

	ddl := "CREATE TABLE " + qualified + " (\n\t" + strings.Join(cols, ",\n\t")
	if len(keyIdents) > 0 {
		ddl += ",\n\tPRIMARY KEY (" + strings.Join(keyIdents, ", ") + ")"
	}
	ddl += "\n)"
	if _, err := t.db.ExecContext(ctx, `IF OBJECT_ID(@p1, N'U') IS NULL EXEC(@p2)`, qualified, ddl); err != nil {
		return t.errorf("create %s: %w", qualified, err)
	}
	if t.modeFor(resource) == filament.WriteReplace {
		// Before any ADD COLUMN, so the table is empty when it changes.
		if _, err := t.db.ExecContext(ctx, "TRUNCATE TABLE "+qualified); err != nil {
			return t.errorf("truncate %s: %w", qualified, err)
		}
	}
	live, err := t.addColumns(ctx, tbl, add)
	if err != nil {
		return t.errorf("%w", err)
	}

	if len(keyIdents) > 0 {
		if err := tbl.prepareFold(schema, keyTypes, live, idents, keyIdents); err != nil {
			return t.errorf("%w", err)
		}
	}
	t.tables[resource] = tbl
	return nil
}

// addColumns adds the columns of tbl the live table lacks, as the add
// declarations spell them, and records how the table names each column.
func (t *Sink) addColumns(ctx context.Context, tbl *table, add []string) (map[string]liveColumn, error) {
	live, err := t.resolveColumns(ctx, tbl.qualified, tbl.names)
	if err != nil {
		return nil, fmt.Errorf("columns %s: %w", tbl.qualified, err)
	}
	added := false
	for i, name := range tbl.names {
		if _, ok := live[name]; ok {
			continue
		}
		// A new column on a populated table has no value for existing rows.
		if _, err := t.db.ExecContext(ctx, "ALTER TABLE "+tbl.qualified+" ADD "+add[i]); err != nil {
			return nil, fmt.Errorf("add column %q on %s: %w", name, tbl.qualified, err)
		}
		added = true
	}
	if added {
		if live, err = t.resolveColumns(ctx, tbl.qualified, tbl.names); err != nil {
			return nil, fmt.Errorf("columns %s: %w", tbl.qualified, err)
		}
	}
	tbl.liveNames = make([]string, len(tbl.names))
	for i, name := range tbl.names {
		col, ok := live[name]
		if !ok {
			return nil, fmt.Errorf("%s: column %q missing after ensure", tbl.qualified, name)
		}
		tbl.liveNames[i] = col.name
	}
	return live, nil
}

// prepareFold builds the keyed fold of tbl from the destination's live
// column declarations.
func (tbl *table) prepareFold(schema rowmodel.Schema, keyTypes map[string]string, live map[string]liveColumn, idents, keyIdents []string) error {
	// The temp table repeats the destination's live column types and
	// collations, not the ones this sink would create: the fold compares keys
	// and copies values between the two, and a table created elsewhere may
	// differ. Staging then applies the destination's own conversions, and the
	// comparison its own collation.
	stage := make([]string, len(schema.Fields))
	for i, f := range schema.Fields {
		col, ok := live[f.Name]
		if !ok {
			return fmt.Errorf("%s: column %q missing after ensure", tbl.qualified, f.Name)
		}
		stage[i] = idents[i] + " " + col.decl + " NULL"
	}
	// The Go-side check for repeated keys models the equality of the key
	// types this sink creates. Any other key type or collation gets the
	// server-side collapse on every batch.
	tbl.hashKeys = true
	for _, k := range schema.PrimaryKey {
		i := indexOf(tbl.names, k)
		tbl.keyIdx = append(tbl.keyIdx, i)
		tbl.keyKinds = append(tbl.keyKinds, keyKindOf(keyTypes[k], schema.Fields[i].Logical))
		if !strings.EqualFold(live[k].decl, keyTypes[k]) {
			tbl.hashKeys = false
		}
	}
	tbl.stageDDL, tbl.dedupeSQL, tbl.foldSQL, tbl.foldDeleteSQL = foldStatements(tbl.qualified, idents, keyIdents, stage)
	return nil
}

// foldStatements builds the temp table DDL, the statement that collapses
// repeated keys in it to their last row, and the fold of a staged batch into
// the destination. The upsert fold is one MERGE that updates matching keys and
// inserts the rest. The CDC merge fold first deletes the keys whose last
// operation is a delete, then runs the same MERGE over the other rows.
//
// Measured against UPDATE then INSERT … WHERE NOT EXISTS, which reads the
// destination twice, the MERGE upserts 1.6 to 1.75 times faster. Folding the
// deletes into the MERGE as a third branch made CDC merge slower, and a
// separate DELETE ahead of it is about 18% faster than the two statements.
func foldStatements(qualified string, idents, keyIdents, stageCols []string) (stageDDL, dedupe, fold, foldDelete string) {
	stageDDL = "CREATE TABLE " + stageTable + " (" + strings.Join(stageCols, ", ") +
		", " + quoteIdent(opColumn) + " tinyint NOT NULL, " + quoteIdent(ordColumn) + " int NOT NULL)"

	keySet := map[string]bool{}
	on := make([]string, len(keyIdents))
	sKeys := make([]string, len(keyIdents))
	for i, k := range keyIdents {
		keySet[k] = true
		on[i] = "t." + k + " = s." + k
		sKeys[i] = "s." + k
	}
	join := strings.Join(on, " AND ")
	var set []string
	sCols := make([]string, len(idents))
	for i, c := range idents {
		sCols[i] = "s." + c
		if !keySet[c] {
			set = append(set, "t."+c+" = s."+c)
		}
	}
	op, del := quoteIdent(opColumn), strconv.Itoa(int(rowmodel.OpDelete))
	notDeleted := "s." + op + " <> " + del

	dedupe = "WITH d AS (SELECT ROW_NUMBER() OVER (PARTITION BY " + strings.Join(sKeys, ", ") +
		" ORDER BY s." + quoteIdent(ordColumn) + " DESC) AS rn FROM " + stageTable + " AS s) DELETE FROM d WHERE rn > 1"
	var b strings.Builder
	b.WriteString("MERGE " + qualified + " AS t USING " + stageTable + " AS s ON " + join + "\n")
	if len(set) > 0 {
		b.WriteString("WHEN MATCHED AND " + notDeleted + " THEN UPDATE SET " + strings.Join(set, ", ") + "\n")
	}
	b.WriteString("WHEN NOT MATCHED BY TARGET AND " + notDeleted + " THEN INSERT (" + strings.Join(idents, ", ") +
		") VALUES (" + strings.Join(sCols, ", ") + ");\n")
	b.WriteString("DROP TABLE " + stageTable + ";")
	upsert := b.String()
	deletes := "DELETE t FROM " + qualified + " AS t INNER JOIN " + stageTable + " AS s ON " + join +
		" WHERE s." + op + " = " + del + ";\n"
	const abort = "SET XACT_ABORT ON;\n"
	return stageDDL, dedupe, abort + upsert, abort + deletes + upsert
}

// liveColumn is a destination column as the table spells it and its
// declaration, type and collation, as a temp table can spell it.
type liveColumn struct {
	name, decl string
}

// resolveColumns finds each of names among the destination's live columns,
// keyed by the name asked for. An exact match wins. Otherwise the server
// compares by the catalog's own rules, so in a case-insensitive database
// "id" finds a live column [ID]. A name with no live column is absent.
func (t *Sink) resolveColumns(ctx context.Context, qualified string, names []string) (map[string]liveColumn, error) {
	live, err := t.liveColumns(ctx, qualified)
	if err != nil {
		return nil, err
	}
	out := make(map[string]liveColumn, len(names))
	for _, name := range names {
		if decl, ok := live[name]; ok {
			out[name] = liveColumn{name: name, decl: decl}
			continue
		}
		var match string
		err := t.db.QueryRowContext(ctx, `SELECT TOP (1) name FROM sys.columns WHERE object_id = OBJECT_ID(@p1) AND name = @p2`, qualified, name).Scan(&match)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return nil, err
		default:
			out[name] = liveColumn{name: match, decl: live[match]}
		}
	}
	return out, nil
}

// liveColumns returns the declaration of each destination column, its type
// and collation, as a temp table can spell it.
func (t *Sink) liveColumns(ctx context.Context, qualified string) (map[string]string, error) {
	const q = `SELECT c.name, CASE WHEN ty.is_user_defined = 1 THEN TYPE_NAME(c.system_type_id) ELSE ty.name END,
	c.max_length, c.precision, c.scale, c.collation_name
FROM sys.columns AS c JOIN sys.types AS ty ON ty.user_type_id = c.user_type_id
WHERE c.object_id = OBJECT_ID(@p1)`
	rows, err := t.db.QueryContext(ctx, q, qualified)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var (
			name, typ        string
			maxLen           int
			precision, scale int
			collation        sql.NullString
		)
		if err := rows.Scan(&name, &typ, &maxLen, &precision, &scale, &collation); err != nil {
			return nil, err
		}
		out[name] = declaration(typ, maxLen, precision, scale, collation.String)
	}
	return out, rows.Err()
}

func indexOf(names []string, name string) int {
	for i, n := range names {
		if n == name {
			return i
		}
	}
	return -1
}
