package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"math"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/datastore/postgres/sqlcgen"
)

var _ filament.SchemaHistoryStore = (*Store)(nil)

// RecordSchema ignores duplicate deliveries and deleted runs.
func (s *Store) RecordSchema(ctx context.Context, tenant filament.TenantID, run filament.RunID, seq uint64, r filament.SchemaRevision) error {
	if seq > math.MaxInt64 {
		return fmt.Errorf("schema sequence exceeds storage range")
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return s.q.RecordSchemaHistory(ctx, sqlcgen.RecordSchemaHistoryParams{TenantID: string(tenant), RunID: string(run), EventSeq: int64(seq), ResourceName: r.Resource, Snapshot: string(raw)})
}

// SchemaHistory returns this tenant's observations for one run.
func (s *Store) SchemaHistory(ctx context.Context, tenant filament.TenantID, run filament.RunID) ([]filament.SchemaRevision, error) {
	rows, err := s.q.RunSchemaHistory(ctx, sqlcgen.RunSchemaHistoryParams{TenantID: string(tenant), RunID: string(run)})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	previous, err := s.q.PreviousSchemaHistory(ctx, sqlcgen.PreviousSchemaHistoryParams{TenantID: string(tenant), RunID: string(run)})
	if err != nil {
		return nil, err
	}
	return filament.CompareSchemaHistory(previous, rows)
}
