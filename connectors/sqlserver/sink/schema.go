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
	if strings.HasPrefix(resource, "#") {
		// SQL Server reads a leading # as a temporary table, quoted or not.
		return t.errorf("table name %q starts with #, which SQL Server reserves for temporary tables", resource)
	}
	if len(schema.Fields) == 0 {
		return t.errorf("resource %q has no columns", resource)
	}
	if len(schema.PrimaryKey) > 0 && len(schema.Fields)+2 > maxColumns {
		// The fold's temp table adds two bookkeeping columns to the table's.
		return t.errorf("resource %q has %d columns, and a keyed write can stage at most %d", resource, len(schema.Fields), maxColumns-2)
	}
	keyTypes, err := keyColumnTypes(schema.Fields, schema.PrimaryKey, schema.Engine == sourceEngine)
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
	// Names the catalog compares as equal, such as orders and Orders in a
	// case-insensitive database, are one table. Two resources must not share it.
	if err := t.db.QueryRowContext(ctx, `SELECT OBJECT_ID(@p1, N'U')`, qualified).Scan(&tbl.objectID); err != nil {
		return t.errorf("look up %s: %w", qualified, err)
	}
	for other, ot := range t.tables {
		if other != resource && ot.objectID == tbl.objectID {
			return t.errorf("resources %q and %q both name the table %s", other, resource, qualified)
		}
	}
	var unique []string // the key a keyed write needs the table to enforce
	if mode := t.modeFor(resource); len(keyIdents) > 0 && (mode == filament.WriteUpsert || mode == filament.WriteMerge) {
		unique = schema.PrimaryKey
	}
	live, err := t.addColumns(ctx, tbl, add, t.modeFor(resource) == filament.WriteReplace, unique)
	if err != nil {
		return t.errorf("%w", err)
	}

	if len(keyIdents) > 0 {
		if err := tbl.prepareFold(schema, keyTypes, live); err != nil {
			return t.errorf("%w", err)
		}
	}
	t.tables[resource] = tbl
	return nil
}

// addColumns adds the columns of tbl the live table lacks, as the add
// declarations spell them, and records how the table names each column. With
// truncate it first empties the table, for replace, so a new column lands on
// an empty table. It checks the columns that exist before it changes anything,
// then truncates and adds in one transaction, so a refused schema or a failed
// ALTER leaves the table and its rows as they were. unique, when set, names
// the key columns a unique index must cover, checked with the rest.
func (t *Sink) addColumns(ctx context.Context, tbl *table, add []string, truncate bool, unique []string) (map[string]liveColumn, error) {
	live, err := resolveColumns(ctx, t.db, tbl.qualified, tbl.names)
	if err != nil {
		return nil, fmt.Errorf("columns %s: %w", tbl.qualified, err)
	}
	if err := tbl.checkColumns(live); err != nil {
		return nil, err
	}
	if len(unique) > 0 {
		if err := t.uniqueKey(ctx, tbl.qualified, unique, live); err != nil {
			return nil, err
		}
	}
	var missing []int
	for i, name := range tbl.names {
		if _, ok := live[name]; !ok {
			missing = append(missing, i)
		}
	}
	if truncate || len(missing) > 0 {
		tx, err := t.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, fmt.Errorf("prepare %s: %w", tbl.qualified, err)
		}
		defer func() { _ = tx.Rollback() }()
		if truncate {
			if _, err := tx.ExecContext(ctx, "TRUNCATE TABLE "+tbl.qualified); err != nil {
				return nil, fmt.Errorf("truncate %s: %w", tbl.qualified, err)
			}
		}
		for _, i := range missing {
			// A new column on a populated table has no value for existing rows.
			if _, err := tx.ExecContext(ctx, "ALTER TABLE "+tbl.qualified+" ADD "+add[i]); err != nil {
				return nil, fmt.Errorf("add column %q on %s: %w", tbl.names[i], tbl.qualified, err)
			}
		}
		// Read the added columns back before the commit, so nothing after
		// it can fail with the rows already truncated.
		if len(missing) > 0 {
			if live, err = resolveColumns(ctx, tx, tbl.qualified, tbl.names); err != nil {
				return nil, fmt.Errorf("columns %s: %w", tbl.qualified, err)
			}
		}
		if err := tbl.nameColumns(live); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("prepare %s: %w", tbl.qualified, err)
		}
		return live, nil
	}
	if err := tbl.nameColumns(live); err != nil {
		return nil, err
	}
	return live, nil
}

