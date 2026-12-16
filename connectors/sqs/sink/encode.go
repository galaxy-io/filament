package sink

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"strconv"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	jsonencoder "github.com/galaxy-io/filament/connectors/internal/json"
	"github.com/galaxy-io/filament/rowmodel"
)

const (
	// maxMessageBytes is the Amazon SQS maximum message and SendMessageBatch
	// payload size (1 MiB).
	maxMessageBytes = 1 << 20
	maxBatchEntries = 10
	maxGroupIDBytes = 128
)

var crcTable = crc32.MakeTable(crc32.Castagnoli)

type encoded struct {
	crc   uint32
	bytes int64
}

type encodedEntry struct {
	entry types.SendMessageBatchRequestEntry
	size  int
}

// encode validates the complete batch and builds SQS batch entries before any
// message is sent.
func (s *Sink) encode(b *arrowbatch.Batch, now time.Time) ([]encodedEntry, encoded, error) {
	if b.Operations().Len() != 0 && b.Operations().Len() != b.NumRows() {
		return nil, encoded{}, fmt.Errorf("sqs sink: operation count differs from row count")
	}
	rows := b.Rows()
	enc := jsonencoder.NewEncoder(rows.Schema())

	var ids *array.String
	if fields := rows.Schema().FieldIndices(rowmodel.EventIDField); len(fields) > 0 {
		if len(fields) != 1 {
			return nil, encoded{}, fmt.Errorf("sqs sink: duplicate event ID column")
		}
		var ok bool
		ids, ok = rows.Column(fields[0]).(*array.String)
		if !ok {
			return nil, encoded{}, fmt.Errorf("sqs sink: event ID must be a string column")
		}
	}

	var groupCol *array.String
	if s.cfg.isFIFO && s.cfg.groupIDField != "" {
		if fields := rows.Schema().FieldIndices(s.cfg.groupIDField); len(fields) == 1 {
			col, ok := rows.Column(fields[0]).(*array.String)
			if !ok {
				return nil, encoded{}, fmt.Errorf("sqs sink: group_id_field %q must be a string column", s.cfg.groupIDField)
			}
			groupCol = col
		} else if len(fields) > 1 {
			return nil, encoded{}, fmt.Errorf("sqs sink: duplicate group_id_field column %q", s.cfg.groupIDField)
		}
	}

	defaultGroupID := s.cfg.expandGroupID(b.Resource)
	if s.cfg.isFIFO && defaultGroupID == "" {
		return nil, encoded{}, fmt.Errorf("sqs sink: message_group_id expanded to empty string for resource %q", b.Resource)
	}

	ts := now.UTC().Format(time.RFC3339Nano)
	entries := make([]encodedEntry, 0, b.NumRows())
	var acc encoded

	for i := range b.NumRows() {
		op := b.Op(i)
		if op != filament.OpInsert && op != filament.OpUpdate && op != filament.OpDelete {
			return nil, encoded{}, fmt.Errorf("sqs sink: unsupported operation %d", op)
		}
		payload := enc.AppendRow(nil, rows, i)
		if !json.Valid(payload) {
			return nil, encoded{}, fmt.Errorf("sqs sink: invalid JSON in row %d", i)
		}

		opName := filament.OperationName(op)
		attrs := map[string]types.MessageAttributeValue{
			"filament_resource": {
				DataType:    aws.String("String"),
				StringValue: aws.String(b.Resource),
			},
			"filament_operation": {
				DataType:    aws.String("String"),
				StringValue: aws.String(opName),
			},
			"filament_timestamp": {
				DataType:    aws.String("String"),
				StringValue: aws.String(ts),
			},
		}

		entrySize := messageSize(len(payload), attrs)
		if entrySize > maxMessageBytes {
			return nil, encoded{}, fmt.Errorf("sqs sink: row %d exceeds maximum SQS message size %d bytes (%d bytes)", i, maxMessageBytes, entrySize)
		}

		entry := types.SendMessageBatchRequestEntry{
			Id:                aws.String(strconv.Itoa(i)),
			MessageBody:       aws.String(string(payload)),
			MessageAttributes: attrs,
		}

		if s.cfg.isFIFO {
			groupID := defaultGroupID
			if groupCol != nil && !groupCol.IsNull(i) && groupCol.Value(i) != "" {
				groupID = groupCol.Value(i)
				if len(groupID) > maxGroupIDBytes {
					return nil, encoded{}, fmt.Errorf("sqs sink: row %d group_id_field exceeds %d bytes", i, maxGroupIDBytes)
				}
			}
			entry.MessageGroupId = aws.String(groupID)

			var dedupInput []byte
			if ids != nil && !ids.IsNull(i) && ids.Value(i) != "" {
				dedupInput, _ = json.Marshal([]string{s.namespace, s.cfg.queueURL, b.Resource, ids.Value(i)})
			} else {
				dedupInput, _ = json.Marshal([]string{s.namespace, s.cfg.queueURL, b.Resource, string(payload)})
			}
			sum := sha256.Sum256(dedupInput)
			entry.MessageDeduplicationId = aws.String(hex.EncodeToString(sum[:]))
		}

		acc.crc = crc32.Update(acc.crc, crcTable, payload)
		acc.bytes += int64(len(payload))
		entries = append(entries, encodedEntry{entry: entry, size: entrySize})
	}
	return entries, acc, nil
}

func messageSize(bodyLen int, attrs map[string]types.MessageAttributeValue) int {
	size := bodyLen
	for k, v := range attrs {
		size += len(k) + len(aws.ToString(v.DataType)) + len(aws.ToString(v.StringValue))
	}
	return size
}
