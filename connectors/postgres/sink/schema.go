package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

func epochMode(mode filament.WriteMode) bool {
	return mode == filament.WriteAppend || mode == filament.WriteMerge || mode == filament.WriteUpsert
}

// EnsureSchema creates resource's typed table from schema (Postgres column types, NOT
// NULL, primary key) without discarding existing rows, and prepares the
// resource's COPY and fold statements. A pre-existing table gains any new columns
// (ADD COLUMN IF NOT EXISTS) in legacy mode. With a schema policy enabled, the
// entire diff is checked before transactional DDL.
func (t *Sink) EnsureSchema(ctx context.Context, resource string, schema rowmodel.Schema) error {
	if t.transactionalWrites || t.modeFor(resource) == filament.WriteReplace {
		t.writeMu.Lock()
		defer t.writeMu.Unlock()

		if r := t.replacements.tables[resource]; r != nil && r.stage != "" {
			return fmt.Errorf("postgres sink: cannot re-prepare %q after staging replacement rows", resource)
		}
	}
	if t.transactionalWrites && !epochMode(t.modeFor(resource)) {
		return filament.ErrEpochMismatch
	}
	if t.pool == nil {
		return fmt.Errorf("postgres sink: ensure schema before open")
	}
	qualified := pgx.Identifier{t.schema, resource}.Sanitize()
	checked, builtin, err := t.prepareColumnTypes(ctx, resource, schema)
	if err != nil {
		return err
	}

	cols := make([]string, len(schema.Fields)) // "name" type [NOT NULL] for DDL
	idents := make([]string, len(schema.Fields))
	types := make([]string, len(schema.Fields))
	for i, f := range schema.Fields {
		idents[i] = pgx.Identifier{f.Name}.Sanitize()
		types[i] = columnType(f, builtin[f.Native])
		if t.evolution != "" {
			types[i] = checked.Fields[i].Native
		}
		cols[i] = idents[i] + " " + types[i]
		if !f.Nullable {
			cols[i] += " NOT NULL"
		}
	}
	ddl := "CREATE TABLE IF NOT EXISTS " + qualified + " (\n\t" + strings.Join(cols, ",\n\t")
	if len(schema.PrimaryKey) > 0 {
		pk := make([]string, len(schema.PrimaryKey))
		for i, c := range schema.PrimaryKey {
			pk[i] = pgx.Identifier{c}.Sanitize()
		}
		ddl += ",\n\tPRIMARY KEY (" + strings.Join(pk, ", ") + ")"
	}
	ddl += "\n)"
	mode := t.modeFor(resource)
	if t.evolution != "" {
		if err := t.reconcileSchema(ctx, &checked, ddl); err != nil {
			return err
		}
		// Retained columns belong to the validation model only.
		for i := range types {
			types[i] = checked.Fields[i].Native
		}
	} else if err := t.ensureLegacySchema(ctx, resource, schema, qualified, ddl, cols); err != nil {
		return err
	}

	destTypes, err := t.directTypes(ctx, resource, schema, types)
	if err != nil {
		return err
	}

	tbl := &table{
		model:     checked,
		qualified: qualified,
		idents:    idents,
		types:     types,
		destTypes: destTypes,
	}
	if mode == filament.WriteReplace && t.evolution == "" {
		tbl.addColumns = cols
	}
	if err := t.prepareMergeFold(ctx, resource, schema, tbl, idents, types); err != nil {
		return err
	}
	t.installTable(resource, tbl, schema)
	return nil
}

// prepareMergeFold wires the key-based folds for a table with a primary
// key: the temp tables and their SQL, plus the merge casts in legacy
// mode. Keyless tables need none of it.
func (t *Sink) prepareMergeFold(ctx context.Context, resource string, schema rowmodel.Schema, tbl *table, idents, types []string) error {
	for _, k := range schema.PrimaryKey {
		for i, f := range schema.Fields {
			if f.Name == k {
				tbl.keyIdx = append(tbl.keyIdx, i)
			}
		}
	}
	if len(tbl.keyIdx) == 0 {
		return nil
	}
	if t.evolution == "" {
		casts, err := t.destinationCasts(ctx, resource, schema.Fields, types)
		if err != nil {
			return err
		}
		tbl.castTo = casts
	}
	id := stageID(tbl)
	tbl.temp = pgx.Identifier{"_filament_upsert_" + id}.Sanitize()
	tbl.mergeTemp = pgx.Identifier{"_filament_merge_" + id}.Sanitize()
	tbl.partialTemp = pgx.Identifier{"_filament_partial_" + id}.Sanitize()
	tbl.tempSQL = tempTableSQL(tbl.temp, idents, types, true)
	tbl.upsertSQL = upsertSQL(tbl)
	tbl.mergeTempSQL = mergeTempSQL(tbl.mergeTemp, idents, types)
	tbl.mergeSQL = mergeSQL(tbl)
	return nil
}

