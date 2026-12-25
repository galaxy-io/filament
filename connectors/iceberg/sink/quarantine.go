package iceberg

import (
	"context"
	"fmt"
	"slices"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	iceberg "github.com/apache/iceberg-go"
	"github.com/google/uuid"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

var _ filament.RowQuarantineSink = (*Sink)(nil)

// ValidateRows checks value-dependent casts against the actual Iceberg table
// schema (including an existing destination's decimal precision and scale).
func (s *Sink) ValidateRows(ctx context.Context, destination string, b *arrowbatch.Batch, policy filament.WritePolicy) ([]filament.RowRejection, error) {
	s.mu.Lock()
	it := s.tables[destination]
	s.mu.Unlock()
	if it == nil {
		return nil, fmt.Errorf("iceberg sink: no schema ensured for resource %q", destination)
	}
	rows := b.Rows()
	bad := make(map[int]struct{})
	var out []filament.RowRejection
	for c, col := range rows.Columns() {
		values, ok := col.(*array.String)
		if !ok {
			continue
		}
		name := rows.Schema().Field(c).Name
		field, ok := it.schema.FindFieldByName(name)
		if !ok {
			continue
		}
		// A pure delete only uses the keys.
		if policy.Capability.Mode == filament.WriteDelete && !slices.Contains(it.primaryKey, name) && !slices.Contains(policy.Keys, name) {
			continue
		}
		check, reason, message := textCastCheck(field.Type)
		if check == nil {
			continue
		}
		for i := range b.NumRows() {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			_, rejected := bad[i]
			if !rejected && !values.IsNull(i) && !check(values.Value(i)) {
				out = append(out, filament.RowRejection{Index: i, Column: name, Reason: reason, Message: message})
				bad[i] = struct{}{}
			}
		}
	}
	return out, nil
}

func textCastCheck(typ iceberg.Type) (valid func(string) bool, reason, message string) {
	switch t := typ.(type) {
	case iceberg.DecimalType:
		return func(value string) bool {
			_, err := parseDecimalText(value, int32(t.Precision()), int32(t.Scale())) //nolint:gosec // Iceberg bounds decimals to 38 digits
			return err == nil
		}, "invalid_decimal", "Iceberg cannot store this value at the destination decimal precision and scale"
	case iceberg.UUIDType:
		return func(value string) bool {
			_, err := uuid.Parse(value)
			return err == nil
		}, "invalid_uuid", "Iceberg requires a valid UUID"
	default:
		return nil, "", ""
	}
}

var quarantineSchema = rowmodel.Schema{
	Resource:   filament.QuarantineTable,
	PrimaryKey: []string{"id"},
	Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalString},
		{Name: "run_id", Logical: rowmodel.LogicalString},
		{Name: "resource", Logical: rowmodel.LogicalString},
		{Name: "operation", Logical: rowmodel.LogicalString},
		{Name: "primary_key_json", Logical: rowmodel.LogicalString},
		{Name: "column_name", Logical: rowmodel.LogicalString},
		{Name: "error_type", Logical: rowmodel.LogicalString},
		{Name: "error_message", Logical: rowmodel.LogicalString},
		{Name: "row_json", Logical: rowmodel.LogicalString},
		{Name: "quarantined_at", Logical: rowmodel.LogicalTimestampTZ},
	},
}

// WriteQuarantine stages a keyed upsert. Iceberg commits the quarantine table
// before any ordinary table and the runner waits for all commits to succeed.
func (s *Sink) WriteQuarantine(ctx context.Context, entries []filament.QuarantineEntry) ([]bool, error) {
	if err := s.lifecycle.CheckApply(); err != nil {
		return nil, err
	}
	s.quarantineOnce.Do(func() {
		s.quarantineErr = s.EnsureSchema(ctx, filament.QuarantineTable, quarantineSchema)
		if s.quarantineErr == nil {
			s.mu.Lock()
			s.writeModes[filament.QuarantineTable] = writeModeUpsert
			s.mu.Unlock()
		}
	})
	if s.quarantineErr != nil {
		return nil, quarantineError(ctx, "prepare")
	}
	b := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(quarantineSchema))
	defer b.Release()
	for _, e := range entries {
		values := []string{e.ID, string(e.RunID), e.Resource, e.Operation, e.KeyJSON, e.Column, e.Reason, e.Message, e.RowJSON}
		for i, value := range values {
			b.Field(i).(*array.StringBuilder).Append(value)
		}
		b.Field(len(values)).(*array.TimestampBuilder).Append(arrow.Timestamp(e.At.UnixMicro()))
	}
	batch := arrowbatch.NewBatch(b.NewRecordBatch(), arrowbatch.Operations{})
	defer batch.Release()
	batch.Resource = filament.QuarantineTable
	policy := filament.WritePolicyForIngestion(filament.IngestionFullUpsert)
	policy.Capability.Durability = filament.DurabilityAfterCommit
	policy.Keys = quarantineSchema.PrimaryKey
	if _, err := s.applyWrite(ctx, batch, filament.ApplyOptions{Policy: policy}); err != nil {
		return nil, quarantineError(ctx, "stage")
	}
	return nil, nil
}

func quarantineError(ctx context.Context, action string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("iceberg sink: %s quarantine table failed", action)
}
