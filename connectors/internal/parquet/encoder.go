// Package parquet incrementally renders Arrow record batches as one Parquet file.
package parquet

import (
	"fmt"

	"github.com/apache/arrow-go/v18/arrow"
	arrowparquet "github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/compress"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"

	"github.com/galaxy-io/filament/connectors/internal/encoder"
)

// Row and byte targets keep buffering independent of source transaction sizes.
// dataPageSize replaces arrow's 1 MiB default. Arrow grows each page's value
// buffer by doubling and does not reuse it, so allocation scales with page
// size; 128 KiB pages cut allocation about 2.6x with no change in file size.
const (
	maxRowGroupRows     int64 = 64 * 1024
	targetRowGroupBytes int64 = 8 * 1024 * 1024
	dataPageSize        int64 = 128 * 1024
)

// Encoder combines batches into bounded row groups. EncodeBatch returns any
// bytes emitted so far; Finalize flushes the last group and Parquet footer.
type Encoder struct {
	schema *arrow.Schema
	out    encoder.Buffer
	writer *pqarrow.FileWriter
	closed bool
}

// NewEncoder prepares a compressed Parquet encoder for schema. The
// original Arrow schema is stored in file metadata so Filament logical-type
// metadata and timestamp timezone information survive a round trip.
func NewEncoder(schema *arrow.Schema, compression encoder.Compression) (*Encoder, error) {
	if schema == nil {
		return nil, fmt.Errorf("parquet: schema is required")
	}
	if compression != encoder.CompressionSnappy {
		return nil, fmt.Errorf("parquet: unsupported compression %q", compression)
	}
	for _, field := range schema.Fields() {
		if dt, ok := field.Type.(arrow.DecimalType); ok && (dt.GetScale() < 0 || dt.GetScale() > dt.GetPrecision()) {
			return nil, fmt.Errorf("parquet: invalid decimal scale for column %q", field.Name)
		}
	}
	e := &Encoder{schema: schema}
	writer, err := pqarrow.NewFileWriter(
		schema,
		&e.out,
		arrowparquet.NewWriterProperties(
			arrowparquet.WithCompression(compress.Codecs.Snappy),
			arrowparquet.WithMaxRowGroupLength(maxRowGroupRows),
			arrowparquet.WithDataPageSize(dataPageSize),
		),
		pqarrow.NewArrowWriterProperties(pqarrow.WithStoreSchema()),
	)
	if err != nil {
		return nil, fmt.Errorf("parquet: create writer: %w", err)
	}
	e.writer = writer
	return e, nil
}

// EncodeBatch buffers rows across batches and returns any emitted bytes plus
// their independently verified CRC32C. A batch can emit no bytes.
func (e *Encoder) EncodeBatch(dst []byte, rows arrow.RecordBatch) ([]byte, uint32, error) {
	if e.closed {
		return nil, 0, fmt.Errorf("parquet: encode after finalize")
	}
	if !rows.Schema().Equal(e.schema) {
		return nil, 0, fmt.Errorf("parquet: record schema does not match encoder schema")
	}
	// Rotate before the next nonempty batch so Finalize cannot leave an empty
	// trailing group. The byte target can be exceeded by a batch and page buffers.
	if rows.NumRows() > 0 && e.writer.RowGroupTotalBytesWritten() >= targetRowGroupBytes {
		if err := e.writer.NewBufferedRowGroupChecked(); err != nil {
			return nil, 0, fmt.Errorf("parquet: flush row group: %w", err)
		}
	}
	if err := e.writer.WriteBuffered(rows); err != nil {
		return nil, 0, fmt.Errorf("parquet: encode batch: %w", err)
	}
	return e.out.Drain(dst, "parquet")
}

// Finalize flushes the last row group and returns it with the Parquet footer.
func (e *Encoder) Finalize(dst []byte) ([]byte, uint32, error) {
	if e.closed {
		return nil, 0, fmt.Errorf("parquet: already finalized")
	}
	e.closed = true
	if err := e.writer.Close(); err != nil {
		return nil, 0, fmt.Errorf("parquet: finalize: %w", err)
	}
	return e.out.Drain(dst, "parquet")
}