// engine is the source engine whose native type spellings this sink reuses.
const engine = "postgres"

// builtinTypes reports which of a same-engine schema's native type spellings
// are Postgres built-ins (pg_catalog, arrays included). Only those keep their
// spelling in the destination; a user-defined type — an enum, a domain, an
// extension type — exists only in the source database, so its column lands as
// text.
func (t *Sink) builtinTypes(ctx context.Context, schema rowmodel.Schema) (map[string]bool, error) {
	natives := make([]string, 0, len(schema.Fields))
	for _, f := range schema.Fields {
		if f.Native != "" {
			natives = append(natives, f.Native)
		}
	}
	const q = `SELECT t, coalesce((SELECT typnamespace = 'pg_catalog'::regnamespace FROM pg_type WHERE oid = to_regtype(t)), false)
FROM unnest($1::text[]) AS t`
	query := t.pool.Query
	if t.session.active != nil {
		query = t.session.active.tx.Query
	}
	rows, err := query(ctx, q, natives)
	if err != nil {
		return nil, fmt.Errorf("resolve types: %w", err)
	}
	defer rows.Close()
	builtin := make(map[string]bool, len(natives))
	for rows.Next() {
		var native string
		var ok bool
		if err := rows.Scan(&native, &ok); err != nil {
			return nil, fmt.Errorf("resolve types: %w", err)
		}
		builtin[native] = ok
	}
	return builtin, rows.Err()
}

// columnType picks a destination column type: the source's own spelling for a
// built-in type on the same engine (keepNative), else a portable mapping from
// the logical type.
func columnType(f rowmodel.Field, keepNative bool) string {
	if keepNative && f.Native != "" {
		return f.Native
	}
	if f.Logical == rowmodel.LogicalString && f.Length > 0 {
		return "varchar(" + strconv.Itoa(f.Length) + ")"
	}
	if f.Resolution > 1 {
		digits := 6
		for tick := f.Resolution; tick > 1 && digits > 0; tick /= 10 {
			if tick%10 != 0 {
				digits = 6
				break
			}
			digits--
		}
		suffix := "(" + strconv.Itoa(digits) + ")"
		switch f.Logical {
		case rowmodel.LogicalTime:
			return "time" + suffix
		case rowmodel.LogicalTimestamp:
			return "timestamp" + suffix
		case rowmodel.LogicalTimestampTZ:
			return "timestamptz" + suffix
		}
	}
	switch f.Logical {
	case rowmodel.LogicalBool:
		return "boolean"
	case rowmodel.LogicalInt16:
		return "smallint"
	case rowmodel.LogicalInt32:
		return "integer"
	case rowmodel.LogicalInt64:
		return "bigint"
	case rowmodel.LogicalFloat32:
		return "real"
	case rowmodel.LogicalFloat64:
		return "double precision"
	case rowmodel.LogicalDecimal:
		if f.Precision > 0 {
			return fmt.Sprintf("numeric(%d,%d)", f.Precision, f.Scale)
		}
		return "numeric"
	case rowmodel.LogicalBytes:
		return "bytea"
	case rowmodel.LogicalDate:
		return "date"
	case rowmodel.LogicalTime:
		return "time"
	case rowmodel.LogicalTimestamp:
		return "timestamp"
	case rowmodel.LogicalTimestampTZ:
		return "timestamptz"
	case rowmodel.LogicalJSON:
		return "jsonb"
	case rowmodel.LogicalUUID:
		return "uuid"
	default:
		return "text"
	}
}

