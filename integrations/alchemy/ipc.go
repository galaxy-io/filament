package alchemy

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament"
)

// newReader caps every message at the stream's own size, so a hostile header cannot force a large allocation.
func newReader(raw []byte, mem memory.Allocator) (*ipc.Reader, error) {
	limit := max(int64(len(raw)), 1)
	return ipc.NewReader(bytes.NewReader(raw),
		ipc.WithAllocator(mem), ipc.WithMetadataSizeLimit(limit), ipc.WithBodySizeLimit(limit))
}

// decodeSchema reads a schema-only IPC stream.
func decodeSchema(raw []byte) (*arrow.Schema, error) {
	if len(raw) == 0 {
		return nil, errors.New("schema is empty")
	}
	r, err := newReader(raw, memory.DefaultAllocator)
	if err != nil {
		return nil, err
	}
	defer r.Release()
	return r.Schema(), nil
}

// ParameterFields describes an Arrow contract's input as config fields, one per scalar column. A column that is
// not nullable is required. raw that is not a schema yields none.
func ParameterFields(raw []byte) []filament.ConfigField {
	schema, err := decodeSchema(raw)
	if err != nil {
		return nil
	}
	fields := make([]filament.ConfigField, 0, schema.NumFields())
	for _, f := range schema.Fields() {
		if arrow.IsNested(f.Type.ID()) {
			continue
		}
		kind := filament.FieldString
		switch {
		case f.Type.ID() == arrow.BOOL:
			kind = filament.FieldBool
		case f.Type.ID() == arrow.INT64, f.Type.ID() == arrow.UINT64:
			// A number input rounds past 2^53, so a 64-bit integer is typed as text.
		case arrow.IsInteger(f.Type.ID()):
			kind = filament.FieldInt
		}
		fields = append(fields, filament.ConfigField{Name: f.Name, Type: kind, Required: !f.Nullable, Scope: filament.ScopePipeline, Help: f.Type.String()})
	}
	return fields
}

// ScalarInput reports whether every column of an Arrow contract's input is a scalar, which the source needs. raw that
// is not a schema is not.
func ScalarInput(raw []byte) bool {
	schema, err := decodeSchema(raw)
	if err != nil {
		return false
	}
	for _, f := range schema.Fields() {
		if arrow.IsNested(f.Type.ID()) {
			return false
		}
	}
	return true
}

// KeyColumns names an Arrow contract's non-nullable output columns, the ones a primary key may name. raw that is not a
// schema yields none.
func KeyColumns(raw []byte) []string {
	schema, err := decodeSchema(raw)
	if err != nil {
		return nil
	}
	var keys []string
	for _, f := range schema.Fields() {
		if !f.Nullable {
			keys = append(keys, f.Name)
		}
	}
	return keys
}

// EncodeSchema writes a schema-only IPC stream, the form an Arrow contract takes.
func EncodeSchema(s *arrow.Schema) ([]byte, error) {
	var buf bytes.Buffer
	if err := ipc.NewWriter(&buf, ipc.WithSchema(s)).Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// encodeBatch writes rec as an IPC stream of exactly one record batch.
func encodeBatch(rec arrow.RecordBatch) ([]byte, error) {
	var buf bytes.Buffer
	w := ipc.NewWriter(&buf, ipc.WithSchema(rec.Schema()))
	if err := w.Write(rec); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// decodeBatch reads every record batch of an IPC stream as one batch.
func decodeBatch(raw []byte, mem memory.Allocator) (arrow.RecordBatch, error) {
	if len(raw) == 0 {
		return nil, errors.New("output is empty")
	}
	r, err := newReader(raw, mem)
	if err != nil {
		return nil, err
	}
	defer r.Release()
	var recs []arrow.RecordBatch
	defer func() {
		for _, rec := range recs {
			rec.Release()
		}
	}()
	for r.Next() {
		rec := r.RecordBatch()
		rec.Retain()
		recs = append(recs, rec)
	}
	if err := r.Err(); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("output: %w", err)
	}
	switch len(recs) {
	case 0:
		return nil, errors.New("output holds no record batch")
	case 1:
		recs[0].Retain()
		return recs[0], nil
	}
	return concatBatches(mem, recs)
}

// concatBatches joins same-schema batches into one new batch.
func concatBatches(mem memory.Allocator, recs []arrow.RecordBatch) (arrow.RecordBatch, error) {
	schema := recs[0].Schema()
	cols := make([]arrow.Array, schema.NumFields())
	defer func() {
		for _, col := range cols {
			if col != nil {
				col.Release()
			}
		}
	}()
	var rows int64
	for _, rec := range recs {
		if !rec.Schema().Equal(schema) {
			return nil, errors.New("split invocations returned different schemas")
		}
		rows += rec.NumRows()
	}
	for i := range cols {
		parts := make([]arrow.Array, len(recs))
		for j, rec := range recs {
			parts[j] = rec.Column(i)
		}
		col, err := array.Concatenate(parts, mem)
		if err != nil {
			return nil, err
		}
		cols[i] = col
	}
	return array.NewRecordBatch(schema, cols, rows), nil
}
