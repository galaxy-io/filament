package pipeline

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/compute"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/rowmodel"
)

type rowQuarantine struct {
	limit       int
	mu          sync.Mutex
	counts      map[string]int
	reasons     map[string]map[string]int64
	occurrences map[[32]byte]int
	checkpoints map[string]filament.Checkpoint
}

func (q *rowQuarantine) checkpointStart(resource string, part int) []string {
	if q.limit == 0 {
		return nil
	}
	plan, ok := checkpoint.ParseKeyset(q.checkpoints[resource])
	if !ok || part < 0 || part >= len(plan.Shards) {
		return nil
	}
	shard := plan.Shards[part]
	if plan.Mode == checkpoint.ModeBitmap || plan.Mode == checkpoint.ModeCtid {
		// Coarse checkpoints advance by completed shard. The same unfinished
		// range replays in its entirety, even if its ordinal changes.
		scope := append([]string{plan.Mode, strconv.Itoa(len(shard.Lo))}, shard.Lo...)
		return append(scope, shard.Hi...)
	}
	return quarantineCursor(shard.Key)
}

func quarantineCursor(key []string) []string {
	if len(key) == 0 {
		return nil
	}
	return append([]string{"cursor"}, key...)
}

// quarantineRows returns an owned filtered batch when any rows were rejected.
// Its cursor still accounts for the original batch, including every rejection.
func (p *Pipeline) quarantineRows(ctx context.Context, b *arrowbatch.Batch, policy filament.WritePolicy) (*arrowbatch.Batch, error) {
	if p.rowQuarantine.limit == 0 {
		return nil, nil
	}
	sink, ok := p.sink.(filament.RowQuarantineSink)
	if !ok || p.stream != nil {
		return nil, fmt.Errorf("row quarantine requires a supported bounded sink")
	}
	destination := cmp.Or(policy.DestinationResource, b.Resource)
	rejections, err := sink.ValidateRows(ctx, destination, b, policy)
	if err != nil || len(rejections) == 0 {
		return nil, err
	}
	bad := make(map[int]struct{}, len(rejections))
	for _, rejection := range rejections {
		_, duplicate := bad[rejection.Index]
		if duplicate || rejection.Index < 0 || rejection.Index >= b.NumRows() || rejection.Reason == "" {
			return nil, fmt.Errorf("sink returned invalid row rejections")
		}
		bad[rejection.Index] = struct{}{}
	}
	if err := p.rowQuarantine.reserve(b.Resource, len(bad)); err != nil {
		return nil, err
	}
	good, err := p.selectGoodRows(ctx, b, bad)
	if err != nil {
		return nil, err
	}
	defer good.Release()
	inserted, err := p.writeQuarantine(ctx, sink, b, rejections)
	if err != nil {
		return nil, err
	}
	_, applyDurable := sink.(filament.RowQuarantineSummarySink)
	if (applyDurable || inserted != nil) && len(inserted) != len(rejections) {
		return nil, fmt.Errorf("sink returned an invalid quarantine receipt")
	}
	p.rowQuarantine.record(b.Resource, rejections, inserted)
	return good.Retain(), nil
}

func (q *rowQuarantine) reserve(resource string, count int) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if count > q.limit-q.counts[resource] {
		return fmt.Errorf("resource %q exceeded the quarantine limit of %d rows", resource, q.limit)
	}
	if q.counts == nil {
		q.counts = make(map[string]int)
	}
	q.counts[resource] += count
	return nil
}

func (q *rowQuarantine) record(resource string, rejections []filament.RowRejection, inserted []bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.reasons == nil {
		q.reasons = make(map[string]map[string]int64)
	}
	if q.reasons[resource] == nil {
		q.reasons[resource] = make(map[string]int64)
	}
	for i, rejection := range rejections {
		if len(inserted) == 0 || inserted[i] {
			q.reasons[resource][rejection.Reason]++
		}
	}
}

// RowQuarantine returns the staged or applied rejection counts after Wait.
// The runner reports them following a successful sink commit.
func (p *Pipeline) RowQuarantine() []events.RowQuarantineSummary {
	q := &p.rowQuarantine
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []events.RowQuarantineSummary
	for resource, reasons := range q.reasons {
		for reason, count := range reasons {
			out = append(out, events.RowQuarantineSummary{Resource: resource, Reason: reason, Records: count})
		}
	}
	slices.SortFunc(out, func(a, b events.RowQuarantineSummary) int {
		return cmp.Or(cmp.Compare(a.Resource, b.Resource), cmp.Compare(a.Reason, b.Reason))
	})
	return out
}

