package mysql

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/internal/sqlfold"
	"github.com/galaxy-io/filament/rowmodel"
)

// Only portable bounded fields can change their DDL based on the row
// layout. Use the existing table's format or the server default for CREATE.
func (t *Sink) rowLayout(ctx context.Context, resource string, model rowmodel.Schema) (rowLayout, error) {
	var layout rowLayout
	for _, f := range model.Fields {
		if f.Length <= 0 || (f.Logical != rowmodel.LogicalString && f.Logical != rowmodel.LogicalBytes) {
			continue
		}
		err := t.db.QueryRowContext(ctx, `SELECT @@innodb_page_size, COALESCE(
 (SELECT ROW_FORMAT FROM information_schema.TABLES WHERE TABLE_SCHEMA=? AND TABLE_NAME=?),
 @@innodb_default_row_format)`, t.database, resource).Scan(&layout.pageSize, &layout.format)
		if err != nil {
			return layout, t.errorf("inspect row layout: %w", err)
		}
		break
	}
	return layout, nil
}

// EnsureSchema creates resource's typed table from schema (the server's column types, NOT
// NULL, primary key), empties it for full-snapshot replace semantics, and prepares
// the resource's load and delete statements. Checked mode validates the full
// diff before DDL or truncation. Disabled mode retains legacy column additions.
func (t *Sink) EnsureSchema(ctx context.Context, resource string, schema rowmodel.Schema) error {
	if t.db == nil {
		return t.errorf("ensure schema before open")
	}
	layout, err := t.rowLayout(ctx, resource, schema)
	if err != nil {
		return err
	}
	types := layout.columnTypes(t.flavor, schema, t.evolution == "")
	var checked rowmodel.Schema
	if t.evolution != "" {
		checked, err = physicalSchema(t.flavor, resource, schema, types)
		if err != nil {
			return err
		}
	}
	qualified := quoteIdent(t.database) + "." + quoteIdent(resource)
	cols := make([]string, len(schema.Fields))   // `name` type [NOT NULL] for DDL
	idents := make([]string, len(schema.Fields)) // quoted names
	for i, f := range schema.Fields {
		idents[i] = quoteIdent(f.Name)
		cols[i] = columnDefinition(f, types[i])
	}

	ddl := "CREATE TABLE IF NOT EXISTS " + qualified + " (\n\t" + strings.Join(cols, ",\n\t") //nolint:gosec // identifiers backtick-quoted via quoteIdent; no user values
	if len(schema.PrimaryKey) > 0 {
		pk := make([]string, len(schema.PrimaryKey))
		for i, c := range schema.PrimaryKey {
			pk[i] = quoteIdent(c)
		}
		ddl += ",\n\tPRIMARY KEY (" + strings.Join(pk, ", ") + ")"
	}
	ddl += "\n)"
	mode := t.modeFor(resource)
	resumable := t.resumableFor(resource)
	var pending bool
	if t.evolution != "" {
		pending = mode == filament.WriteReplace && deferReplacement(ctx, t, resource)
		if err := t.reconcileSchema(ctx, &checked, ddl, pending); err != nil {
			return err
		}
	} else if err := t.legacySchema(ctx, resource, schema, qualified, ddl, cols); err != nil {
		return err
	}

	// The batches' Arrow schema is a pure function of the RecordSchema, so the
	// renderers are built here once rather than per batch.
	as := arrowbatch.Schema(schema)
	all := make([]int, len(schema.Fields))
	for i := range all {
		all[i] = i
	}
	tbl := &table{flavor: t.flavor, model: checked, replacementPending: pending, input: as, qualified: qualified, idents: idents, resumable: resumable || mode == filament.WriteAppend, rows: newLoader(as, all), convert: make([]bool, len(types))}
	live, collations, err := t.columnTypes(ctx, resource)
	if err != nil {
		return fmt.Errorf("columns %s: %w", qualified, err)
	}
	// A table that already exists can hold a column in another type than the
	// one picked for it, and MariaDB reports a json column as longtext.
	for i, f := range schema.Fields {
		tbl.convert[i] = loadsAsText(types[i]) || loadsAsText(live[f.Name])
	}
	for _, k := range schema.PrimaryKey {
		for i, f := range schema.Fields {
			if f.Name == k {
				tbl.keyIdx = append(tbl.keyIdx, i)
			}
		}
	}
	if len(tbl.keyIdx) > 0 {
		tbl.prepareMerge(resource, schema.Fields, types, collations)
		tbl.exactKeys = exactKeys(schema.Fields, tbl.keyIdx, live)
	}
	t.tables[resource] = tbl
	return nil
}

