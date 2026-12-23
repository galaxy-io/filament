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
	directText := false
	if t.evolution != "" {
		if err := t.reconcileSchema(ctx, &checked, ddl); err != nil {
			return err
		}
		// Retained columns belong to the validation model only.
		for i := range types {
			types[i] = checked.Fields[i].Native
		}
	} else {
		if err := t.ensureLegacySchema(ctx, resource, schema, qualified, ddl, cols); err != nil {
			return err
		}
		// Legacy mode never alters an existing column's type, so a
		// pre-existing table can carry types that differ from the desired
		// ones. Binary COPY payloads carry no type information and the
		// server would reinterpret the bytes as the live type, so direct
		// writes into such a table use the text format and let the server
		// cast each value instead. The live types are read here, once,
		// before extraction. External DDL later in the run is not
		// rechecked in legacy mode.
		live, err := t.liveColumnTypes(ctx, qualified)
		if err != nil {
			return err
		}
		names := make([]string, len(schema.Fields))
		for i, f := range schema.Fields {
			names[i] = f.Name
		}
		directText = liveTypesDiffer(names, types, live)
	}

	tbl := &table{
		model:      checked,
		qualified:  qualified,
		idents:     idents,
		types:      types,
		directText: directText,
	}
	if mode == filament.WriteReplace && t.evolution == "" {
		tbl.addColumns = cols
	}
	for _, k := range schema.PrimaryKey {
		for i, f := range schema.Fields {
			if f.Name == k {
				tbl.keyIdx = append(tbl.keyIdx, i)
			}
		}
	}
	if len(tbl.keyIdx) > 0 {
		id := stageID(tbl)
		tbl.temp = pgx.Identifier{"_filament_upsert_" + id}.Sanitize()
		tbl.mergeTemp = pgx.Identifier{"_filament_merge_" + id}.Sanitize()
		tbl.partialTemp = pgx.Identifier{"_filament_partial_" + id}.Sanitize()
		tbl.tempSQL = tempTableSQL(tbl.temp, idents, types, true)
		tbl.upsertSQL = upsertSQL(tbl)
		tbl.mergeTempSQL = mergeTempSQL(tbl.mergeTemp, idents, types)
		tbl.mergeSQL = mergeSQL(tbl)
	}
	t.installTable(resource, tbl, schema)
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
// persisted cursor).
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
		tbl.qualified, cols, strings.Join(keys, ", "), cols, tbl.temp, strings.Join(keys, ", "), strings.Join(keys, ", "))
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

// mergeSQL folds the merge temp table into the destination. The last row per
// key decides: a delete removes the key, anything else inserts it or updates
// it by primary key. The DELETE runs as its own statement before the upsert,
// so the upsert sees its effect. Inside one statement, as a data-modifying
// WITH, it would not: a batch that deletes one row and inserts another with
// the same value of a unique non-key column would fail on the deleted row. The
// two statements go in one string, one round trip in the caller's transaction.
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
	q := fmt.Sprintf("DELETE FROM %s AS t USING %s WHERE %s AND s._op = %s; "+
		"INSERT INTO %s (%s) SELECT %s FROM %s WHERE s._op <> %s ON CONFLICT (%s) DO ",
		tbl.qualified, last(keyList), strings.Join(match, " AND "), del,
		tbl.qualified, cols, cols, last(cols), del, keyList)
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

// liveColumnTypes returns the type of each live column of the destination
// table, spelled the way format_type renders it.
func (t *Sink) liveColumnTypes(ctx context.Context, qualified string) (map[string]string, error) {
	query := t.pool.Query
	if t.session.active != nil {
		query = t.session.active.tx.Query
	}
	rows, err := query(ctx, `SELECT attname, pg_catalog.format_type(atttypid, atttypmod)
 FROM pg_catalog.pg_attribute
 WHERE attrelid = $1::text::regclass AND attnum > 0 AND NOT attisdropped`, qualified)
	if err != nil {
		return nil, fmt.Errorf("read live column types on %s: %w", qualified, err)
	}
	defer rows.Close()
	live := map[string]string{}
	for rows.Next() {
		var name, typ string
		if err := rows.Scan(&name, &typ); err != nil {
			return nil, fmt.Errorf("read live column types on %s: %w", qualified, err)
		}
		live[name] = typ
	}
	return live, rows.Err()
}

// liveTypesDiffer reports whether any desired column's live type differs from
// the desired type. Spellings are normalized first, so aliases of the same
// type still count as a match. A missing live column counts as a difference.
func liveTypesDiffer(names, desired []string, live map[string]string) bool {
	for i, name := range names {
		typ, ok := live[name]
		if !ok || canonicalType(typ) != canonicalType(desired[i]) {
			return true
		}
	}
	return false
}

// canonicalType folds the spellings format_type renders back to the spellings
// a desired type may carry, including bounded character types.
func canonicalType(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	switch {
	case strings.HasPrefix(s, "character varying"):
		s = "varchar" + strings.TrimPrefix(s, "character varying")
	case strings.HasPrefix(s, "character"):
		s = "bpchar" + strings.TrimPrefix(s, "character")
	case strings.HasPrefix(s, "char("), s == "char":
		s = "bpchar" + strings.TrimPrefix(s, "char")
	}
	return normalizeType(s)
}