// destinationCasts returns, per column in fields order, the destination type
// to cast staged values to, or "" when a staged value lands as-is. A cast is
// needed only for a user-defined destination type - an enum, a domain, an
// extension type - where Postgres has no assignment cast from the staged
// form to it, so the fold fails with 42804. A pg_catalog built-in
// (varchar, numeric, timestamptz) takes the staged value through its
// assignment cast, and the same type under another spelling needs none.
// A domain whose base type does take the staged value by assignment -
// text into a domain over varchar(n), for example - keeps the uncast
// assignment path, so an over-length value errors like assignment or COPY
// would instead of being silently truncated by the explicit cast.
// Only the legacy path needs this: a schema policy blocks user-defined
// native types before any write, so a destination under one can only hold
// them in legacy mode.
func (t *Sink) destinationCasts(ctx context.Context, resource string, fields []rowmodel.Field, staged []string) ([]string, error) {
	// baseOID is the destination type's assignment target: the base type
	// for a domain, unwrapped one level. checkOID unwraps one level
	// further, to the element type for an array, so a domain over varchar
	// and an array of enums both resolve to the type the staged value is
	// actually assigned to - but only when the staged value is an array
	// itself. A scalar staged value against an array destination checks
	// baseOID: a domain over text[] would otherwise unwrap to text and
	// look assignment-compatible while the merge still fails with 42804.
	const q = `SELECT a.attname, pg_catalog.format_type(a.atttypid, a.atttypmod),
		t.typnamespace = 'pg_catalog'::regnamespace,
		tn.nspname,
		bt.oid,
		COALESCE(NULLIF(et.typbasetype, 0), et.oid)
		FROM pg_catalog.pg_attribute a
		JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_catalog.pg_type t ON t.oid = a.atttypid
		JOIN pg_catalog.pg_namespace tn ON tn.oid = t.typnamespace
		JOIN pg_catalog.pg_type bt ON bt.oid = CASE WHEN t.typtype = 'd' THEN t.typbasetype ELSE t.oid END
		JOIN pg_catalog.pg_type et ON et.oid = CASE WHEN bt.typelem <> 0 THEN bt.typelem ELSE bt.oid END
		WHERE n.nspname = $1 AND c.relname = $2 AND a.attnum > 0 AND NOT a.attisdropped`
	query := t.pool.Query
	if t.session.active != nil {
		query = t.session.active.tx.Query
	}
	rows, err := query(ctx, q, t.schema, resource)
	if err != nil {
		return nil, fmt.Errorf("resolve destination types: %w", err)
	}
	defer rows.Close()
	type destType struct {
		typ      string
		builtin  bool
		schema   string
		baseOID  uint32
		checkOID uint32
	}
	byName := make(map[string]destType)
	for rows.Next() {
		var name string
		var d destType
		if err := rows.Scan(&name, &d.typ, &d.builtin, &d.schema, &d.baseOID, &d.checkOID); err != nil {
			return nil, fmt.Errorf("resolve destination types: %w", err)
		}
		byName[name] = d
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("resolve destination types: %w", err)
	}
	casts := make([]string, len(fields))
	for i, f := range fields {
		d, ok := byName[f.Name]
		if !ok || d.builtin {
			continue
		}
		assignable, err := t.assignmentCastExists(ctx, staged[i], d.baseOID, d.checkOID)
		if err != nil {
			return nil, err
		}
		casts[i] = castFor(staged[i], qualifyCastTarget(d.schema, d.typ), d.builtin, assignable)
	}
	return casts, nil
}

// directTypes returns the destination column types a direct COPY renders
// for: the reconciled types under schema evolution, the catalog types in
// legacy mode.
func (t *Sink) directTypes(ctx context.Context, resource string, schema rowmodel.Schema, staged []string) ([]string, error) {
	if t.evolution != "" {
		return staged, nil
	}
	return t.destinationTypes(ctx, resource, schema.Fields, staged)
}