// nameColumns records how the table spells each of tbl's columns.
func (tbl *table) nameColumns(live map[string]liveColumn) error {
	tbl.liveNames = make([]string, len(tbl.names))
	for i, name := range tbl.names {
		col, ok := live[name]
		if !ok {
			return fmt.Errorf("%s: column %q missing after ensure", tbl.qualified, name)
		}
		tbl.liveNames[i] = col.name
	}
	return nil
}

// uniqueKey fails unless a unique index or constraint of the table covers
// only fold key columns, so a key matches at most one row. A table keyed by
// (tenant_id, id) folded by id alone would let one delete remove every
// tenant's row. A filtered or disabled index guarantees nothing. key holds
// the source's key column names, matched to the table's through live. A key
// column the table lacks is in no index, so the check fails before it is
// added.
func (t *Sink) uniqueKey(ctx context.Context, qualified string, key []string, live map[string]liveColumn) error {
	const q = `SELECT i.index_id, c.name
FROM sys.indexes AS i
JOIN sys.index_columns AS ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id
JOIN sys.columns AS c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
WHERE i.object_id = OBJECT_ID(@p1) AND i.is_unique = 1 AND i.has_filter = 0
	AND i.is_disabled = 0 AND i.is_hypothetical = 0 AND ic.is_included_column = 0`
	rows, err := t.db.QueryContext(ctx, q, qualified)
	if err != nil {
		return fmt.Errorf("unique keys of %s: %w", qualified, err)
	}
	defer func() { _ = rows.Close() }()
	names := make([]string, len(key))
	keys := make(map[string]bool, len(key))
	for i, k := range key {
		names[i] = k
		if col, ok := live[k]; ok {
			names[i] = col.name
			keys[col.name] = true
		}
	}
	within := map[int]bool{} // index id: every column so far is a key column
	for rows.Next() {
		var id int
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return fmt.Errorf("unique keys of %s: %w", qualified, err)
		}
		ok, seen := within[id]
		within[id] = keys[name] && (ok || !seen)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("unique keys of %s: %w", qualified, err)
	}
	for _, ok := range within {
		if ok {
			return nil
		}
	}
	return fmt.Errorf("%s has no unique key or index on the key columns %s alone, so one key could match several rows", qualified, strings.Join(names, ", "))
}

// checkColumns refuses source columns the table cannot take: one the table
// computes, and two that name the same column, as id and ID do in a
// case-insensitive database.
func (tbl *table) checkColumns(live map[string]liveColumn) error {
	taken := make(map[string]string, len(live))
	for _, name := range tbl.names {
		col, ok := live[name]
		if !ok {
			continue
		}
		if col.generated {
			// Leaving it out would drop the source's values without a word.
			return fmt.Errorf("%s: column %q is computed, a rowversion or generated always in the table, so the source's values cannot be written to it", tbl.qualified, col.name)
		}
		if other, ok := taken[col.name]; ok {
			return fmt.Errorf("%s: source columns %q and %q both name the table's column %q", tbl.qualified, other, name, col.name)
		}
		taken[col.name] = name
	}
	return nil
}

