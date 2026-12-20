package postgres

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/jackc/pgx/v5"
)

// toastRisk is a table whose updates can arrive without the value of one of
// the columns the stream reads.
type toastRisk struct {
	table   string
	columns []string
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
		slog.WarnContext(ctx, "Postgres CDC stops on an update that leaves a large value in these columns unchanged; set REPLICA IDENTITY FULL on the table or leave the columns out of the pipeline",
			"component", "postgres", "event.name", "postgres.cdc.toast_risk", "schema", s.schema, "table", risk.table, "columns", risk.columns)
	}
}

// toastRisks finds the tables, by name, with a selected column whose unchanged
// value an update may not log. PostgreSQL leaves out only values stored out of
// line, which needs a TOAST table and a column that may use it. The old row
// supplies them under REPLICA IDENTITY FULL, and for the columns of any other
// identity. Each leaf partition has an identity of its own.
func (s *Source) toastRisks(ctx context.Context, resources []string) ([]toastRisk, error) {
	rows, err := s.pool.Query(ctx, `SELECT c.relname, array_agg(DISTINCT a.attname::text ORDER BY a.attname::text)
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		CROSS JOIN LATERAL (
			SELECT c.oid AS relid WHERE c.relkind <> 'p'
			UNION ALL
			SELECT t.relid FROM pg_partition_tree(c.oid) t WHERE c.relkind = 'p' AND t.isleaf
		) heap
		JOIN pg_class l ON l.oid = heap.relid
		JOIN pg_attribute a ON a.attrelid = l.oid AND a.attnum > 0 AND NOT a.attisdropped
		WHERE n.nspname = $1 AND c.relname = ANY($2::text[])
			AND l.relreplident <> 'f' AND l.reltoastrelid <> 0
			AND a.attlen = -1 AND a.attstorage <> 'p'
			AND NOT EXISTS (
				SELECT 1 FROM pg_index i
				WHERE i.indrelid = l.oid AND a.attnum = ANY(i.indkey)
					AND (l.relreplident = 'd' AND i.indisprimary OR l.relreplident = 'i' AND i.indisreplident))
		GROUP BY c.relname
		ORDER BY c.relname`, s.schema, resources)
	if err != nil {
		return nil, fmt.Errorf("postgres cdc: find unchanged TOAST risks: %w", err)
	}
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (toastRisk, error) {
		var risk toastRisk
		err := row.Scan(&risk.table, &risk.columns)
		return risk, err
	})
	if err != nil {
		return nil, fmt.Errorf("postgres cdc: find unchanged TOAST risks: %w", err)
	}
	risks := make([]toastRisk, 0, len(found))
	for _, risk := range found {
		if selected, ok := s.selected[risk.table]; ok {
			risk.columns = slices.DeleteFunc(risk.columns, func(name string) bool { return !slices.Contains(selected, name) })
		}
		if len(risk.columns) > 0 {
			risks = append(risks, risk)
		}
	}
	return risks, nil
}