// destinationTypes returns, per column in fields order, the destination
// table's actual column types: the catalog spelling for columns that
// already exist, the staged type for columns the DDL just added. Direct
// COPYs land in the destination table, so the copier must render for these
// types, not the staged ones: binary COPY of a text "5" into a pos_int
// (integer domain) column fails with 08P01, while the text form lands.
// A user-defined type is returned schema-qualified: format_type omits the
// schema when the type is visible on the search_path, so an enum named
// jsonb in an app schema would come back as plain "jsonb" and the copier
// would pick the built-in jsonb binary renderer for it. Qualified, it
// matches no built-in spelling and rides the text format. Built-in
// spellings stay unqualified so built-in binary COPY still works.
func (t *Sink) destinationTypes(ctx context.Context, resource string, fields []rowmodel.Field, staged []string) ([]string, error) {
	const q = `SELECT a.attname, pg_catalog.format_type(a.atttypid, a.atttypmod),
		ty.typnamespace = 'pg_catalog'::regnamespace, tn.nspname
		FROM pg_catalog.pg_attribute a
		JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_catalog.pg_type ty ON ty.oid = a.atttypid
		JOIN pg_catalog.pg_namespace tn ON tn.oid = ty.typnamespace
		WHERE n.nspname = $1 AND c.relname = $2 AND a.attnum > 0 AND NOT a.attisdropped`
	query := t.pool.Query
	if t.session.active != nil {
		query = t.session.active.tx.Query
	}
	rows, err := query(ctx, q, t.schema, resource)
	if err != nil {
		return nil, fmt.Errorf("resolve destination types: %w", err)
	}
	defer rows.Close()
	byName := make(map[string]string)
	for rows.Next() {
		var name, typ, typeSchema string
		var builtin bool
		if err := rows.Scan(&name, &typ, &builtin, &typeSchema); err != nil {
			return nil, fmt.Errorf("resolve destination types: %w", err)
		}
		if !builtin {
			typ = qualifyCastTarget(typeSchema, typ)
		}
		byName[name] = typ
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("resolve destination types: %w", err)
	}
	types := make([]string, len(fields))
	for i, f := range fields {
		if typ, ok := byName[f.Name]; ok {
			types[i] = typ
		} else {
			types[i] = staged[i]
		}
	}
	return types, nil
}

// assignmentCastExists reports whether a staged value of the given type
// lands in the destination type by assignment: either it is the same type,
// or pg_cast holds an assignment or implicit cast from it. The check runs
// against the destination's unwrapped base type, so a domain over varchar
// answers for its base type. Element types are compared only when the
// staged value is itself an array: pg_cast holds no array-to-array rows,
// array casts are derived from the element cast. A scalar staged value
// against an array destination must check the array type itself, or a
// domain over text[] would look assignment-compatible (its element is
// text) while the merge still fails with 42804.
func (t *Sink) assignmentCastExists(ctx context.Context, staged string, baseOID, elemOID uint32) (bool, error) {
	checkType, checkOID := assignmentCheck(staged, baseOID, elemOID)
	const q = `SELECT COALESCE(to_regtype($1) = $2::oid, false) OR EXISTS (
		SELECT 1 FROM pg_catalog.pg_cast
		WHERE castsource = to_regtype($1) AND casttarget = $2::oid AND castcontext IN ('a', 'i')
	)`
	query := t.pool.QueryRow
	if t.session.active != nil {
		query = t.session.active.tx.QueryRow
	}
	var ok bool
	if err := query(ctx, q, checkType, checkOID).Scan(&ok); err != nil {
		return false, fmt.Errorf("resolve assignment cast: %w", err)
	}
	return ok, nil
}

// assignmentCheck picks the type the assignment-cast check runs against:
// the element type when the staged value is an array, the destination base
// type otherwise. Kept separate so the choice is unit-testable without a
// database.
func assignmentCheck(staged string, baseOID, elemOID uint32) (string, uint32) {
	if strings.HasSuffix(staged, "[]") {
		return stagedElementType(staged), elemOID
	}
	return staged, baseOID
}

// stagedElementType strips the array suffix from a staged column type, so
// the assignment-cast check compares element types.
func stagedElementType(staged string) string {
	for strings.HasSuffix(staged, "[]") {
		staged = strings.TrimSuffix(staged, "[]")
	}
	return staged
}