// prepareFold builds the keyed fold of tbl from the destination's live
// columns.
func (tbl *table) prepareFold(schema rowmodel.Schema, keyTypes map[string]string, live map[string]liveColumn) error {
	// The temp table repeats the destination's live column types and
	// collations, not the ones this sink would create: the fold compares keys
	// and copies values between the two, and a table created elsewhere may
	// differ. Staging then applies the destination's own conversions, and the
	// comparison its own collation.
	n := len(schema.Fields)
	target := make([]string, n)
	decls := make([]string, n)
	identity := make([]bool, n)
	for i, f := range schema.Fields {
		col, ok := live[f.Name]
		if !ok {
			return fmt.Errorf("%s: column %q missing after ensure", tbl.qualified, f.Name)
		}
		target[i] = quoteIdent(col.name)
		decls[i] = col.decl
		identity[i] = col.identity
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
	tbl.stageNames = make([]string, 0, n+2)
	for i := range n {
		tbl.stageNames = append(tbl.stageNames, stageColumn(i))
	}
	tbl.stageNames = append(tbl.stageNames, opColumn, ordColumn)
	tbl.stageDDL, tbl.dedupeSQL, tbl.foldSQL, tbl.foldDeleteSQL = foldStatements(tbl.qualified, target, tbl.keyIdx, decls, identity)
	return nil
}

// stageColumn names the temp table's column for the destination column at
// position i. Named by position, the temp table's columns stay distinct under
// tempdb's collation, which may ignore a case the destination's names differ
// by, and clear of its bookkeeping columns.
func stageColumn(i int) string { return "c" + strconv.Itoa(i) }

// varying returns the variable-width form of a fixed-width binary or text
// declaration, and any other unchanged. A row's fixed-width columns must fit
// in 8,060 bytes, and the temp table adds its bookkeeping columns to the
// destination's, so a destination near that limit could not be staged. The
// value lands the same either way: the fold pads it to the destination's
// width, as a direct load would. Key columns keep their type, since a key
// compares under it.
func varying(decl string) string {
	lower := strings.ToLower(decl)
	for _, typ := range []string{"binary(", "char(", "nchar("} {
		if strings.HasPrefix(lower, typ) {
			if typ == "nchar(" {
				return "nvarchar(" + decl[len(typ):]
			}
			return "var" + decl
		}
	}
	return decl
}

// foldStatements builds the temp table DDL, the statement that collapses
// repeated keys in it to their last row, and the fold of a staged batch into
// the destination. target holds the destination's quoted column names, keyIdx
// the key's positions in it, and decls each column's declaration. The upsert
// fold is one MERGE that updates matching keys and inserts the rest. The CDC
// merge fold first deletes the keys whose last operation is a delete, then
// runs the same MERGE over the other rows.
//
// Measured against UPDATE then INSERT … WHERE NOT EXISTS, which reads the
// destination twice, the MERGE upserts 1.6 to 1.75 times faster. Folding the
// deletes into the MERGE as a third branch made CDC merge slower, and a
// separate DELETE ahead of it is about 18% faster than the two statements.
//
// identity marks the columns that are identity columns of an existing table.
// The MERGE inserts their staged values with IDENTITY_INSERT on, the way the
// bulk load keeps them, and never updates them, which SQL Server forbids.
func foldStatements(qualified string, target []string, keyIdx []int, decls []string, identity []bool) (stageDDL, dedupe, fold, foldDelete string) {
	isKey := make([]bool, len(target))
	for _, i := range keyIdx {
		isKey[i] = true
	}
	stage := make([]string, len(target))
	defs := make([]string, len(target))
	for i := range target {
		stage[i] = quoteIdent(stageColumn(i))
		// A key value the encoder turns to NULL, such as a date before year
		// 1, fails the staging load. A NULL key would match no row, so a
		// replay could insert it again.
		decl, null := varying(decls[i]), " NULL"
		if isKey[i] {
			decl, null = decls[i], " NOT NULL"
		}
		defs[i] = stage[i] + " " + decl + null
	}
	op, ord := quoteIdent(opColumn), quoteIdent(ordColumn)
	stageDDL = "CREATE TABLE " + stageTable + " (" + strings.Join(defs, ", ") + ", " + op + " tinyint NOT NULL, " + ord + " int NOT NULL)"

	on := make([]string, len(keyIdx))
	sKeys := make([]string, len(keyIdx))
	for n, i := range keyIdx {
		on[n] = "t." + target[i] + " = s." + stage[i]
		sKeys[n] = "s." + stage[i]
	}
	join := strings.Join(on, " AND ")
	var set []string
	sCols := make([]string, len(target))
	identityInsert := false
	for i := range target {
		sCols[i] = "s." + stage[i]
		identityInsert = identityInsert || identity[i]
		if !isKey[i] && !identity[i] {
			set = append(set, "t."+target[i]+" = s."+stage[i])
		}
	}
	del := strconv.Itoa(int(rowmodel.OpDelete))
	notDeleted := "s." + op + " <> " + del

	dedupe = "WITH d AS (SELECT ROW_NUMBER() OVER (PARTITION BY " + strings.Join(sKeys, ", ") +
		" ORDER BY s." + ord + " DESC) AS rn FROM " + stageTable + " AS s) DELETE FROM d WHERE rn > 1"
	var b strings.Builder
	if identityInsert {
		b.WriteString("SET IDENTITY_INSERT " + qualified + " ON;\n")
	}
	b.WriteString("MERGE " + qualified + " AS t USING " + stageTable + " AS s ON " + join + "\n")
	if len(set) > 0 {
		b.WriteString("WHEN MATCHED AND " + notDeleted + " THEN UPDATE SET " + strings.Join(set, ", ") + "\n")
	}
	b.WriteString("WHEN NOT MATCHED BY TARGET AND " + notDeleted + " THEN INSERT (" + strings.Join(target, ", ") +
		") VALUES (" + strings.Join(sCols, ", ") + ");\n")
	if identityInsert {
		b.WriteString("SET IDENTITY_INSERT " + qualified + " OFF;\n")
	}
	b.WriteString("DROP TABLE " + stageTable + ";")
	upsert := b.String()
	deletes := "DELETE t FROM " + qualified + " AS t INNER JOIN " + stageTable + " AS s ON " + join +
		" WHERE s." + op + " = " + del + ";\n"
	const abort = "SET XACT_ABORT ON;\n"
	return stageDDL, dedupe, abort + upsert, abort + deletes + upsert
}

// querier reads the catalog, through the pool or a transaction.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// liveColumn is a destination column as the table spells it, its
// declaration, type and collation, as a temp table can spell it, and whether
// it is an identity column.
type liveColumn struct {
	name, decl string
	identity   bool
	// generated marks a column that takes no written value: computed,
	// rowversion, or generated always, such as a temporal table's period.
	generated bool
}

// resolveColumns finds each of names among the destination's live columns,
// keyed by the name asked for. An exact match wins. Otherwise the server
// compares by the catalog's own rules, so in a case-insensitive database
// "id" finds a live column [ID]. A name with no live column is absent.
func resolveColumns(ctx context.Context, q querier, qualified string, names []string) (map[string]liveColumn, error) {
	live, err := liveColumns(ctx, q, qualified)
	if err != nil {
		return nil, err
	}
	out := make(map[string]liveColumn, len(names))
	for _, name := range names {
		if col, ok := live[name]; ok {
			out[name] = col
			continue
		}
		var match string
		err := q.QueryRowContext(ctx, `SELECT TOP (1) name FROM sys.columns WHERE object_id = OBJECT_ID(@p1) AND name = @p2`, qualified, name).Scan(&match)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return nil, err
		default:
			out[name] = live[match]
		}
	}
	return out, nil
}

