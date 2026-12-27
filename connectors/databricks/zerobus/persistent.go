package zerobus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apache/arrow-go/v18/arrow"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/connectors/databricks/internal/connection"
	"github.com/galaxy-io/filament/connectors/databricks/internal/protorow"
)

// Delivery modes accepted by the delivery field.
const (
	deliveryAtLeastOnce = connection.DeliveryAtLeastOnce
	deliveryExactlyOnce = connection.DeliveryExactlyOnce
)

// evidenceFormat names the payload the sink certifies for a persistent stream.
// Its version is the stream's record type, which a stream keeps for life: 1 is
// JSON records, 2 is protobuf records.
const (
	evidenceFormat = "databrickszerobus.persistent"
	evidenceJSON   = 1
	evidenceProto  = 2
)

// Resume retries. The SDK already waits about 40 seconds before it reports
// that a stream is still open elsewhere, so a few attempts cover a worker
// that has not let go yet without stalling a stuck one for long.
const (
	resumeAttempts = 4
	resumeWait     = 5 * time.Second
)

// persistentStream is one Zerobus persistent stream. Offsets count records
// from 0, and the watermark is the last offset the server committed.
type persistentStream interface {
	ID() string
	Watermark() (int64, bool)
	Ingest(record []byte) (int64, error)
	Flush() error
	Close() error
}

// recordEncoder renders row i of rows as one record of a persistent stream.
type recordEncoder interface {
	AppendRow(dst []byte, rows arrow.RecordBatch, i int) ([]byte, error)
}

// encoders are a destination's two record encoders: protobuf for the streams
// the sink opens, and JSON for a version 1 stream. A table with a column name
// that can't be a protobuf field has no protobuf encoder, and noProto says why.
type encoders struct {
	proto   *protorow.Encoder
	json    *rowEncoder
	noProto error
}

// newVersion is the evidence version of a new stream for the destination:
// protobuf records when its column names allow, JSON records otherwise.
func (e encoders) newVersion() int {
	if e.proto == nil {
		return evidenceJSON
	}
	return evidenceProto
}

// forVersion returns the encoder of a stream of evidence version v, and the
// descriptor the stream opens with, nil for JSON.
func (e encoders) forVersion(v int) (recordEncoder, []byte, error) {
	if v == evidenceJSON {
		return e.json, nil, nil
	}
	if e.proto == nil {
		return nil, nil, fmt.Errorf("the stream takes protobuf records, but %w", e.noProto)
	}
	return e.proto, e.proto.Descriptor(), nil
}

// errResumeRetryable reports a resume the SDK marks retryable, such as one of
// a stream another session still holds, or a timeout.
var errResumeRetryable = errors.New("retryable resume error")

// streamEvidence is the certified state of one destination's persistent
// stream: the table it writes, its id, and the last offset a commit made
// durable. Offset -1 is a stream with no record yet.
type streamEvidence struct {
	Table  string `json:"table"`
	Stream string `json:"stream"`
	Offset int64  `json:"offset"`
}

// resumed is the certified evidence ResumeEvidence handed over for one
// destination, its version, whether its replay repeats, and whether this
// attempt certified it.
type resumed struct {
	streamEvidence
	version     int
	repeats     bool
	thisAttempt bool
}

// persistentWrite is one destination's persistent stream during an epoch.
type persistentWrite struct {
	stream persistentStream
	enc    recordEncoder
	// version is the evidence version of the stream's record type.
	version int
	// skip counts the replayed rows still to pass over, because the server
	// already committed them.
	skip int64
	// last is the offset of the last record this epoch accounts for, skipped
	// or sent. It is what Evidence reports.
	last int64
	// next is the offset the server must assign to the next record sent.
	next   int64
	seq    uint64
	writes bool
}

// persistentState holds the exactly-once side of the sink for one write. Open
// sets it for exactly_once delivery. It takes over the writes only once
// ResumeEvidence runs, which only a continuous run does, so a bounded run
// keeps the Arrow Flight path whatever the delivery.
type persistentState struct {
	// active records that ResumeEvidence ran for this write.
	active   atomic.Bool
	mu       sync.Mutex
	evidence map[string]resumed
	writes   map[string]*persistentWrite
	encoders map[string]encoders
	attempts int
	wait     time.Duration
	// background counts the SDK calls a caller stopped waiting for, and
	// abandoned records that there was one, so that the sink frees the SDK
	// client only after they return.
	background sync.WaitGroup
	abandoned  atomic.Bool
}

