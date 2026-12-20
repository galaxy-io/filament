package postgres

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/jackc/pgx/v5"
)

// toastRisk is a table whose updates can arrive without the value of one of
// the columns the stream reads. partitions names the leaves at risk when the
// table is partitioned, since each leaf has an identity of its own, as a
// partition selection names them.
type toastRisk struct {
	table      string
	columns    []string
	partitions []string
}

// warnTOASTRisks logs each streamed table an ordinary update can stop the
// stream on, before one does. It only advises: most such tables never see that
// update, so neither a risk nor a failed check stops the run.
func (s *Source) warnTOASTRisks(ctx context.Context, resources []string) {
	risks, err := s.toastRisks(ctx, resources)
	if err != nil {
		slog.WarnContext(ctx, "Postgres TOAST check failed", "component", "postgres", "event.name", "postgres.cdc.toast_check_failed", "error", err)
		return
	}
	for _, risk := range risks {
		attrs := []any{"component", "postgres", "event.name", "postgres.cdc.toast_risk", "schema", s.schema, "table", risk.table, "columns", risk.columns}
		if len(risk.partitions) > 0 {
			attrs = append(attrs, "partitions", risk.partitions)
		}
		slog.WarnContext(ctx, "Postgres CDC stops on an update that leaves a large value in these columns unchanged; set REPLICA IDENTITY FULL on the table, or on each listed partition of a partitioned table, or leave the columns out of the pipeline", attrs...)
	}
}

// toastRisks finds the tables, by name, with a selected column whose unchanged
// value an update may not log. PostgreSQL leaves out only values stored out of
// line, which needs a TOAST table and a column that may use it. The old row
// supplies them under REPLICA IDENTITY FULL, and for the key columns of any
// other identity. The INCLUDE columns of the identity index are not logged.
// Each leaf partition has an identity of its own, which its parent does not set.
func (s *Source) toastRisks(ctx context.Context, resources []string) ([]toastRisk, error) {
	rows, err := s.pool.Query(ctx, `SELECT c.relname::text, c.relkind = 'p', l.oid, ln.nspname::text, l.relname::text, a.attname::text
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		CROSS JOIN LATERAL (
			SELECT c.oid AS relid WHERE c.relkind <> 'p'
			UNION ALL
			SELECT t.relid FROM pg_partition_tree(c.oid) t WHERE c.relkind = 'p' AND t.isleaf
		) heap
		JOIN pg_class l ON l.oid = heap.relid
		JOIN pg_namespace ln ON ln.oid = l.relnamespace
		JOIN pg_attribute a ON a.attrelid = l.oid AND a.attnum > 0 AND NOT a.attisdropped
		WHERE n.nspname = $1 AND c.relname = ANY($2::text[])
			AND l.relreplident <> 'f' AND l.reltoastrelid <> 0
			AND a.attlen = -1 AND a.attstorage <> 'p'
			AND NOT EXISTS (
				SELECT 1 FROM pg_index i
				WHERE i.indrelid = l.oid AND a.attnum = ANY(i.indkey[0:i.indnkeyatts - 1])
					AND (l.relreplident = 'd' AND i.indisprimary OR l.relreplident = 'i' AND i.indisreplident))
		ORDER BY c.relname, ln.nspname, l.relname, a.attname`, s.schema, resources)
	if err != nil {
		return nil, fmt.Errorf("postgres cdc: find unchanged TOAST risks: %w", err)
	}
	var risks []toastRisk
	var table, schema, leaf, column string
	var partitioned bool
	// Rows come grouped by table and then by leaf, so a leaf is listed once,
	// by the first of its rows kept, and leaves that share a name in different
	// schemas are each listed.
	var leafID, listed uint32
	_, err = pgx.ForEachRow(rows, []any{&table, &partitioned, &leafID, &schema, &leaf, &column}, func() error {
		if selected, ok := s.selected[table]; ok && !slices.Contains(selected, column) {
			return nil
		}
		if len(risks) == 0 || risks[len(risks)-1].table != table {
			risks = append(risks, toastRisk{table: table})
			listed = 0
		}
		risk := &risks[len(risks)-1]
		if !slices.Contains(risk.columns, column) {
			risk.columns = append(risk.columns, column)
		}
		if partitioned && leafID != listed {
			risk.partitions = append(risk.partitions, s.leafName(schema, leaf))
			listed = leafID
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgres cdc: find unchanged TOAST risks: %w", err)
	}
	for i := range risks {
		slices.Sort(risks[i].columns)
	}
	return risks, nil
}