// liveColumns returns each destination column by its name.
func liveColumns(ctx context.Context, q querier, qualified string) (map[string]liveColumn, error) {
	const query = `SELECT c.name, CASE WHEN ty.is_user_defined = 1 THEN TYPE_NAME(c.system_type_id) ELSE ty.name END,
	c.max_length, c.precision, c.scale, c.collation_name, c.is_identity,
	CAST(CASE WHEN c.is_computed = 1 OR c.generated_always_type <> 0 THEN 1 ELSE 0 END AS bit)
FROM sys.columns AS c JOIN sys.types AS ty ON ty.user_type_id = c.user_type_id
WHERE c.object_id = OBJECT_ID(@p1)`
	rows, err := q.QueryContext(ctx, query, qualified)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]liveColumn{}
	for rows.Next() {
		var (
			name, typ        string
			maxLen           int
			precision, scale int
			collation        sql.NullString
			identity         bool
			computed         bool // computed, or generated always like a period column
		)
		if err := rows.Scan(&name, &typ, &maxLen, &precision, &scale, &collation, &identity, &computed); err != nil {
			return nil, err
		}
		out[name] = liveColumn{
			name: name, decl: declaration(typ, maxLen, precision, scale, collation.String), identity: identity,
			generated: computed || strings.EqualFold(typ, "timestamp"), // rowversion's system type name
		}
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