// loadsAsText reports a column type that refuses the binary strings LOAD DATA
// reads: json, and MariaDB's uuid and inet types.
func loadsAsText(decl string) bool {
	switch strings.ToLower(strings.TrimSpace(decl)) {
	case "json", "uuid", "inet4", "inet6":
		return true
	}
	return false
}

// Bookkeeping columns of the merge temp table: each row's position in its
// batch and its operation.
const (
	mergeOrd = "`_filament_ord`"
	mergeOp  = "`_filament_op`"
)

// prepareMerge builds the CDC merge's temp table and fold statements. The
// temp table repeats the destination's column types, nullable since a delete
// carries only its key, and each text column's collation, so the window's key
// equality is the primary key's. Without the collation a temp column takes the
// database default, which on MySQL 8 ignores case: keys A and a of a
// utf8mb4_bin table would fold as one.
// MySQL cannot open a temporary table twice in one statement, so each fold
// statement reads it once, through the window that picks each key's last row.
func (tbl *table) prepareMerge(resource string, fields []rowmodel.Field, types []string, collations map[string]string) {
	tbl.mergeTemp = quoteIdent("_filament_" + resource + "_merge")
	defs := make([]string, 0, len(tbl.idents)+2)
	tbl.mergeConvert = make([]bool, len(tbl.idents)+2)
	for i, id := range tbl.idents {
		def := id + " " + types[i]
		if c := collations[fields[i].Name]; c != "" && textType(types[i]) {
			def += " COLLATE " + c
		}
		defs = append(defs, def+" NULL")
		tbl.mergeConvert[i] = loadsAsText(types[i])
	}
	tbl.mask = quoteIdent(sqlfold.MaskName(fields))
	defs = append(defs, tbl.mask+" TEXT NULL", mergeOrd+" INT NOT NULL", mergeOp+" TINYINT NOT NULL")
	tbl.mergeTempSQL = "CREATE TEMPORARY TABLE IF NOT EXISTS " + tbl.mergeTemp + " (" + strings.Join(defs, ", ") + ")"
	tbl.mergeIdents = append(append([]string{}, tbl.idents...), mergeOrd, mergeOp)

	tbl.prepareFold()
}

func (tbl *table) prepareFold() {
	keys := make([]string, len(tbl.keyIdx))
	on := make([]string, len(tbl.keyIdx))
	for n, i := range tbl.keyIdx {
		keys[n] = tbl.idents[i]
		on[n] = "t." + tbl.idents[i] + " = s." + tbl.idents[i]
	}
	cols := strings.Join(tbl.idents, ", ")
	del := strconv.Itoa(int(rowmodel.OpDelete))
	last := func(selected string) string {
		return "(SELECT " + selected + ", " + mergeOp + " FROM (SELECT " + selected + ", " + mergeOp +
			", ROW_NUMBER() OVER (PARTITION BY " + strings.Join(keys, ", ") + " ORDER BY " + mergeOrd + " DESC) AS filament_rn FROM " +
			tbl.mergeTemp + ") AS ranked WHERE filament_rn = 1) AS s"
	}
	tbl.mergeDeleteSQL = "DELETE t FROM " + tbl.qualified + " AS t JOIN " + last(strings.Join(keys, ", ")) +
		" ON " + strings.Join(on, " AND ") + " WHERE s." + mergeOp + " = " + del
	tbl.mergeUpsertSQL = "REPLACE INTO " + tbl.qualified + " (" + cols + ") SELECT " + cols + " FROM " + last(cols) +
		" WHERE s." + mergeOp + " <> " + del
	// mergeDirect stages only the keys to delete, one row each.
	tbl.directDeleteSQL = "DELETE t FROM " + tbl.qualified + " AS t JOIN " + tbl.mergeTemp + " AS s ON " + strings.Join(on, " AND ")
}