// qualifyCastTarget builds the schema-qualified CAST target for a
// user-defined destination type from its schema and the format_type
// spelling, keeping any array suffix and type modifier. The schema comes
// from pg_type, not from format_type: format_type qualifies only when the
// type is not visible on the current search_path, and the merge runs under
// a different one, so an unqualified name could resolve to the staging
// temp table's row type instead of the destination type. The name is read
// from the formatted spelling with quote-aware scanning: a quoted name may
// contain dots or parentheses, so splitting on '.' or '(' would cut it in
// half ("order.status" became "status", and an array type's own name
// "_mood" would stand in for the element type "mood").
func qualifyCastTarget(schema, formatted string) string {
	arrays := ""
	for strings.HasSuffix(formatted, "[]") {
		arrays += "[]"
		formatted = strings.TrimSuffix(formatted, "[]")
	}
	// Scan for the last '.' and the first '(' outside double quotes.
	// Inside quotes, "" is an escaped quote, not a terminator.
	nameStart, nameEnd := 0, len(formatted)
	inQuotes := false
	for i := 0; i < len(formatted); i++ {
		c := formatted[i]
		if inQuotes {
			if c == '"' {
				if i+1 < len(formatted) && formatted[i+1] == '"' {
					i++
				} else {
					inQuotes = false
				}
			}
			continue
		}
		switch c {
		case '"':
			inQuotes = true
		case '.':
			nameStart = i + 1
		case '(':
			nameEnd = i
			i = len(formatted)
		}
	}
	name := formatted[nameStart:nameEnd]
	// Unquote the name spelling: strip surrounding quotes, un-double
	// embedded quotes.
	if len(name) >= 2 && name[0] == '"' && name[len(name)-1] == '"' {
		name = strings.ReplaceAll(name[1:len(name)-1], `""`, `"`)
	}
	modifier := formatted[nameEnd:]
	return pgx.Identifier{schema, name}.Sanitize() + modifier + arrays
}

// castFor reports the destination type to cast a staged value of staged type
// to, or "" when the value lands as-is. The destination type is already
// schema-qualified by the caller.
func castFor(staged, dest string, builtin, assignable bool) string {
	if dest == "" || builtin || assignable || baseType(dest) == baseType(staged) {
		return ""
	}
	return dest
}

// Temp tables survive pool reuse. Include the destination and ordered COPY
// layout so a schema change cannot reuse stale columns. The fixed-width ID
// leaves room for each stage prefix within PostgreSQL's 63-byte limit.
func stageID(tbl *table) string {
	h := sha256.New()
	h.Write([]byte(tbl.qualified))
	for i, name := range tbl.idents {
		_, _ = fmt.Fprintf(h, "\x00%s\x00%s", name, tbl.types[i])
	}
	return fmt.Sprintf("%x", h.Sum(nil)[:16])
}

// tempTableSQL creates the per-connection scratch table a key-based fold loads
// into: the given columns, nullable, plus _ord (row order within the batch) when
// ordered. It is emptied before every load; a merge folds several runs through
// it inside one transaction.
func tempTableSQL(name string, idents, types []string, ordered bool) string {
	cols := make([]string, len(idents), len(idents)+1)
	for i := range idents {
		cols[i] = idents[i] + " " + types[i]
	}
	if ordered {
		cols = append(cols, "_ord integer")
	}
	return "CREATE TEMP TABLE IF NOT EXISTS " + name + " (" + strings.Join(cols, ", ") + "); TRUNCATE " + name
}

// upsertSQL folds the temp table into the destination: the last row per key wins
// within the batch, then INSERT … ON CONFLICT DO UPDATE by primary key makes the
// write idempotent (an at-least-once resume re-delivers rows past the last
// persisted cursor). A staged column whose destination type is user-defined
// and takes no assignment cast is cast to it in the SELECT list, so enum
// and domain columns fold instead of failing with 42804. A destination
// that takes the staged value by assignment keeps the uncast path, so an
// over-length value errors instead of being silently truncated.
func upsertSQL(tbl *table) string {
	keys := pick(tbl.idents, tbl.keyIdx)
	keySet := map[string]bool{}
	for _, k := range keys {
		keySet[k] = true
	}
	var sets []string
	for _, id := range tbl.idents {
		if !keySet[id] {
			sets = append(sets, id+" = excluded."+id)
		}
	}
	cols := strings.Join(tbl.idents, ", ")
	q := fmt.Sprintf("INSERT INTO %s (%s) SELECT DISTINCT ON (%s) %s FROM %s ORDER BY %s, _ord DESC ON CONFLICT (%s) DO ",
		tbl.qualified, cols, strings.Join(keys, ", "), strings.Join(tbl.castSelects(nil), ", "), tbl.temp, strings.Join(keys, ", "), strings.Join(keys, ", "))
	if len(sets) == 0 {
		return q + "NOTHING"
	}
	return q + "UPDATE SET " + strings.Join(sets, ", ")
}