func (p *Pipeline) selectGoodRows(ctx context.Context, b *arrowbatch.Batch, bad map[int]struct{}) (*arrowbatch.Batch, error) {
	rows := b.Rows()
	kept := b.NumRows() - len(bad)
	if kept == 0 {
		result := arrowbatch.NewBatch(rows.NewSlice(0, 0), arrowbatch.Operations{})
		result.Resource, result.Cursor = b.Resource, b.Cursor
		return result, nil
	}
	var ops []rowmodel.Operation
	if b.Operations().Len() != 0 {
		ops = make([]rowmodel.Operation, 0, kept)
	}
	builder := array.NewBooleanBuilder(cmp.Or(p.alloc, memory.DefaultAllocator))
	defer builder.Release()
	builder.Reserve(b.NumRows())
	for i := range b.NumRows() {
		_, rejected := bad[i]
		builder.Append(!rejected)
		if !rejected && ops != nil {
			ops = append(ops, b.Op(i))
		}
	}
	mask := builder.NewArray()
	defer mask.Release()
	good, err := compute.FilterRecordBatch(ctx, rows, mask, compute.DefaultFilterOptions())
	if err != nil {
		return nil, fmt.Errorf("filter quarantined rows: %w", err)
	}
	result := arrowbatch.NewBatch(good, arrowbatch.NewOperations(ops))
	result.Resource, result.Part, result.Seq = b.Resource, b.Part, b.Seq
	result.Cursor, result.Last = b.Cursor, b.Last
	return result, nil
}

func (p *Pipeline) writeQuarantine(ctx context.Context, sink filament.RowQuarantineSink, b *arrowbatch.Batch, bad []filament.RowRejection) ([]bool, error) {
	p.registryMu.Lock()
	keys := p.schemas[b.Resource].output.PrimaryKey
	p.registryMu.Unlock()
	at := time.Now().UTC()
	entries := make([]filament.QuarantineEntry, 0, len(bad))
	for _, rejection := range bad {
		entry, err := p.rowQuarantine.entry(p.run, b, rejection, keys, at)
		if err != nil {
			// JSON errors can contain the value which failed to encode.
			return nil, fmt.Errorf("encode quarantined row for resource %q", b.Resource)
		}
		entries = append(entries, entry)
	}
	return sink.WriteQuarantine(ctx, entries)
}

func (q *rowQuarantine) entry(run filament.RunID, b *arrowbatch.Batch, bad filament.RowRejection, keys []string, at time.Time) (filament.QuarantineEntry, error) {
	row := make(map[string]any)
	key := make(map[string]any, len(keys))
	rows := b.Rows()
	for i, field := range rows.Schema().Fields() {
		if rowmodel.IsReservedColumn(field.Name) {
			continue
		}
		value := quarantineValue(rows.Column(i), bad.Index)
		row[field.Name] = value
		if value != nil && slices.Contains(keys, field.Name) {
			key[field.Name] = value
		}
	}
	operation := filament.OperationName(b.Op(bad.Index))
	keyJSON, err := json.Marshal(key)
	if err != nil {
		return filament.QuarantineEntry{}, err
	}
	rowJSON, err := json.Marshal(row)
	if err != nil {
		return filament.QuarantineEntry{}, err
	}
	// The payload distinguishes different contents of the same key. If a
	// transform removed the key, use the source's cursor key when available.
	identity := []any{string(run), b.Resource, operation, string(rowJSON)}
	keyless := len(key) == 0 || len(key) != len(keys)
	if keyless {
		if sourceKey := b.RowKey(bad.Index); len(sourceKey) > 0 {
			// A cursor can be a watermark shared by several identical rows.
			// Include it in the occurrence group without assuming uniqueness.
			identity = append(identity, sourceKey)
		} else if len(b.Last.Key) > 0 {
			// A reshape can discard per-row keys. The input batch's end
			// cursor still identifies its progress interval across attempts.
			identity = append(identity, "batch", b.Last.Key)
		} else if len(b.CheckpointStart) > 0 {
			identity = append(identity, "checkpoint", b.CheckpointStart)
		}
	}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return filament.QuarantineEntry{}, err
	}
	id := sha256.Sum256(encoded)
	// The multiset of IDs belongs to the resource, independent of shard
	// scheduling. A source can emit the same keyed payload more than once.
	id = q.withOccurrence(id, keyless)
	return filament.QuarantineEntry{
		ID: hex.EncodeToString(id[:]), RunID: run, Resource: b.Resource, At: at, Operation: operation,
		KeyJSON: string(keyJSON), Column: bad.Column, Reason: bad.Reason, Message: bad.Message, RowJSON: string(rowJSON),
	}, nil
}

func (q *rowQuarantine) withOccurrence(id [32]byte, keyless bool) [32]byte {
	q.mu.Lock()
	if q.occurrences == nil {
		q.occurrences = make(map[[32]byte]int)
	}
	n := q.occurrences[id]
	q.occurrences[id] = n + 1
	q.mu.Unlock()
	if n == 0 && !keyless {
		return id
	}
	return sha256.Sum256(strconv.AppendInt(id[:], int64(n), 10))
}

func quarantineValue(col arrow.Array, i int) any {
	if col.IsNull(i) {
		return nil
	}
	switch values := col.(type) {
	case *array.Float32:
		return quarantineFloat(float64(values.Value(i)), 32)
	case *array.Float64:
		return quarantineFloat(values.Value(i), 64)
	case *array.String:
		value := values.Value(i)
		if !utf8.ValidString(value) {
			return map[string]string{"base64": base64.StdEncoding.EncodeToString([]byte(value))}
		}
	}
	return col.GetOneForMarshal(i)
}

func quarantineFloat(value float64, bitSize int) any {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return strconv.FormatFloat(value, 'g', -1, bitSize)
	}
	return json.Number(strconv.FormatFloat(value, 'g', -1, bitSize))
}