func newPersistentState() *persistentState {
	return &persistentState{evidence: map[string]resumed{}, writes: map[string]*persistentWrite{}, encoders: map[string]encoders{}, attempts: resumeAttempts, wait: resumeWait}
}

// validateDelivery rejects an unknown delivery value. Empty means at least once.
func validateDelivery(s string) error {
	switch s {
	case "", deliveryAtLeastOnce, deliveryExactlyOnce:
		return nil
	default:
		return fmt.Errorf("unsupported delivery %q (want %s or %s)", s, deliveryAtLeastOnce, deliveryExactlyOnce)
	}
}

var _ filament.EvidenceSink = (*Sink)(nil)

// KeepsEvidence reports exactly_once delivery. With at_least_once the runner
// treats the sink as one without the evidence contract.
func (s *Sink) KeepsEvidence() bool { return s.persistent != nil }

var _ filament.ReplayBound = (*Sink)(nil)

// RequiresRepeatableReplay reports exactly_once delivery. The sink tells the
// replayed rows a stream already committed only by counting them, which is
// right only when the replay repeats the same rows in the same order.
func (*Sink) RequiresRepeatableReplay(cfg filament.Config) (bool, error) {
	delivery := strings.TrimSpace(cfg.String("delivery"))
	if err := validateDelivery(delivery); err != nil {
		return false, err
	}
	return delivery == deliveryExactlyOnce, nil
}

// exactlyOnce returns the persistent side of the sink once a continuous run
// resumed it, and nil while the write goes through Arrow Flight.
func (s *Sink) exactlyOnce() *persistentState {
	if s.persistent == nil || !s.persistent.active.Load() {
		return nil
	}
	return s.persistent
}

// ResumeEvidence keeps the certified state of each destination's persistent
// stream for the epoch about to begin. Evidence for another table, which a
// pipeline change can hand over, is dropped, so that destination starts a new
// stream.
func (s *Sink) ResumeEvidence(_ context.Context, certified map[string]filament.ResumedEvidence) error {
	if s.persistent == nil {
		return nil
	}
	p := s.persistent
	p.mu.Lock()
	defer p.mu.Unlock()
	p.active.Store(true)
	s.closeArrowStreams()
	clear(p.evidence)
	for destination, r := range certified {
		if r.Evidence.Format != evidenceFormat {
			continue
		}
		if r.Evidence.Version != evidenceJSON && r.Evidence.Version != evidenceProto {
			return fmt.Errorf("databrickszerobus sink: evidence for %q has version %d, want %d or %d", destination, r.Evidence.Version, evidenceJSON, evidenceProto)
		}
		var e streamEvidence
		if err := json.Unmarshal(r.Evidence.Payload, &e); err != nil || e.Stream == "" || e.Offset < -1 {
			return fmt.Errorf("databrickszerobus sink: evidence for %q is malformed", destination)
		}
		if e.Table != s.qualify(destination) {
			continue
		}
		p.evidence[destination] = resumed{streamEvidence: e, version: r.Evidence.Version, repeats: r.Repeats, thisAttempt: r.ThisAttempt}
	}
	return nil
}

// Evidence reports, for each destination this write sent to, its stream and
// the last offset the coming Commit makes durable.
func (s *Sink) Evidence() (map[string]filament.ReceiptEvidence, error) {
	p := s.exactlyOnce()
	if p == nil {
		return nil, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]filament.ReceiptEvidence, len(p.writes))
	for destination, w := range p.writes {
		if !w.writes {
			continue
		}
		payload, err := json.Marshal(streamEvidence{Table: s.qualify(destination), Stream: w.stream.ID(), Offset: w.last})
		if err != nil {
			return nil, err
		}
		out[destination] = filament.ReceiptEvidence{Format: evidenceFormat, Version: w.version, Payload: payload}
	}
	return out, nil
}

