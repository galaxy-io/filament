package sink

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"strconv"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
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
func (s *Sink) encode(b *arrowbatch.Batch) ([]encodedEntry, encoded, error) {
	if b.Operations().Len() != 0 && b.Operations().Len() != b.NumRows() {
		return nil, encoded{}, fmt.Errorf("sqs sink: operation count differs from row count")
	}
	rows := b.Rows()
	enc := jsonencoder.NewEncoder(rows.Schema())

	ids, err := optionalStringCol(rows, rowmodel.EventIDField, "event ID")
	if err != nil {
		return nil, encoded{}, err
	}

	var groupCol *array.String
	if s.cfg.isFIFO && s.cfg.groupIDField != "" {
		groupCol, err = optionalStringCol(rows, s.cfg.groupIDField, fmt.Sprintf("group_id_field %q", s.cfg.groupIDField))
		if err != nil {
			return nil, encoded{}, err
		}
	}

	defaultGroupID := s.cfg.expandGroupID(b.Resource)
	if s.cfg.isFIFO && defaultGroupID == "" {
		return nil, encoded{}, fmt.Errorf("sqs sink: message_group_id expanded to empty string for resource %q", b.Resource)
	}

	ts := time.Now().UTC().Format(time.RFC3339Nano)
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
				if !isValidSQSGroupID(groupID) {
					return nil, encoded{}, fmt.Errorf("sqs sink: row %d group_id_field %q must be 1..%d non-whitespace ASCII bytes", i, groupID, maxGroupIDBytes)
				}
			}
			entry.MessageGroupId = aws.String(groupID)

			var dedupInput []byte
			if ids != nil && !ids.IsNull(i) && ids.Value(i) != "" {
				dedupInput, _ = json.Marshal([]string{s.namespace, s.cfg.queueURL, b.Resource, ids.Value(i)})
			} else {
				dedupInput, _ = json.Marshal([]string{s.namespace, s.cfg.queueURL, b.Resource, strconv.Itoa(b.Part), b.SeqString(), strconv.Itoa(i), string(payload)})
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

func optionalStringCol(rows arrow.RecordBatch, name, label string) (*array.String, error) {
	fields := rows.Schema().FieldIndices(name)
	if len(fields) == 0 {
		return nil, nil
	}
	if len(fields) != 1 {
		return nil, fmt.Errorf("sqs sink: duplicate %s column", label)
	}
	col, ok := rows.Column(fields[0]).(*array.String)
	if !ok {
		return nil, fmt.Errorf("sqs sink: %s must be a string column", label)
	}
	return col, nil
}

func messageSize(bodyLen int, attrs map[string]types.MessageAttributeValue) int {
	size := bodyLen
	for k, v := range attrs {
		size += len(k) + len(aws.ToString(v.DataType)) + len(aws.ToString(v.StringValue))
	}
	return size
}
