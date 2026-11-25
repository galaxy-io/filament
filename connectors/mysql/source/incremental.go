package mysql

// Incremental reads use a durable timestamp or integer watermark followed by
// the complete primary key. The compound key makes rows sharing a timestamp deterministic at
// page and batch boundaries. A bounded lookback deliberately re-reads a recent
// window so late commits are folded safely by an upsert sink.

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/checkpoint"
)

const defaultIncrementalLookbackSeconds = 0

// PlanIncremental builds a resumable initial PK backfill on the first run and a
// single compound watermark plan on subsequent runs. A configured start value
// replaces the first run's backfill with a read of the rows after it.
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
	// Each planned resource takes its configuration from this call alone. A
	// resource without a field or expression in cursors selects its cursor
	// afresh rather than keep one an earlier call set.
	for _, resource := range resources {
		config := cursors[resource]
		expr := strings.TrimSpace(config.Expression)
		if config.Field != "" && expr != "" {
			return nil, fmt.Errorf("incremental %q takes a cursor field or an expression, not both", resource)
		}
		if config.LookbackSeconds < 0 {
			return nil, fmt.Errorf("incremental %q lookback must be non-negative", resource)
		}
		if config.Field != "" {
			s.cursorColumns[resource] = config.Field
		} else {
			delete(s.cursorColumns, resource)
		}
		s.cursorExprs[resource] = expr
		s.cursorLookbacks[resource] = int(config.LookbackSeconds)
		if config.LookbackSeconds == 0 {
			s.cursorLookbacks[resource] = defaultIncrementalLookbackSeconds
		}
	}

	plan := make(map[string]filament.Checkpoint, len(resources))
	for _, table := range resources {
		_, pks, err := s.tableMeta(ctx, table)
		if err != nil {
			return nil, fmt.Errorf("incremental %q primary key: %w", table, err)
		}
		if len(pks) == 0 {
			return nil, fmt.Errorf("incremental %q requires a primary key", table)
		}
		qualified := quoteIdent(s.database) + "." + quoteIdent(table)
		cursor, err := s.incrementalCursor(ctx, table, qualified)
		if err != nil {
			return nil, err
		}
		if err := checkKeyNames(append([]pkColumn{cursor}, pks...)); err != nil {
			return nil, fmt.Errorf("incremental %q: %w", table, err)
		}
		if s.cursorLookbacks[table] > 0 && !isTimestampCursorType(cursor.typ) {
			return nil, fmt.Errorf("incremental %q lookback requires a timestamp cursor, got %q", table, cursor.typ)
		}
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
		high, err := s.incrementalHigh(ctx, s.db, qualified, append([]pkColumn{cursor}, pks...))
		if err != nil {
			return nil, fmt.Errorf("incremental %q initial watermark: %w", table, err)
		}
		backfill, err := s.planKeyset(ctx, table, qualified, pks)
		if err != nil {
			return nil, fmt.Errorf("incremental %q backfill plan: %w", table, err)
		}
		backfill = checkpoint.AsIncrementalBackfill(backfill, cols, types, high, s.cursorLookbacks[table])
		plan[table] = backfill.ToCheckpoint(table)
	}
	return plan, nil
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
			return pkColumn{}, fmt.Errorf("incremental %q cursor expression must be a datetime, timestamp or integer value, got %s", table, typ)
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
	for _, field := range schema.Fields {
		if !strings.EqualFold(field.Name, name) {
			continue
		}
		if !isCursorType(field.Native) {
			return pkColumn{}, fmt.Errorf("incremental %q cursor column %q must be a datetime, timestamp or integer, got %q", table, field.Name, field.Native)
		}
		if field.Nullable {
			return pkColumn{}, fmt.Errorf("incremental %q cursor column %q must be NOT NULL", table, field.Name)
		}
		return pkColumn{name: field.Name, typ: field.Native}, nil
	}
	return pkColumn{}, fmt.Errorf("incremental %q cursor column %q does not exist", table, name)
}

// extractIncremental runs each table in its own consistent-snapshot transaction.
func (s *Source) extractIncremental(ctx context.Context, sink arrowbatch.Inlet, opts filament.ExtractOpts, plans map[string]filament.Checkpoint) error {
	jobs := make([]func(context.Context, querier) error, 0, len(opts.Resources))
	for _, table := range opts.Resources {
		ks, ok := checkpoint.ParseKeyset(plans[table])
		if !ok || ks.Mode != checkpoint.ModeIncremental || len(ks.Cols) < 2 || len(ks.Shards) != 1 {
			return fmt.Errorf("incremental %q has no valid checkpoint plan", table)
		}
		jobs = append(jobs, func(ctx context.Context, q querier) error {
			return s.extractIncrementalTable(ctx, sink, q, table, ks, opts.Limit)
		})
	}
	return s.runConcurrent(ctx, opts.Parallelism, jobs)
}