// applyPersistent lands one batch on the destination's persistent stream, one
// record per row. Rows the server committed before the certified evidence was
// replayed past are skipped when the runner says the replay repeats them.
func (s *Sink) applyPersistent(ctx context.Context, b *arrowbatch.Batch) (filament.WriteReceipt, error) {
	p := s.persistent
	p.mu.Lock()
	defer p.mu.Unlock()
	w, err := s.persistentWrite(ctx, b.Resource)
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	if w.writes && b.Seq <= w.seq {
		return filament.WriteReceipt{}, fmt.Errorf("databrickszerobus sink: %q batch %d arrived after batch %d; exactly_once delivery needs ordered writes", b.Resource, b.Seq, w.seq)
	}
	w.seq, w.writes = b.Seq, true
	rows := b.Rows()
	var sent int64
	var buf []byte
	for i := 0; i < int(rows.NumRows()); i++ {
		if w.skip > 0 {
			w.skip--
			w.last++
			continue
		}
		buf, err = w.enc.AppendRow(buf[:0], rows, i)
		if err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("databrickszerobus sink: encode %q seq %d: %w", b.Resource, b.Seq, err)
		}
		offset, err := w.stream.Ingest(buf)
		if err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("databrickszerobus sink: ingest %q seq %d: %w", b.Resource, b.Seq, err)
		}
		if offset != w.next {
			return filament.WriteReceipt{}, fmt.Errorf("databrickszerobus sink: %q got offset %d, want %d", b.Resource, offset, w.next)
		}
		w.next++
		w.last = offset
		sent += int64(len(buf))
	}
	return filament.WriteReceipt{
		URI:      fmt.Sprintf("databricks://%s", s.qualify(b.Resource)),
		Bytes:    sent,
		Rows:     b.NumRows(),
		WriteCRC: b.IntegrityCRC(),
	}, nil
}

// persistentWrite returns the destination's stream for this write, opening it
// on first use: resumed from certified evidence when the replay repeats or
// this attempt certified it, and new otherwise. A new stream takes protobuf records, and a resumed one the
// record type it has.
func (s *Sink) persistentWrite(ctx context.Context, destination string) (*persistentWrite, error) {
	p := s.persistent
	if w, ok := p.writes[destination]; ok {
		return w, nil
	}
	enc, ok := p.encoders[destination]
	if !ok {
		return nil, fmt.Errorf("databrickszerobus sink: no schema ensured for resource %q", destination)
	}
	table := s.qualify(destination)
	certified, resuming := p.evidence[destination]
	// A replay that may hold other rows lands all of them. A worker of an
	// earlier attempt that froze in a lost epoch can still append to the
	// stream that attempt certified when its SDK recovers it, and a later skip
	// would count those rows as its own. So the attempt's first write without
	// Repeats opens a new stream, and its later writes resume that one, which
	// only this attempt writes to.
	if !resuming || (!certified.repeats && !certified.thisAttempt) {
		return s.newPersistentWrite(ctx, destination, table, enc)
	}
	records, descriptor, err := enc.forVersion(certified.version)
	if err != nil {
		return nil, fmt.Errorf("databrickszerobus sink: %s: %w", table, err)
	}
	stream, err := s.resumePersistent(ctx, table, certified.Stream, descriptor)
	if err != nil {
		return nil, err
	}
	watermark, ok := stream.Watermark()
	if !ok {
		watermark = -1
	}
	if watermark < certified.Offset {
		_ = stream.Close()
		return nil, fmt.Errorf("databrickszerobus sink: stream for %s committed offset %d, behind the certified %d", table, watermark, certified.Offset)
	}
	// Rows past the certified offset landed in an epoch that was never
	// certified. A replay that repeats holds them first, so it skips them.
	// Otherwise the write lands every row and counts those as landed.
	w := &persistentWrite{stream: stream, enc: records, version: certified.version, last: certified.Offset, next: watermark + 1, skip: watermark - certified.Offset}
	if !certified.repeats {
		w.last, w.skip = watermark, 0
	}
	p.writes[destination] = w
	return w, nil
}