// mergeTempSQL creates the merge fold's temp table: the destination's
// columns, nullable since a delete carries only its key, then each row's
// position and operation.
func mergeTempSQL(name string, idents, types []string) string {
	cols := make([]string, len(idents), len(idents)+2)
	for i := range idents {
		cols[i] = idents[i] + " " + types[i]
	}
	cols = append(cols, "_ord integer", "_op smallint")
	return "CREATE TEMP TABLE IF NOT EXISTS " + name + " (" + strings.Join(cols, ", ") + "); TRUNCATE " + name
}

// castSelects returns the SELECT-list expressions for the given column
// positions (all columns when idx is nil), casting each staged column to
// its destination type where castTo says one is needed. The cast keeps the
// column name, so DISTINCT ON and ORDER BY still refer to it by name.
func (tbl *table) castSelects(idx []int) []string {
	if idx == nil {
		idx = make([]int, len(tbl.idents))
		for i := range idx {
			idx[i] = i
		}
	}
	selects := make([]string, len(idx))
	for n, i := range idx {
		selects[n] = tbl.idents[i]
		if i < len(tbl.castTo) && tbl.castTo[i] != "" {
			selects[n] = "CAST(" + tbl.idents[i] + " AS " + tbl.castTo[i] + ")"
		}
	}
	return selects
}

// mergeSelects returns the merge fold's inner and outer SELECT lists. Key
// casts run in the inner DISTINCT ON select, where matching and
// deduplication need the destination type. Non-key casts run in the outer
// INSERT SELECT, after the _op filter has removed delete rows: a delete
// carries NULL for its non-key columns, and casting that NULL to a
// NOT NULL domain in the inner select would fail the whole merge before
// the delete row is filtered out.
func (tbl *table) mergeSelects() (inner, outer []string) {
	key := make([]bool, len(tbl.idents))
	for _, i := range tbl.keyIdx {
		key[i] = true
	}
	inner = make([]string, len(tbl.idents))
	outer = make([]string, len(tbl.idents))
	for i, id := range tbl.idents {
		inner[i], outer[i] = id, id
		if i >= len(tbl.castTo) || tbl.castTo[i] == "" {
			continue
		}
		if key[i] {
			inner[i] = "CAST(" + id + " AS " + tbl.castTo[i] + ")"
		} else {
			outer[i] = "CAST(" + id + " AS " + tbl.castTo[i] + ")"
		}
	}
	return inner, outer
}

// mergeSQL folds the merge temp table into the destination. The last row per
// key decides: a delete removes the key, anything else inserts it or updates
// it by primary key. The DELETE runs as its own statement before the upsert,
// so the upsert sees its effect. Inside one statement, as a data-modifying
// WITH, it would not: a batch that deletes one row and inserts another with
// the same value of a unique non-key column would fail on the deleted row. The
// two statements go in one string, one round trip in the caller's transaction.
// Staged columns whose destination type is user-defined and takes no
// assignment cast are cast to it, so an enum or domain column folds and an
// enum or domain primary key deletes instead of failing with 42804 or
// comparing across types. Key casts run in the inner selects; non-key
// casts run in the outer INSERT SELECT, after delete rows are filtered,
// so a delete carrying NULL non-key values never casts them (see
// mergeSelects).
func mergeSQL(tbl *table) string { return mergeFrom(tbl, tbl.mergeTemp) }

func mergeFrom(tbl *table, stage string) string {
	keys := pick(tbl.idents, tbl.keyIdx)
	keySet := map[string]bool{}
	match := make([]string, len(keys))
	for i, k := range keys {
		keySet[k] = true
		match[i] = "t." + k + " = s." + k
	}
	var sets []string
	for _, id := range tbl.idents {
		if !keySet[id] {
			sets = append(sets, id+" = excluded."+id)
		}
	}
	cols, keyList := strings.Join(tbl.idents, ", "), strings.Join(keys, ", ")
	del := strconv.Itoa(int(rowmodel.OpDelete))
	last := func(selected string) string {
		return fmt.Sprintf("(SELECT DISTINCT ON (%s) %s, _op FROM %s ORDER BY %s, _ord DESC) AS s", keyList, selected, stage, keyList)
	}
	inner, outer := tbl.mergeSelects()
	q := fmt.Sprintf("DELETE FROM %s AS t USING %s WHERE %s AND s._op = %s; "+
		"INSERT INTO %s (%s) SELECT %s FROM %s WHERE s._op <> %s ON CONFLICT (%s) DO ",
		tbl.qualified, last(strings.Join(tbl.castSelects(tbl.keyIdx), ", ")), strings.Join(match, " AND "), del,
		tbl.qualified, cols, strings.Join(outer, ", "), last(strings.Join(inner, ", ")), del, keyList)
	if len(sets) == 0 {
		return q + "NOTHING"
	}
	return q + "UPDATE SET " + strings.Join(sets, ", ")
}

