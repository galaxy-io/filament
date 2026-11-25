package postgres

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/rowmodel"
)

const defaultIncrementalLookbackSeconds = 300

// PlanIncremental builds a single compound watermark per table. The source
// cursor is followed by the complete primary key so equal cursor values are
// deterministic and cannot skip rows at a batch boundary. A configured start
// value replaces the first run's backfill with a read of the rows after it.
func (s *Source) PlanIncremental(ctx context.Context, resources []string, prev map[string]filament.Checkpoint, cursors map[string]filament.ResourceCursorConfig) (map[string]filament.Checkpoint, error) {
	if s.cursorColumns == nil {
		s.cursorColumns = map[string]string{}
	}
	if s.cursorLookbacks == nil {
		s.cursorLookbacks = map[string]int{}
	}
	if s.cursorExprs == nil {
		s.cursorExprs = map[string]string{}
	}
	if err := s.configureCursors(resources, cursors); err != nil {
		return nil, err
	}
	plan := make(map[string]filament.Checkpoint, len(resources))
	for _, table := range resources {
		pks, err := s.lookupPrimaryKey(ctx, s.schema, table)
		if err != nil {
			return nil, fmt.Errorf("incremental %q primary key: %w", table, err)
		}
		if len(pks) == 0 {
			return nil, fmt.Errorf("incremental %q requires a primary key", table)
		}
		qualified := pgx.Identifier{s.schema, table}.Sanitize()
		cursor, err := s.incrementalCursor(ctx, table, qualified)
		if err != nil {
			return nil, err
		}
		if err := checkKeyNames(append([]pkColumn{cursor}, pks...)); err != nil {
			return nil, fmt.Errorf("incremental %q: %w", table, err)
		}
		lookback := int(cursors[table].LookbackSeconds)
		switch {
		case !isTimestampType(cursor.typ) && lookback > 0:
			return nil, fmt.Errorf("incremental %q lookback requires a timestamp cursor, got %q", table, cursor.typ)
		case isTimestampType(cursor.typ) && lookback == 0:
			lookback = defaultIncrementalLookbackSeconds
		}
		s.cursorLookbacks[table] = lookback
		start := ""
		if raw := strings.TrimSpace(cursors[table].Start); raw != "" {
			if start, err = s.normalizeStart(ctx, cursor, raw); err != nil {
				return nil, fmt.Errorf("incremental %q: %w", table, err)
			}
		}
		cols := append([]string{cursor.name}, pkNames(pks)...)
		types := append([]string{cursor.typ}, pkTypes(pks)...)
		if reused, ok := reusePlan(table, prev[table], cols, types, start); ok {
			plan[table] = reused
			continue
		}
		if start != "" {
			plan[table] = checkpoint.KeysetCheckpoint{
				Mode: checkpoint.ModeIncremental, Cols: cols, Types: types,
				Shards: []checkpoint.KeysetShard{{}},
				Meta:   map[string]string{metaCursorStart: start},
			}.ToCheckpoint(table)
			continue
		}
		high, err := s.incrementalHigh(ctx, s.pool, qualified, append([]pkColumn{cursor}, pks...))
		if err != nil {
			return nil, fmt.Errorf("incremental %q initial watermark: %w", table, err)
		}
		backfill, err := s.planKeyset(ctx, table, pks)
		if err != nil {
			return nil, fmt.Errorf("incremental %q backfill plan: %w", table, err)
		}
		backfill = checkpoint.AsIncrementalBackfill(backfill, cols, types, high, s.cursorLookbacks[table])
		plan[table] = backfill.ToCheckpoint(table)
	}
	return plan, nil
}

// configureCursors applies this plan's cursor configuration to each planned
// resource. A resource without a field or expression in cursors selects its
// cursor afresh rather than keep one an earlier call set.
func (s *Source) configureCursors(resources []string, cursors map[string]filament.ResourceCursorConfig) error {
	for _, resource := range resources {
		config := cursors[resource]
		expr := strings.TrimSpace(config.Expression)
		if config.Field != "" && expr != "" {
			return fmt.Errorf("incremental %q takes a cursor field or an expression, not both", resource)
		}
		if config.LookbackSeconds < 0 {
			return fmt.Errorf("incremental %q lookback must be non-negative", resource)
		}
		if config.Field != "" {
			s.cursorColumns[resource] = config.Field
		} else {
			delete(s.cursorColumns, resource)
		}
		s.cursorExprs[resource] = expr
	}
	return nil
}

