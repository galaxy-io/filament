package alchemy

import (
	"context"
	"fmt"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// writeRows appends rec's columns that schema keeps to w row by row, stopping at limit rows when it is positive.
func writeRows(ctx context.Context, w arrowbatch.RowWriter, rec arrow.RecordBatch, schema rowmodel.Schema, limit int) error {
	cols := make([]arrow.Array, len(schema.Fields))
	appends := make([]func(row int), len(schema.Fields))
	for i, field := range schema.Fields {
		at := rec.Schema().FieldIndices(field.Name)
		if len(at) != 1 {
			return fmt.Errorf("output column %q is missing", field.Name)
		}
		cols[i] = rec.Column(at[0])
		if !field.Nullable && cols[i].NullN() > 0 {
			return fmt.Errorf("output column %q holds nulls but is not nullable", field.Name)
		}
		appendValue, err := appender(w, cols[i])
		if err != nil {
			return fmt.Errorf("output column %q: %w", field.Name, err)
		}
		appends[i] = appendValue
	}
	rows := int(rec.NumRows())
	if limit > 0 {
		rows = min(rows, limit)
	}
	for row := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		for i, col := range cols {
			if col.IsNull(row) {
				w.Null()
				continue
			}
			appends[i](row)
		}
		if err := w.EndRow(rowmodel.Meta{}); err != nil {
			return err
		}
	}
	return nil
}

// appender returns the call that writes one non-null value of col to w.
func appender(w arrowbatch.RowWriter, col arrow.Array) (func(row int), error) {
	switch col := col.(type) {
	case *array.Boolean:
		return func(row int) { w.Bool(col.Value(row)) }, nil
	case *array.Int16:
		return func(row int) { w.Int16(col.Value(row)) }, nil
	case *array.Int32:
		return func(row int) { w.Int32(col.Value(row)) }, nil
	case *array.Int64:
		return func(row int) { w.Int64(col.Value(row)) }, nil
	case *array.Float32:
		return func(row int) { w.Float32(col.Value(row)) }, nil
	case *array.Float64:
		return func(row int) { w.Float64(col.Value(row)) }, nil
	case *array.Decimal128:
		return func(row int) { w.Decimal(col.Value(row)) }, nil
	case *array.String:
		return func(row int) { w.String(col.Value(row)) }, nil
	case *array.Binary:
		return func(row int) { w.Bytes(col.Value(row)) }, nil
	case *array.Date32:
		return func(row int) { w.Date(int32(col.Value(row))) }, nil
	case *array.Time64:
		return func(row int) { w.Time(int64(col.Value(row))) }, nil
	case *array.Timestamp:
		return func(row int) { w.Timestamp(int64(col.Value(row))) }, nil
	}
	return nil, fmt.Errorf("type %s has no filament type", col.DataType())
}