func pick[T any](all []T, idx []int) []T {
	out := make([]T, len(idx))
	for n, i := range idx {
		out[n] = all[i]
	}
	return out
}

func (t *Sink) installTable(resource string, tbl *table, model rowmodel.Schema) {
	t.tablesMu.Lock()
	defer t.tablesMu.Unlock()
	if t.evolution != "" {
		tbl.input = arrowbatch.Schema(model)
	}
	if t.transactionalWrites && t.session.active != nil {
		epoch := t.session.active
		if epoch.previousTables == nil {
			epoch.previousTables = map[string]*table{}
		}
		if _, saved := epoch.previousTables[resource]; !saved {
			epoch.previousTables[resource] = t.tables[resource]
		}
	}
	if t.modeFor(resource) == filament.WriteReplace {
		t.replacements.tables[resource] = &replacement{target: tbl}
	}
	t.tables[resource] = tbl
}

func (t *Sink) prepareColumnTypes(ctx context.Context, resource string, model rowmodel.Schema) (rowmodel.Schema, map[string]bool, error) {
	if t.evolution != "" {
		checked, err := physicalSchema(resource, model)
		return checked, nil, err
	}
	if model.Engine == engine {
		builtin, err := t.builtinTypes(ctx, model)
		return rowmodel.Schema{}, builtin, err
	}
	return rowmodel.Schema{}, nil, nil
}

// ensureLegacySchema preserves additive DDL when no evolution policy is set.
func (t *Sink) ensureLegacySchema(ctx context.Context, resource string, schema rowmodel.Schema, qualified, ddl string, cols []string) error {
	// Within write epochs, inferred columns must be installed atomically with
	// the first batch, using the active epoch transaction (and its connection).
	exec := t.pool.Exec
	if t.transactionalWrites && t.session.active != nil {
		exec = t.session.active.tx.Exec
	}
	if _, err := exec(ctx, ddl); err != nil {
		return fmt.Errorf("create %s: %w", qualified, err)
	}
	// Replacement columns are added at publication after the transactional truncate.
	if t.modeFor(resource) == filament.WriteReplace {
		return nil
	}
	if t.transactionalWrites && t.transformedWrite {
		if err := t.checkTransformColumns(ctx, resource, qualified, schema); err != nil {
			return err
		}
	}
	for i := range schema.Fields {
		if _, err := exec(ctx, "ALTER TABLE "+qualified+" ADD COLUMN IF NOT EXISTS "+cols[i]); err != nil {
			var pgErr *pgconn.PgError
			if t.transactionalWrites && t.transformedWrite && errors.As(err, &pgErr) && pgErr.Code == "23502" {
				return blocked(resource, fmt.Sprintf("cannot add required transform column %q to existing rows. Migrate the destination schema before resuming", schema.Fields[i].Name))
			}
			return fmt.Errorf("add column on %s: %w", qualified, err)
		}
	}

	return nil
}

// COPY can omit a required column only if PostgreSQL supplies its value.
// Check before adding replacement columns so a rename cannot partially migrate the table.
func (t *Sink) checkTransformColumns(ctx context.Context, resource, qualified string, model rowmodel.Schema) error {
	query := t.pool.QueryRow
	if t.session.active != nil {
		query = t.session.active.tx.QueryRow
	}
	names := make([]string, len(model.Fields))
	for i, f := range model.Fields {
		names[i] = f.Name
	}
	var missing string
	err := query(ctx, `SELECT attname FROM pg_catalog.pg_attribute
 WHERE attrelid = $1::text::regclass AND attnum > 0 AND NOT attisdropped
 AND attnotnull AND NOT atthasdef AND attidentity = '' AND attgenerated = ''
 AND NOT (attname::text = ANY($2::text[])) ORDER BY attnum LIMIT 1`, qualified, names).Scan(&missing)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check required columns on %s: %w", qualified, err)
	}
	return blocked(resource, fmt.Sprintf("transform output omits required destination column %q. Restore the column or migrate the destination schema before resuming", missing))
}