// reusePlan keeps the previous plan when it follows the same cursor and start
// value: a watermark, or a backfill still in progress.
func reusePlan(table string, prev filament.Checkpoint, cols, types []string, start string) (filament.Checkpoint, bool) {
	old, ok := checkpoint.ParseKeyset(prev)
	if !ok {
		return nil, false
	}
	// A changed start value resets the watermark, as a changed cursor does.
	if old.Mode == checkpoint.ModeIncremental && slices.Equal(old.Cols, cols) &&
		slices.Equal(old.Types, types) && len(old.Shards) == 1 && old.Meta[metaCursorStart] == start {
		return old.ToCheckpoint(table), true
	}
	if old.Mode == checkpoint.ModeIncrementalBackfill && start == "" {
		if promoted, valid := checkpoint.PromoteIncrementalBackfill(prev); valid {
			target, _ := checkpoint.ParseKeyset(promoted)
			if slices.Equal(target.Cols, cols) && slices.Equal(target.Types, types) && len(old.Shards) > 0 {
				return old.ToCheckpoint(table), true
			}
		}
	}
	return nil, false
}

// incrementalCursor resolves the table's cursor: the configured expression or
// column, or the recommended one.
func (s *Source) incrementalCursor(ctx context.Context, table, qualified string) (pkColumn, error) {
	if expr := s.cursorExprs[table]; expr != "" {
		typ, err := s.describeExpression(ctx, qualified, expr)
		if err != nil {
			return pkColumn{}, fmt.Errorf("incremental %q: %w", table, err)
		}
		if !isCursorType(typ) {
			return pkColumn{}, fmt.Errorf("incremental %q cursor expression must be a timestamp or integer value, got %s", table, typ)
		}
		return expressionKey(expr, typ), nil
	}
	schema, err := s.Schema(ctx, table)
	if err != nil {
		return pkColumn{}, fmt.Errorf("incremental %q schema: %w", table, err)
	}
	name := s.cursorColumns[table]
	if name == "" {
		cols := cursorColumnsFromSchema(schema, "")
		i := filament.RecommendCursorColumn(cols)
		if i < 0 {
			return pkColumn{}, fmt.Errorf("incremental %q needs a cursor; configure the pipeline resource cursor", table)
		}
		name = cols[i].Name
	}
	i := fieldIndex(schema.Fields, name)
	if i < 0 {
		return pkColumn{}, fmt.Errorf("incremental %q cursor column %q does not exist, or matches more than one column ignoring case", table, name)
	}
	field := schema.Fields[i]
	if !isCursorType(field.Native) {
		return pkColumn{}, fmt.Errorf("incremental %q cursor column %q must be a timestamp or integer, got %q", table, field.Name, field.Native)
	}
	if field.Nullable {
		return pkColumn{}, fmt.Errorf("incremental %q cursor column %q must be NOT NULL", table, field.Name)
	}
	return pkColumn{name: field.Name, typ: field.Native}, nil
}

func isTimestampType(native string) bool {
	t := strings.ToLower(strings.TrimSpace(native))
	if strings.HasPrefix(t, "timestamp(") {
		if end := strings.IndexByte(t, ')'); end >= 0 {
			t = "timestamp" + t[end+1:]
		}
	}
	if strings.HasPrefix(t, "timestamptz(") {
		if end := strings.IndexByte(t, ')'); end >= 0 {
			t = "timestamptz" + t[end+1:]
		}
	}
	return t == "timestamp" || t == "timestamptz" || t == "timestamp without time zone" || t == "timestamp with time zone"
}

func (s *Source) extractIncremental(ctx context.Context, sink arrowbatch.Inlet, opts filament.ExtractOpts, plans map[string]filament.Checkpoint) error {
	for _, table := range opts.Resources {
		ks, ok := checkpoint.ParseKeyset(plans[table])
		if !ok || ks.Mode != checkpoint.ModeIncremental || len(ks.Cols) < 2 || len(ks.Shards) != 1 {
			return fmt.Errorf("incremental %q has no valid checkpoint plan", table)
		}
		if err := s.extractIncrementalTable(ctx, sink, table, ks, opts.Limit); err != nil {
			return err
		}
	}
	return nil
}