func (s *Source) extractIncrementalTable(ctx context.Context, sink arrowbatch.Inlet, q querier, table string, ks checkpoint.KeysetCheckpoint, limit int) error {
	cols := keyColumns(ks.Cols, ks.Types)
	cursor, pks := cols[0], cols[1:]
	dec, err := s.decoderFor(ctx, table)
	if err != nil {
		return err
	}
	selectList := dec.selectList
	idx, err := dec.indexOf(pkNames(pks))
	if err != nil {
		return err
	}
	if cursor.expr != "" {
		// The row does not carry an expression's value, so it trails the
		// row's columns for each row's key to take the cursor from.
		selectList += ", " + cursor.ref()
		idx = append([]int{len(dec.types)}, idx...)
	} else {
		cursorIdx, err := dec.indexOf([]string{cursor.name})
		if err != nil {
			return err
		}
		idx = append(cursorIdx, idx...)
	}
	w, err := sink.Builder(table, 0, dec.schema)
	if err != nil {
		return err
	}
	qualified := quoteIdent(s.database) + "." + quoteIdent(table)
	high, err := s.incrementalHigh(ctx, q, qualified, cols)
	if err != nil {
		return fmt.Errorf("incremental %q high watermark: %w", table, err)
	}
	if high == nil {
		return nil
	}
	low, lowExclusive := ks.Shards[0].Key, false
	if len(low) == 0 && ks.Meta[metaCursorStart] != "" {
		low, lowExclusive = []string{ks.Meta[metaCursorStart]}, true
	}
	// A lookback re-reads from a rewound cursor value. Under a row limit the
	// rows it re-reads can fill the whole read and hold the watermark where
	// it was for good, so a limited read starts after the watermark.
	if len(low) == len(cols) && s.cursorLookbacks[table] > 0 && limit <= 0 {
		low, err = rewindIncrementalLow(ctx, q, low[0], s.cursorLookbacks[table])
		if err != nil {
			return fmt.Errorf("incremental %q apply lookback: %w", table, err)
		}
	}
	emitted := 0
	for {
		where, args := incrementalBounds(cols, low, high, lowExclusive)
		query := incrementalPageSQL(qualified, selectList, cols, where, s.pageSize)
		rows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("incremental %q: %w", table, err)
		}
		n, last, appendErr := dec.appendRows(rows, w, idx, cols, remaining(limit, emitted))
		_ = rows.Close()
		if appendErr != nil {
			return fmt.Errorf("incremental %q: %w", table, appendErr)
		}
		emitted += n
		if n == 0 || n < s.pageSize || (limit > 0 && emitted >= limit) {
			return nil
		}
		low, lowExclusive = last, false
	}
}

func (s *Source) incrementalHigh(ctx context.Context, q querier, qualified string, cols []pkColumn) ([]string, error) {
	selects := make([]string, len(cols))
	order := make([]string, len(cols))
	for i, col := range cols {
		ident := col.ref()
		selects[i], order[i] = ident, ident+" DESC"
	}
	query := fmt.Sprintf("SELECT %s FROM %s t WHERE %s IS NOT NULL ORDER BY %s LIMIT 1",
		strings.Join(selects, ", "), qualified, cols[0].ref(), strings.Join(order, ", "))
	return queryCheckpointValues(ctx, q, query, cols)
}

func queryCheckpointValues(ctx context.Context, q querier, query string, cols []pkColumn, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return nil, rows.Err()
	}
	raw := make([]sql.RawBytes, len(cols))
	dest := make([]any, len(raw))
	for i := range raw {
		dest[i] = &raw[i]
	}
	if err := rows.Scan(dest...); err != nil {
		return nil, err
	}
	values := make([]string, len(cols))
	for i := range raw {
		values[i] = cols[i].checkpointValue(raw[i])
	}
	return values, rows.Err()
}

func rewindIncrementalLow(ctx context.Context, q querier, value string, seconds int) ([]string, error) {
	query := "SELECT CAST(DATE_SUB(CAST(? AS DATETIME(6)), INTERVAL ? SECOND) AS CHAR)"
	return queryStrings(ctx, q, query, 1, value, seconds)
}

func queryStrings(ctx context.Context, q querier, query string, count int, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return nil, rows.Err()
	}
	raw := make([]sql.RawBytes, count)
	dest := make([]any, count)
	for i := range raw {
		dest[i] = &raw[i]
	}
	if err := rows.Scan(dest...); err != nil {
		return nil, err
	}
	values := make([]string, count)
	for i := range raw {
		values[i] = string(raw[i])
	}
	return values, rows.Err()
}

// incrementalBounds bounds a page above low and at or below high. A full low
// tuple is the last row read. A lone low value is a lookback's rewound cursor,
// inclusive, or a configured start value, exclusive.
func incrementalBounds(cols []pkColumn, low, high []string, lowExclusive bool) (string, []any) {
	clauses := []string{cols[0].ref() + " IS NOT NULL"}
	var args []any
	if len(low) == len(cols) {
		clause, values := tupleCmp(cols, ">", low)
		clauses, args = append(clauses, clause), append(args, values...)
	} else if len(low) == 1 {
		op := " >= "
		if lowExclusive {
			op = " > "
		}
		clauses = append(clauses, cols[0].ref()+op+castExpr(cols[0].typ))
		args = append(args, cols[0].bindValue(low[0]))
	}
	clause, values := tupleCmp(cols, "<=", high)
	clauses, args = append(clauses, clause), append(args, values...)
	return strings.Join(clauses, " AND "), args
}

func incrementalPageSQL(qualified, selectList string, cols []pkColumn, where string, pageSize int) string {
	order := make([]string, len(cols))
	for i, col := range cols {
		order[i] = col.ref()
	}
	query := fmt.Sprintf("SELECT %s FROM %s t WHERE %s ORDER BY %s", selectList, qualified, where, strings.Join(order, ", "))
	if pageSize > 0 {
		query += fmt.Sprintf(" LIMIT %d", pageSize)
	}
	return query
}