// columnTypes returns the data type of each live column of the destination
// table, such as "bigint", and the collation of each text column, by name.
func (t *Sink) columnTypes(ctx context.Context, resource string) (types, collations map[string]string, err error) {
	const q = `SELECT COLUMN_NAME, DATA_TYPE, COALESCE(COLLATION_NAME, '') FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?`
	rows, err := t.db.QueryContext(ctx, q, t.database, resource)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	types, collations = map[string]string{}, map[string]string{}
	for rows.Next() {
		var name, typ, collation string
		if err := rows.Scan(&name, &typ, &collation); err != nil {
			return nil, nil, err
		}
		types[name] = typ
		if collation != "" {
			if !collationName(collation) {
				return nil, nil, fmt.Errorf("column %q has collation %q, which is not a collation name", name, collation)
			}
			collations[name] = collation
		}
	}
	return types, collations, rows.Err()
}

// collationName reports whether s can be spliced into DDL as a collation.
func collationName(s string) bool {
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return s != ""
}

// textType reports whether a column declaration takes a collation.
func textType(decl string) bool {
	name, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(decl)), "(")
	switch strings.TrimSpace(name) {
	case "char", "varchar", "tinytext", "text", "mediumtext", "longtext":
		return true
	}
	return false
}

// columnSet returns the live column names of the destination table.
func (t *Sink) columnSet(ctx context.Context, resource string) (map[string]bool, error) {
	const q = `SELECT COLUMN_NAME FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?`
	rows, err := t.db.QueryContext(ctx, q, t.database, resource)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

func columnDefinition(f rowmodel.Field, typ string) string {
	def := quoteIdent(f.Name) + " " + typ
	if !f.Nullable {
		def += " NOT NULL"
	}
	return def
}

// The input row budget excludes retained columns. Their widths are unknown
// here, so use LOBs for portable non-key additions to the permanent table.
func legacyAddition(fl flavor, model rowmodel.Schema, f rowmodel.Field, def string) string {
	if _, declared := fl.columnTypeFrom(model.Engine, f); f.Length <= 0 || declared || slices.Contains(model.PrimaryKey, f.Name) {
		return def
	}
	switch f.Logical {
	case rowmodel.LogicalString:
		return columnDefinition(f, "longtext")
	case rowmodel.LogicalBytes:
		return columnDefinition(f, "longblob")
	}
	return def
}

func (t *Sink) legacySchema(ctx context.Context, resource string, schema rowmodel.Schema, qualified, ddl string, cols []string) error {
	if _, err := t.db.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("create %s: %w", qualified, err)
	}
	// A resumable table upserts by key and must preserve any partial load from a prior
	// attempt, so it skips the full-snapshot TRUNCATE (kept only when we cannot dedup:
	// a non-resumable table, or a keyless table that re-reads whole on resume).
	mode := t.modeFor(resource)
	if mode == filament.WriteReplace {
		// TRUNCATE before any ADD COLUMN so a NOT NULL add lands on an empty table.
		if _, err := t.db.ExecContext(ctx, "TRUNCATE "+qualified); err != nil {
			return fmt.Errorf("truncate %s: %w", qualified, err)
		}
	}
	// MySQL has no ADD COLUMN IF NOT EXISTS; add only the columns the live table lacks.
	existing, err := t.columnSet(ctx, resource)
	if err != nil {
		return fmt.Errorf("columns %s: %w", qualified, err)
	}
	retained := len(existing)
	for _, f := range schema.Fields {
		if existing[f.Name] {
			retained--
		}
	}
	for i, f := range schema.Fields {
		if existing[f.Name] {
			continue
		}
		def := cols[i]
		if retained > 0 {
			def = legacyAddition(t.flavor, schema, f, def)
		}
		if _, err := t.db.ExecContext(ctx, "ALTER TABLE "+qualified+" ADD COLUMN "+def); err != nil {
			return fmt.Errorf("add column on %s: %w", qualified, err)
		}
	}

	return nil
}