func (s *Source) extractIncrementalTable(ctx context.Context, sink arrowbatch.Inlet, table string, ks checkpoint.KeysetCheckpoint, limit int) error {
	cols := keyColumns(ks.Cols, ks.Types)
	cursor, pks := cols[0], cols[1:]
	dec, err := s.decoderFor(ctx, table, pkNames(pks))
	if err != nil {
		return err
	}
	selectList := dec.selectList
	cursorIdx := dec.index(cursor.name)
	if cursor.expr != "" {
		// The row does not carry an expression's value, so it trails the
		// row's columns for each row's key to take the cursor from.
		selectList += ", (" + cursor.ref() + ")::text"
		cursorIdx = len(dec.types)
	}
	if cursorIdx < 0 {
		return fmt.Errorf("incremental %q cursor column %q not in table", table, cursor.name)
	}
	keyIdx := append([]int{cursorIdx}, dec.pkIdx...) // each row's key is [watermark, pk...]
	w, err := sink.Builder(table, 0, dec.schema)
	if err != nil {
		return err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return fmt.Errorf("incremental %q begin snapshot: %w", table, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qualified := pgx.Identifier{s.schema, table}.Sanitize()
	high, err := s.incrementalHigh(ctx, tx, qualified, cols)
	if err != nil {
		return fmt.Errorf("incremental %q high watermark: %w", table, err)
	}
	emitted := 0
	if high == nil {
		return tx.Commit(ctx)
	}
	lowExclusive := false
	low := ks.Shards[0].Key
	if len(low) == 0 && ks.Meta[metaCursorStart] != "" {
		low = []string{ks.Meta[metaCursorStart]}
		lowExclusive = true
	}
	// A lookback re-reads from a rewound cursor value. Under a row limit the
	// rows it re-reads can fill the whole read and hold the watermark where
	// it was for good, so a limited read starts after the watermark.
	if len(low) == len(cols) && s.cursorLookbacks[table] > 0 && limit <= 0 {
		var rewound string
		q := fmt.Sprintf("SELECT ($1::%s - make_interval(secs => $2))::text", cursor.typ)
		if err := tx.QueryRow(ctx, q, low[0], s.cursorLookbacks[table]).Scan(&rewound); err != nil {
			return fmt.Errorf("incremental %q apply lookback: %w", table, err)
		}
		low = []string{rewound}
	}
	for {
		where, args := incrementalBounds(cols, low, high, lowExclusive)
		sql := incrementalPageSQL(qualified, selectList, cols, where, s.pageSize)
		n, last, err := s.appendPage(ctx, tx, sql, w, dec, rowmodel.Meta{}, keyIdx, remaining(limit, emitted), args...)
		if err != nil {
			return fmt.Errorf("incremental %q: %w", table, err)
		}
		emitted += n
		if n == 0 || n < s.pageSize || (limit > 0 && emitted >= limit) {
			return tx.Commit(ctx)
		}
		low, lowExclusive = last, false
	}
}

type incrementalQuerier interface {
	querier
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func (s *Source) incrementalHigh(ctx context.Context, qx incrementalQuerier, qualified string, cols []pkColumn) ([]string, error) {
	selects := make([]string, len(cols))
	order := make([]string, len(cols))
	for i, col := range cols {
		ident := col.ref()
		selects[i], order[i] = "("+ident+")::text", ident+" DESC"
	}
	q := fmt.Sprintf("SELECT %s FROM %s t WHERE %s IS NOT NULL ORDER BY %s LIMIT 1",
		strings.Join(selects, ", "), qualified, cols[0].ref(), strings.Join(order, ", "))
	values := make([]string, len(cols))
	dest := make([]any, len(cols))
	for i := range values {
		dest[i] = &values[i]
	}
	err := qx.QueryRow(ctx, q).Scan(dest...)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return values, err
}

// incrementalBounds bounds a page above low and at or below high. A full low
// tuple is the last row read. A lone low value is a lookback's rewound cursor,
// inclusive, or a configured start value, exclusive.
func incrementalBounds(cols []pkColumn, low, high []string, lowExclusive bool) (string, []any) {
	clauses := []string{cols[0].ref() + " IS NOT NULL"}
	var args []any
	n := 1
	if len(low) == len(cols) {
		clause, a, next := tupleCmp(cols, ">", low, n)
		clauses, args, n = append(clauses, clause), append(args, a...), next
	} else if len(low) == 1 {
		op := ">="
		if lowExclusive {
			op = ">"
		}
		clauses = append(clauses, fmt.Sprintf("%s %s $%d::%s", cols[0].ref(), op, n, cols[0].typ))
		args = append(args, low[0])
		n++
	}
	clause, a, _ := tupleCmp(cols, "<=", high, n)
	clauses, args = append(clauses, clause), append(args, a...)
	return strings.Join(clauses, " AND "), args
}

func remaining(limit, emitted int) int {
	if limit <= 0 {
		return 0
	}
	return max(limit-emitted, 0)
}

// incrementalPageSQL selects the decoder's projection ordered by the cursor then the
// key, so each page is a bounded index range scan.
func incrementalPageSQL(qualified, selectList string, cols []pkColumn, where string, pageSize int) string {
	order := make([]string, len(cols))
	for i, col := range cols {
		order[i] = col.ref()
	}
	q := fmt.Sprintf("SELECT %s FROM %s t WHERE %s ORDER BY %s", selectList, qualified, where, strings.Join(order, ", "))
	if pageSize > 0 {
		q += fmt.Sprintf(" LIMIT %d", pageSize)
	}
	return q
}
