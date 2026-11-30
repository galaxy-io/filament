package firestore

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// Column names. Documents in one collection need not share fields, so the
// document body is kept whole in one JSON column.
const (
	colDocumentID   = "document_id"
	colDocumentPath = "document_path"
	colCreateTime   = "create_time"
	colUpdateTime   = "update_time"
	colData         = "data"
)

// Schema returns the fixed schema every collection shares.
func (s *Source) Schema(_ context.Context, resource string) (rowmodel.Schema, error) {
	return schema(resource), nil
}

func schema(resource string) rowmodel.Schema {
	return rowmodel.Schema{
		Resource:   resource,
		PrimaryKey: []string{colDocumentPath},
		Fields: []rowmodel.Field{
			{Name: colDocumentID, Logical: rowmodel.LogicalString, Native: "string"},
			{Name: colDocumentPath, Logical: rowmodel.LogicalString, Native: "string"},
			{Name: colCreateTime, Logical: rowmodel.LogicalTimestampTZ, Native: "timestamp"},
			{Name: colUpdateTime, Logical: rowmodel.LogicalTimestampTZ, Native: "timestamp"},
			{Name: colData, Logical: rowmodel.LogicalJSON, Native: "map", Nullable: true},
		},
	}
}

// writeDocument appends one document as a row in schema order. fields is
// doc.Data(), passed in so callers that read a cursor decode it once. key is
// the row's resume position.
func writeDocument(w arrowbatch.RowWriter, doc *firestore.DocumentSnapshot, fields map[string]any, key []string) error {
	path := relativePath(doc.Ref.Path)
	data, err := documentJSON(fields)
	if err != nil {
		return fmt.Errorf("document %s: %w", path, err)
	}
	w.String(doc.Ref.ID)
	w.String(path)
	appendTime(w, doc.CreateTime)
	appendTime(w, doc.UpdateTime)
	if data == nil {
		w.Null()
	} else {
		w.StringBytes(data)
	}
	return w.EndRow(rowmodel.Meta{Key: key})
}

// documentJSON encodes a document's fields. An empty document is an empty
// object, not null, because the document exists.
func documentJSON(fields map[string]any) ([]byte, error) {
	if fields == nil {
		return nil, nil
	}
	return json.Marshal(toJSONValue(fields))
}

func appendTime(w arrowbatch.RowWriter, t time.Time) {
	if t.IsZero() {
		w.Null()
		return
	}
	w.Timestamp(t.UnixMicro())
}