// newPersistentWrite opens a new stream for the destination, with protobuf
// records when its column names allow.
func (s *Sink) newPersistentWrite(ctx context.Context, destination, table string, enc encoders) (*persistentWrite, error) {
	version := enc.newVersion()
	records, descriptor, err := enc.forVersion(version)
	if err != nil {
		return nil, fmt.Errorf("databrickszerobus sink: %s: %w", table, err)
	}
	stream, err := s.openPersistent(ctx, table, "", descriptor)
	if err != nil {
		return nil, s.withSetupErrors(fmt.Errorf("databrickszerobus sink: open persistent stream for %s: %w", table, err))
	}
	w := &persistentWrite{stream: stream, enc: records, version: version, last: -1, next: 0}
	s.persistent.writes[destination] = w
	return w, nil
}

// resumePersistent resumes a stream, waiting a bounded time for a session that
// still holds it to let go.
func (s *Sink) resumePersistent(ctx context.Context, table, id string, descriptor []byte) (persistentStream, error) {
	p := s.persistent
	var err error
	for attempt := 1; attempt <= p.attempts; attempt++ {
		var stream persistentStream
		stream, err = s.openPersistent(ctx, table, id, descriptor)
		if err == nil {
			return stream, nil
		}
		if !errors.Is(err, errResumeRetryable) || attempt == p.attempts {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(p.wait):
		}
	}
	return nil, s.withSetupErrors(fmt.Errorf("databrickszerobus sink: resume persistent stream %s for %s: %w", id, table, err))
}

// openPersistent creates or resumes a stream, waiting for the SDK until ctx
// ends. A stream the SDK opens after that is closed.
func (s *Sink) openPersistent(ctx context.Context, table, id string, descriptor []byte) (persistentStream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return awaitSDK(ctx, s.persistent, func() (persistentStream, error) {
		return s.client.OpenPersistent(ctx, table, id, descriptor)
	}, func(stream persistentStream, err error) {
		if err == nil {
			_ = stream.Close()
		}
	})
}

// finishPersistent flushes and closes every persistent stream of the write,
// waiting until ctx ends. With flush unset it only closes them, which still
// delivers what the SDK queued. Streams that ctx outlives are closed in the
// background, and so are the ones after them.
func (s *Sink) finishPersistent(ctx context.Context, flush bool) error {
	p := s.exactlyOnce()
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	defer clear(p.writes)
	writes := maps.Clone(p.writes)
	_, err := awaitSDK(ctx, p, func() (struct{}, error) {
		var errs []string
		for destination, w := range writes {
			if flush && ctx.Err() == nil {
				if err := w.stream.Flush(); err != nil {
					errs = append(errs, fmt.Sprintf("flush %q: %v", destination, err))
					_ = w.stream.Close()
					continue
				}
			}
			if err := w.stream.Close(); err != nil && flush {
				errs = append(errs, fmt.Sprintf("close stream %q: %v", destination, err))
			}
		}
		if len(errs) > 0 {
			return struct{}{}, fmt.Errorf("databrickszerobus sink: %s", strings.Join(errs, "; "))
		}
		return struct{}{}, nil
	}, nil)
	if err != nil && flush {
		return err
	}
	return nil
}

// awaitSDK runs call and returns its result, or ctx's error once ctx ends
// first. The SDK's stream calls take no context, so a call that ctx outlives
// goes on in the background, and abandon, when set, gets its result.
func awaitSDK[T any](ctx context.Context, p *persistentState, call func() (T, error), abandon func(T, error)) (T, error) {
	type result struct {
		value T
		err   error
	}
	done := make(chan result)
	gone := make(chan struct{})
	go func() {
		value, err := call()
		select {
		case done <- result{value, err}:
		case <-gone:
			if abandon != nil {
				abandon(value, err)
			}
			p.background.Done()
		}
	}()
	var zero T
	select {
	case r := <-done:
		// The result and the end of ctx can arrive together, and select may
		// take either. A caller whose ctx ended must not use what it opened.
		if err := ctx.Err(); err != nil && abandon != nil {
			p.abandoned.Store(true)
			p.background.Add(1)
			go func() {
				defer p.background.Done()
				abandon(r.value, r.err)
			}()
			return zero, err
		}
		return r.value, r.err
	case <-ctx.Done():
		p.abandoned.Store(true)
		p.background.Add(1)
		close(gone)
		return zero, ctx.Err()
	}
}
