package zerobus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/connectors/databricks/internal/connection"
	"github.com/galaxy-io/filament/connectors/databricks/internal/protorow"
	"github.com/galaxy-io/filament/rowmodel"
)

// fakePersistentServer keeps persistent streams the way Zerobus does: records
// commit on flush or close, a resume reports the last committed offset, a
// stream one session holds refuses another, and a stream keeps its record type.
type fakePersistentServer struct {
	streams map[string]*fakeServerStream
	created int
	// busy refuses that many resumes as if another session held the stream.
	busy int
	// skew shifts every offset the server assigns, and flushErr fails every
	// flush.
	skew     int64
	flushErr error
	// openGate and flushGate, when set, hold every open and flush until
	// they are closed, as a server that stopped answering does.
	openGate, flushGate chan struct{}
}

type fakeServerStream struct {
	table     string
	json      bool
	committed [][]byte
	open      bool
}

func (f *fakePersistentServer) open(table, id string, descriptor []byte) (persistentStream, error) {
	if f.openGate != nil {
		<-f.openGate
	}
	if f.streams == nil {
		f.streams = map[string]*fakeServerStream{}
	}
	if id == "" {
		f.created++
		id = fmt.Sprintf("stream-%d", f.created)
		f.streams[id] = &fakeServerStream{table: table, json: descriptor == nil, open: true}
		return &fakePersistent{server: f, id: id}, nil
	}
	st, ok := f.streams[id]
	if !ok || st.table != table {
		return nil, errors.New("no such stream")
	}
	if st.json != (descriptor == nil) {
		return nil, errors.New("record type mismatch: code 4039")
	}
	if f.busy > 0 || st.open {
		if f.busy > 0 {
			f.busy--
		}
		return nil, fmt.Errorf("%w: code 14006", errResumeRetryable)
	}
	st.open = true
	return &fakePersistent{server: f, id: id, resumed: true}, nil
}

// userIDs returns the ids of the committed records of every stream for table,
// in the order the streams were created.
func (f *fakePersistentServer) userIDs(t *testing.T, table string) []int64 {
	t.Helper()
	var out []int64
	for i := 1; i <= f.created; i++ {
		st := f.streams[fmt.Sprintf("stream-%d", i)]
		if st == nil || st.table != table {
			continue
		}
		for _, r := range st.committed {
			out = append(out, recordID(t, r, st.json))
		}
	}
	return out
}

// recordID reads the id of a users record: field 1 of a protobuf record, or
// the id key of a JSON one.
func recordID(t *testing.T, record []byte, isJSON bool) int64 {
	t.Helper()
	if isJSON {
		var row struct{ ID int64 }
		if err := json.Unmarshal(record, &row); err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	num, typ, n := protowire.ConsumeTag(record)
	if n < 0 || num != 1 || typ != protowire.VarintType {
		t.Fatalf("record %x does not start with the id", record)
	}
	v, m := protowire.ConsumeVarint(record[n:])
	if m < 0 {
		t.Fatalf("record %x has a malformed id", record)
	}
	return int64(v)
}

type fakePersistent struct {
	server  *fakePersistentServer
	id      string
	resumed bool
	pending [][]byte
}

func (s *fakePersistent) stream() *fakeServerStream { return s.server.streams[s.id] }
func (s *fakePersistent) ID() string                { return s.id }
func (s *fakePersistent) Watermark() (int64, bool) {
	n := len(s.stream().committed)
	return int64(n - 1), s.resumed && n > 0
}

func (s *fakePersistent) Ingest(record []byte) (int64, error) {
	s.pending = append(s.pending, append([]byte(nil), record...))
	return int64(len(s.stream().committed)+len(s.pending)-1) + s.server.skew, nil
}

func (s *fakePersistent) Flush() error {
	if s.server.flushGate != nil {
		<-s.server.flushGate
	}
	if s.server.flushErr != nil {
		return s.server.flushErr
	}
	st := s.stream()
	st.committed = append(st.committed, s.pending...)
	s.pending = nil
	return nil
}

func (s *fakePersistent) Close() error {
	_ = s.Flush()
	s.stream().open = false
	return nil
}

// eosWrite is one exactly_once boundary of the sink against the fake server:
// a fresh instance, as a continuous run gets for each epoch. The runner opens
// each write as a bounded one, so only ResumeEvidence says it is continuous.
type eosWrite struct {
	t    *testing.T
	sink *Sink
}

func openEOS(t *testing.T, server *fakePersistentServer, certified map[string]filament.ResumedEvidence) eosWrite {
	t.Helper()
	fc := &fakeClient{persistent: server}
	s := &Sink{newClient: func(connection.Resolved, string) (ingestClient, error) { return fc, nil }}
	run := filament.RunSpec{
		Run:           "run-1",
		Sink:          filament.Ref{Connector: sinkName, Config: map[string]any{"workspace_url": "https://dbc-test.cloud.databricks.com", "zerobus_endpoint": "1234.zerobus.us-west-2.cloud.databricks.com", "client_id": "app-id", "client_secret": "secret", "catalog": "main", "schema": "sales", "delivery": "exactly_once"}},
		WritePolicies: map[string]filament.WritePolicy{"": filament.WritePolicyForIngestion(filament.IngestionFullAppend)},
		Options:       filament.RunOptions{Execution: filament.ExecutionBounded},
	}
	ctx := context.Background()
	if err := s.Open(ctx, run); err != nil {
		t.Fatal(err)
	}
	s.persistent.wait = time.Millisecond
	if err := s.EnsureSchema(ctx, "users", testSchema()); err != nil {
		t.Fatal(err)
	}
	if err := s.ResumeEvidence(ctx, certified); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	return eosWrite{t: t, sink: s}
}

// apply writes users with ids, in batches of the given sizes.
func (w eosWrite) apply(ids []int64, sizes ...int) error {
	w.t.Helper()
	policy := filament.WritePolicyForIngestion(filament.IngestionFullAppend)
	policy.Resource = "users"
	seq := uint64(0)
	for _, size := range sizes {
		chunk := ids[:size]
		ids = ids[size:]
		b := usersBatch(w.t, chunk)
		seq++
		b.Seq = seq
		_, err := w.sink.Apply(context.Background(), b, filament.ApplyOptions{Policy: policy})
		b.Release()
		if err != nil {
			return err
		}
	}
	return nil
}

// commit reports the write's evidence, commits and closes it, and returns the
// evidence as the runner would resume the next write with it.
func (w eosWrite) commit(repeats bool) map[string]filament.ResumedEvidence {
	w.t.Helper()
	evidence, err := w.sink.Evidence()
	if err != nil {
		w.t.Fatal(err)
	}
	ctx := context.Background()
	if err := w.sink.Commit(ctx); err != nil {
		w.t.Fatal(err)
	}
	if err := w.sink.Close(ctx); err != nil {
		w.t.Fatal(err)
	}
	out := map[string]filament.ResumedEvidence{}
	for destination, e := range evidence {
		out[destination] = filament.ResumedEvidence{Evidence: e, Repeats: repeats}
	}
	return out
}

// sameAttempt hands evidence on to the next epoch of the attempt that
// certified it, without Repeats.
func sameAttempt(evidence map[string]filament.ResumedEvidence) map[string]filament.ResumedEvidence {
	out := map[string]filament.ResumedEvidence{}
	for destination, e := range evidence {
		out[destination] = filament.ResumedEvidence{Evidence: e.Evidence, ThisAttempt: true}
	}
	return out
}

func usersBatch(t *testing.T, ids []int64) *arrowbatch.Batch {
	t.Helper()
	rb := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(testSchema()))
	defer rb.Release()
	for _, id := range ids {
		rb.Field(0).(*array.Int64Builder).Append(id)
		rb.Field(1).(*array.StringBuilder).Append(fmt.Sprintf("u%d", id))
	}
	b := arrowbatch.NewBatch(rb.NewRecord(), arrowbatch.Operations{})
	b.Resource = "users"
	return b
}

func ids(from, to int64) []int64 {
	var out []int64
	for i := from; i <= to; i++ {
		out = append(out, i)
	}
	return out
}

func offsetOf(t *testing.T, evidence map[string]filament.ResumedEvidence) streamEvidence {
	t.Helper()
	var e streamEvidence
	if err := json.Unmarshal(evidence["users"].Evidence.Payload, &e); err != nil {
		t.Fatal(err)
	}
	return e
}

// The case exactly_once exists for. Epoch 2 lands and its certification is
// lost. The replay starts from epoch 1's evidence and the same rows, in other
// batches, and skips what landed, so every row lands once.
func TestExactlyOnceReplaySkipsLandedRows(t *testing.T) {
	server := &fakePersistentServer{}
	first := openEOS(t, server, nil)
	if err := first.apply(ids(1, 3), 3); err != nil {
		t.Fatal(err)
	}
	certified := first.commit(true)
	if e := offsetOf(t, certified); e.Table != "main.sales.users" || e.Stream != "stream-1" || e.Offset != 2 || certified["users"].Evidence.Version != evidenceProto {
		t.Fatalf("first evidence = %+v, version %d", e, certified["users"].Evidence.Version)
	}
	lost := openEOS(t, server, certified)
	if err := lost.apply(ids(4, 6), 3); err != nil {
		t.Fatal(err)
	}
	_ = lost.commit(true) // committed, never certified
	replay := openEOS(t, server, certified)
	if err := replay.apply(ids(4, 8), 1, 4); err != nil {
		t.Fatal(err)
	}
	next := replay.commit(true)
	if got, want := server.userIDs(t, "main.sales.users"), ids(1, 8); !reflect.DeepEqual(got, want) {
		t.Fatalf("table rows = %v, want %v", got, want)
	}
	if e := offsetOf(t, next); e.Stream != "stream-1" || e.Offset != 7 || server.created != 1 {
		t.Fatalf("evidence after replay = %+v, streams created %d", e, server.created)
	}
}

// A replay shorter than what landed skips all of it, and the next write goes
// on skipping from where that one stopped.
func TestExactlyOnceShortReplayCarriesTheSkip(t *testing.T) {
	server := &fakePersistentServer{}
	first := openEOS(t, server, nil)
	if err := first.apply(ids(1, 2), 2); err != nil {
		t.Fatal(err)
	}
	certified := first.commit(true)
	lost := openEOS(t, server, certified)
	if err := lost.apply(ids(3, 7), 5); err != nil {
		t.Fatal(err)
	}
	_ = lost.commit(true)
	short := openEOS(t, server, certified)
	if err := short.apply(ids(3, 4), 2); err != nil {
		t.Fatal(err)
	}
	certified = short.commit(true)
	if e := offsetOf(t, certified); e.Offset != 3 {
		t.Fatalf("short replay evidence = %+v, want offset 3", e)
	}
	rest := openEOS(t, server, certified)
	if err := rest.apply(ids(5, 9), 5); err != nil {
		t.Fatal(err)
	}
	_ = rest.commit(true)
	if got, want := server.userIDs(t, "main.sales.users"), ids(1, 9); !reflect.DeepEqual(got, want) {
		t.Fatalf("table rows = %v, want %v", got, want)
	}
}

// Without Repeats the replay may hold other rows, so the sink lands all of
// them again, on a new stream.
func TestExactlyOnceWithoutRepeatsLandsEveryRow(t *testing.T) {
	server := &fakePersistentServer{}
	first := openEOS(t, server, nil)
	if err := first.apply(ids(1, 2), 2); err != nil {
		t.Fatal(err)
	}
	certified := first.commit(false)
	lost := openEOS(t, server, certified)
	if err := lost.apply(ids(3, 4), 2); err != nil {
		t.Fatal(err)
	}
	_ = lost.commit(false)
	replay := openEOS(t, server, certified)
	if err := replay.apply([]int64{3}, 1); err != nil {
		t.Fatal(err)
	}
	next := replay.commit(false)
	if got, want := server.userIDs(t, "main.sales.users"), []int64{1, 2, 3, 4, 3}; !reflect.DeepEqual(got, want) {
		t.Fatalf("table rows = %v, want %v", got, want)
	}
	if e := offsetOf(t, next); e.Stream != "stream-3" || e.Offset != 0 || server.created != 3 {
		t.Fatalf("evidence = %+v, streams created %d; want a new stream for each write", e, server.created)
	}
}

// A worker froze in the lost epoch before any of its rows reached the server,
// and its replay without Repeats held other rows. When the frozen worker's SDK
// recovers the certified stream and appends what it queued, a later replay
// with Repeats must not take that row for one of its own.
func TestExactlyOnceFrozenWorkerCannotShiftALaterSkip(t *testing.T) {
	server := &fakePersistentServer{}
	first := openEOS(t, server, nil)
	if err := first.apply(ids(1, 2), 2); err != nil {
		t.Fatal(err)
	}
	certified := first.commit(false)
	replay := openEOS(t, server, certified)
	if err := replay.apply([]int64{31}, 1); err != nil {
		t.Fatal(err)
	}
	certified = replay.commit(true)
	if e := offsetOf(t, certified); e.Stream != "stream-2" || e.Offset != 0 {
		t.Fatalf("evidence after the replay = %+v, want a new stream", e)
	}
	// The frozen worker's SDK appends a row it queued to the stream it had.
	old := server.streams["stream-1"]
	old.committed = append(old.committed, old.committed[len(old.committed)-1])
	later := openEOS(t, server, certified)
	if err := later.apply([]int64{50, 60}, 2); err != nil {
		t.Fatal(err)
	}
	next := later.commit(true)
	if got, want := server.userIDs(t, "main.sales.users"), []int64{1, 2, 2, 31, 50, 60}; !reflect.DeepEqual(got, want) {
		t.Fatalf("table rows = %v, want %v", got, want)
	}
	if e := offsetOf(t, next); e.Stream != "stream-2" || e.Offset != 2 || server.created != 2 {
		t.Fatalf("evidence = %+v, streams created %d", e, server.created)
	}
}

// A version 1 stream, which an earlier release created with JSON records,
// resumes with JSON records, since Zerobus refuses another record type. The
// replay skips what landed as with any stream.
func TestExactlyOnceResumesAJSONStreamWithJSON(t *testing.T) {
	server := &fakePersistentServer{created: 1, streams: map[string]*fakeServerStream{"stream-1": {table: "main.sales.users", json: true, committed: [][]byte{
		[]byte(`{"id":1,"name":"u1"}`), []byte(`{"id":2,"name":"u2"}`), []byte(`{"id":3,"name":"u3"}`),
	}}}}
	certified := map[string]filament.ResumedEvidence{"users": {Evidence: filament.ReceiptEvidence{Format: evidenceFormat, Version: evidenceJSON, Payload: []byte(`{"table":"main.sales.users","stream":"stream-1","offset":1}`)}, Repeats: true}}
	replay := openEOS(t, server, certified)
	if err := replay.apply(ids(3, 5), 3); err != nil {
		t.Fatal(err)
	}
	next := replay.commit(true)
	if got, want := server.userIDs(t, "main.sales.users"), ids(1, 5); !reflect.DeepEqual(got, want) {
		t.Fatalf("table rows = %v, want %v", got, want)
	}
	if e := offsetOf(t, next); e.Stream != "stream-1" || e.Offset != 4 || next["users"].Evidence.Version != evidenceJSON || server.created != 1 {
		t.Fatalf("evidence = %+v, version %d, streams created %d", e, next["users"].Evidence.Version, server.created)
	}
}

// Zerobus takes protobuf records only for column names of letters, digits and
// underscores, so a table with another name gets a stream of JSON records.
func TestExactlyOnceUsesJSONForNamesProtobufRefuses(t *testing.T) {
	ctx := context.Background()
	server := &fakePersistentServer{}
	s := openTestSink(t, &fakeClient{persistent: server}, map[string]any{"delivery": "exactly_once"})
	rs := testSchema()
	rs.Fields[1].Name = "full name"
	if err := s.EnsureSchema(ctx, "users", rs); err != nil {
		t.Fatal(err)
	}
	if err := s.ResumeEvidence(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	b := testBatch(t, rs)
	defer b.Release()
	b.Seq = 1
	policy := filament.WritePolicyForIngestion(filament.IngestionFullAppend)
	policy.Resource = "users"
	if _, err := s.Apply(ctx, b, filament.ApplyOptions{Policy: policy}); err != nil {
		t.Fatal(err)
	}
	evidence, err := s.Evidence()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if v := evidence["users"].Version; v != evidenceJSON || !server.streams["stream-1"].json {
		t.Fatalf("evidence version %d, JSON stream %v; want a version 1 stream of JSON records", v, server.streams["stream-1"].json)
	}
	if got := server.userIDs(t, "main.sales.users"); !reflect.DeepEqual(got, []int64{1, 2}) {
		t.Fatalf("table rows = %v", got)
	}
}

// Evidence that names another table opens a new stream. A malformed payload
// or an unknown version fails before any write.
func TestExactlyOnceEvidenceForAnotherTable(t *testing.T) {
	server := &fakePersistentServer{}
	other := map[string]filament.ResumedEvidence{"users": {Evidence: filament.ReceiptEvidence{Format: evidenceFormat, Version: evidenceProto, Payload: []byte(`{"table":"main.sales.people","stream":"stream-9","offset":4}`)}, Repeats: true}}
	w := openEOS(t, server, other)
	if err := w.apply(ids(1, 1), 1); err != nil {
		t.Fatal(err)
	}
	if e := offsetOf(t, w.commit(true)); e.Stream != "stream-1" || e.Offset != 0 {
		t.Fatalf("evidence = %+v, want a new stream", e)
	}
	s := &Sink{persistent: newPersistentState(), catalog: "main", schema: "sales"}
	for name, r := range map[string]filament.ResumedEvidence{
		"malformed": {Evidence: filament.ReceiptEvidence{Format: evidenceFormat, Version: evidenceProto, Payload: []byte(`{`)}},
		"version":   {Evidence: filament.ReceiptEvidence{Format: evidenceFormat, Version: 9, Payload: []byte(`{}`)}},
	} {
		if err := s.ResumeEvidence(context.Background(), map[string]filament.ResumedEvidence{"users": r}); err == nil {
			t.Fatalf("%s evidence accepted", name)
		}
	}
}

// A stream another session still holds is retried a bounded number of times.
func TestExactlyOnceResumeRetriesABusyStream(t *testing.T) {
	server := &fakePersistentServer{}
	first := openEOS(t, server, nil)
	if err := first.apply(ids(1, 1), 1); err != nil {
		t.Fatal(err)
	}
	certified := first.commit(true)
	server.busy = resumeAttempts - 1
	w := openEOS(t, server, certified)
	if err := w.apply(ids(2, 2), 1); err != nil {
		t.Fatalf("resume after %d refusals: %v", resumeAttempts-1, err)
	}
	_ = w.commit(true)
	server.busy = resumeAttempts
	stuck := openEOS(t, server, certified)
	if err := stuck.apply(ids(3, 3), 1); err == nil || !errors.Is(err, errResumeRetryable) {
		t.Fatalf("resume of a held stream = %v", err)
	}
}

// Batches of one table out of order would break the skip, so they fail.
func TestExactlyOnceRejectsOutOfOrderBatches(t *testing.T) {
	w := openEOS(t, &fakePersistentServer{}, nil)
	policy := filament.WritePolicyForIngestion(filament.IngestionFullAppend)
	policy.Resource = "users"
	for i, seq := range []uint64{2, 1} {
		b := usersBatch(t, ids(int64(i), int64(i)))
		b.Seq = seq
		_, err := w.sink.Apply(context.Background(), b, filament.ApplyOptions{Policy: policy})
		b.Release()
		if seq == 1 && (err == nil || !strings.Contains(err.Error(), "ordered writes")) {
			t.Fatalf("out of order batch: %v", err)
		}
	}
}

// A bounded run never calls ResumeEvidence, so with exactly_once delivery it
// still lands through the Arrow Flight stream EnsureSchema opened.
func TestExactlyOnceBoundedRunUsesArrow(t *testing.T) {
	ctx := context.Background()
	fc := &fakeClient{persistent: &fakePersistentServer{}}
	s := openTestSink(t, fc, map[string]any{"delivery": "exactly_once"})
	if !s.KeepsEvidence() {
		t.Fatal("exactly_once delivery keeps no evidence")
	}
	rs := testSchema()
	if err := s.EnsureSchema(ctx, "users", rs); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	b := testBatch(t, rs)
	defer b.Release()
	policy := filament.WritePolicyForIngestion(filament.IngestionFullAppend)
	policy.Resource = "users"
	if _, err := s.Apply(ctx, b, filament.ApplyOptions{Policy: policy}); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	st := fc.streams["main.sales.users"]
	if st == nil || len(st.ingested) != 1 || st.flushed != 1 {
		t.Fatalf("arrow stream = %+v, want one batch ingested and flushed", st)
	}
	if n := len(fc.persistent.streams); n != 0 {
		t.Fatalf("bounded run opened %d persistent streams", n)
	}
	if evidence, err := s.Evidence(); err != nil || len(evidence) != 0 {
		t.Fatalf("bounded run evidence = %v, %v", evidence, err)
	}
	if err := s.Validate(filament.NewConfig(map[string]any{"workspace_url": "https://x.cloud.databricks.com", "zerobus_endpoint": "e", "client_id": "a", "client_secret": "b", "catalog": "c", "delivery": "twice"})); err == nil {
		t.Fatal("unknown delivery accepted")
	}
}

// Parallel writers of a bounded exactly_once write share the resource's one
// Arrow stream, and another resource's EnsureSchema can run beside them.
func TestExactlyOnceBoundedRunSharesOneArrowStream(t *testing.T) {
	ctx := context.Background()
	fc := &fakeClient{persistent: &fakePersistentServer{}}
	s := openTestSink(t, fc, map[string]any{"delivery": "exactly_once"})
	rs := testSchema()
	if err := s.EnsureSchema(ctx, "users", rs); err != nil {
		t.Fatal(err)
	}
	policy := filament.WritePolicyForIngestion(filament.IngestionFullAppend)
	policy.Resource = "users"
	const writers = 8
	var wg sync.WaitGroup
	errs := make(chan error, writers+1)
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b := testBatch(t, rs)
			defer b.Release()
			if _, err := s.Apply(ctx, b, filament.ApplyOptions{Policy: policy}); err != nil {
				errs <- err
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := s.EnsureSchema(ctx, "orders", rs); err != nil {
			errs <- err
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if err := s.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	opened := 0
	for _, table := range fc.opened {
		if table == "main.sales.users" {
			opened++
		}
	}
	st := fc.streams["main.sales.users"]
	if opened != 1 || st == nil {
		t.Fatalf("opened %d users streams, want one", opened)
	}
	if len(st.ingested) != writers || st.flushed != 1 {
		t.Fatalf("users stream ingested %d batches and flushed %d times, want %d and once", len(st.ingested), st.flushed, writers)
	}
}

// Opening the Arrow stream is what checks a schema against the Delta table, so
// exactly_once opens it too and fails on a mismatch. Once a continuous run
// resumes, the stream has done its job and closes, also for a schema ensured
// later in the write.
func TestExactlyOnceChecksTheSchemaWithArrow(t *testing.T) {
	ctx := context.Background()
	fc := &fakeClient{persistent: &fakePersistentServer{}}
	s := openTestSink(t, fc, map[string]any{"delivery": "exactly_once"})
	if err := s.EnsureSchema(ctx, "users", testSchema()); err != nil {
		t.Fatal(err)
	}
	if err := s.ResumeEvidence(ctx, nil); err != nil {
		t.Fatal(err)
	}
	orders := testSchema()
	orders.Resource = "orders"
	if err := s.EnsureSchema(ctx, "orders", orders); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"main.sales.users", "main.sales.orders"} {
		if st := fc.streams[table]; st == nil || st.closed != 1 || len(st.ingested) != 0 {
			t.Fatalf("arrow stream for %s = %+v, want opened and closed without data", table, st)
		}
	}
	fc.openErr = errors.New("Schema comparison failed")
	mismatched := openTestSink(t, fc, map[string]any{"delivery": "exactly_once"})
	if err := mismatched.EnsureSchema(ctx, "users", testSchema()); err == nil || !strings.Contains(err.Error(), "Schema comparison failed") {
		t.Fatalf("mismatched schema = %v", err)
	}
}

// The guards that keep a replay from skipping or misnumbering rows fail the
// epoch: a stream whose committed offset is behind the certified one, a
// server that assigns another offset than the sink counts, and a failed flush.
func TestExactlyOnceGuardsFailTheEpoch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		behind bool
		skew   int64
		flush  error
		want   string
	}{
		{name: "watermark behind", behind: true, want: "behind the certified"},
		{name: "offset skew", skew: 1, want: "got offset 4, want 3"},
		{name: "flush error", flush: errors.New("flush failed"), want: "flush failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &fakePersistentServer{}
			first := openEOS(t, server, nil)
			if err := first.apply(ids(1, 3), 3); err != nil {
				t.Fatal(err)
			}
			certified := first.commit(true)
			if tc.behind {
				certified["users"] = filament.ResumedEvidence{Evidence: filament.ReceiptEvidence{Format: evidenceFormat, Version: evidenceProto, Payload: []byte(`{"table":"main.sales.users","stream":"stream-1","offset":5}`)}, Repeats: true}
			}
			server.skew, server.flushErr = tc.skew, tc.flush
			w := openEOS(t, server, certified)
			err := w.apply(ids(4, 4), 1)
			if err == nil {
				err = w.sink.Commit(context.Background())
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// With the default at_least_once delivery the sink keeps no evidence, so a
// continuous run treats it as a sink without the contract.
func TestAtLeastOnceKeepsNoEvidence(t *testing.T) {
	for _, delivery := range []any{nil, "at_least_once"} {
		extra := map[string]any{}
		if delivery != nil {
			extra["delivery"] = delivery
		}
		if s := openTestSink(t, &fakeClient{}, extra); s.KeepsEvidence() {
			t.Fatalf("delivery %v keeps evidence", delivery)
		}
	}
}

// Zerobus reads JSON records against the Delta table, so temporal values are
// integers and decimals, binaries, JSON and non-finite floats are strings.
func TestRowEncoderUsesZerobusForms(t *testing.T) {
	model := rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{
		{Name: "flag", Logical: rowmodel.LogicalBool},
		{Name: "small", Logical: rowmodel.LogicalInt16},
		{Name: "amount", Logical: rowmodel.LogicalDecimal, Precision: 10, Scale: 2},
		{Name: "doc", Logical: rowmodel.LogicalJSON},
		{Name: "raw", Logical: rowmodel.LogicalBytes},
		{Name: "day", Logical: rowmodel.LogicalDate},
		{Name: "at", Logical: rowmodel.LogicalTimestampTZ},
		{Name: "at_ntz", Logical: rowmodel.LogicalTimestamp},
		{Name: "ratio", Logical: rowmodel.LogicalFloat64, Nullable: true},
		{Name: "name", Logical: rowmodel.LogicalString, Nullable: true},
	}}
	schema := arrowbatch.Schema(model)
	rb := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer rb.Release()
	rb.Field(0).(*array.BooleanBuilder).Append(true)
	rb.Field(1).(*array.Int16Builder).Append(-3)
	rb.Field(2).(*array.Decimal128Builder).Append(decimal128.FromI64(1234))
	rb.Field(3).(*array.StringBuilder).Append(`{"a":1}`)
	rb.Field(4).(*array.BinaryBuilder).Append([]byte("hi"))
	rb.Field(5).(*array.Date32Builder).Append(arrow.Date32(20432))
	rb.Field(6).(*array.TimestampBuilder).Append(arrow.Timestamp(1765400000000000))
	rb.Field(7).(*array.TimestampBuilder).Append(arrow.Timestamp(1765400000000001))
	rb.Field(8).AppendNull()
	rb.Field(9).(*array.StringBuilder).Append("a \"quote\"\n")
	rec := rb.NewRecord()
	defer rec.Release()
	enc, err := newRowEncoder(schema)
	if err != nil {
		t.Fatal(err)
	}
	got, err := enc.AppendRow(nil, rec, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"flag":true,"small":-3,"amount":"12.34","doc":"{\"a\":1}","raw":"aGk=","day":20432,"at":1765400000000000,"at_ntz":1765400000000001,"ratio":null,"name":"a \"quote\"\n"}`
	if string(got) != want {
		t.Fatalf("row =\n%s\nwant\n%s", got, want)
	}
	if _, err := newRowEncoder(arrowbatch.Schema(rowmodel.Schema{Fields: []rowmodel.Field{{Name: "t", Logical: rowmodel.LogicalTime}}})); err == nil {
		t.Fatal("time of day accepted")
	}
	floats := arrowbatch.Schema(rowmodel.Schema{Fields: []rowmodel.Field{{Name: "d", Logical: rowmodel.LogicalFloat64}, {Name: "f", Logical: rowmodel.LogicalFloat32}}})
	fb := array.NewRecordBuilder(memory.DefaultAllocator, floats)
	defer fb.Release()
	fb.Field(0).(*array.Float64Builder).AppendValues([]float64{math.NaN(), math.Inf(-1)}, nil)
	fb.Field(1).(*array.Float32Builder).AppendValues([]float32{float32(math.Inf(1)), 2.5}, nil)
	frec := fb.NewRecord()
	defer frec.Release()
	fenc, err := newRowEncoder(floats)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{`{"d":"NaN","f":"Infinity"}`, `{"d":"-Infinity","f":2.5}`} {
		if got, err := fenc.AppendRow(nil, frec, i); err != nil || string(got) != want {
			t.Fatalf("float row %d = %s, %v, want %s", i, got, err, want)
		}
	}
}

// BenchmarkRecordEncoders compares the client cost and size of the JSON and
// protobuf record of one row with the integration test's column types.
func BenchmarkRecordEncoders(b *testing.B) {
	model := rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "name", Logical: rowmodel.LogicalString, Nullable: true},
		{Name: "day", Logical: rowmodel.LogicalDate, Nullable: true},
		{Name: "at", Logical: rowmodel.LogicalTimestampTZ, Nullable: true},
		{Name: "amount", Logical: rowmodel.LogicalDecimal, Precision: 10, Scale: 2, Nullable: true},
		{Name: "ratio", Logical: rowmodel.LogicalFloat64, Nullable: true},
	}}
	schema := arrowbatch.Schema(model)
	rb := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer rb.Release()
	rb.Field(0).(*array.Int64Builder).Append(1797437854)
	rb.Field(1).(*array.StringBuilder).Append("customer-42")
	rb.Field(2).(*array.Date32Builder).Append(arrow.Date32(20432))
	rb.Field(3).(*array.TimestampBuilder).Append(arrow.Timestamp(1765400000000000))
	rb.Field(4).(*array.Decimal128Builder).Append(decimal128.FromI64(123456))
	rb.Field(5).(*array.Float64Builder).Append(0.125)
	rec := rb.NewRecord()
	defer rec.Release()
	jsonEnc, err := newRowEncoder(schema)
	if err != nil {
		b.Fatal(err)
	}
	protoEnc, err := protorow.New(schema)
	if err != nil {
		b.Fatal(err)
	}
	for _, bc := range []struct {
		name string
		enc  recordEncoder
	}{{"json", jsonEnc}, {"proto", protoEnc}} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			var buf []byte
			for b.Loop() {
				if buf, err = bc.enc.AppendRow(buf[:0], rec, 0); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(buf)), "bytes/record")
		})
	}
}

// Commit stops waiting for a flush the server doesn't answer once its context
// ends. The streams are closed in the background, and the SDK client is freed
// only after that.
func TestExactlyOnceCommitStopsWaitingWhenTheContextEnds(t *testing.T) {
	server := &fakePersistentServer{}
	w := openEOS(t, server, nil)
	if err := w.apply(ids(1, 2), 2); err != nil {
		t.Fatal(err)
	}
	server.flushGate = make(chan struct{})
	fc := w.sink.client.(*fakeClient)
	fc.closedCh = make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := w.sink.Commit(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("commit = %v, want the context's error", err)
	}
	if err := w.sink.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fc.closed != 0 {
		t.Fatal("the SDK client was freed while a stream call still ran")
	}
	close(server.flushGate)
	<-fc.closedCh
	if st := server.streams["stream-1"]; st.open || len(st.committed) != 2 {
		t.Fatalf("stream open %v with %d records, want closed with 2", st.open, len(st.committed))
	}
}

// A stream the SDK opens after the caller stopped waiting is closed, so it
// doesn't hold the stream from the next attempt.
func TestExactlyOnceOpenStopsWaitingWhenTheContextEnds(t *testing.T) {
	server := &fakePersistentServer{}
	w := openEOS(t, server, nil)
	server.openGate = make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	policy := filament.WritePolicyForIngestion(filament.IngestionFullAppend)
	policy.Resource = "users"
	b := usersBatch(t, ids(1, 2))
	b.Seq = 1
	defer b.Release()
	if _, err := w.sink.Apply(ctx, b, filament.ApplyOptions{Policy: policy}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("apply = %v, want the context's error", err)
	}
	close(server.openGate)
	w.sink.persistent.background.Wait()
	if st := server.streams["stream-1"]; st == nil || st.open {
		t.Fatalf("stream opened late = %+v, want it closed", st)
	}
}

// endedContext has ended, but its Done channel never fires: select sees only
// a result that arrived at the same moment.
type endedContext struct{ context.Context }

func (endedContext) Done() <-chan struct{} { return nil }
func (endedContext) Err() error            { return context.Canceled }

// A stream that arrives together with the end of the caller's context is
// closed, never handed to the caller, even when select takes the result.
func TestExactlyOnceOpenThatRacesTheContextEndIsClosed(t *testing.T) {
	p := newPersistentState()
	stream := &fakePersistent{server: &fakePersistentServer{streams: map[string]*fakeServerStream{"stream-1": {open: true}}}, id: "stream-1"}
	got, err := awaitSDK(endedContext{context.Background()}, p, func() (persistentStream, error) {
		return stream, nil
	}, func(s persistentStream, err error) {
		if err == nil {
			_ = s.Close()
		}
	})
	if got != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("awaitSDK = %v, %v; want the context's error", got, err)
	}
	p.background.Wait()
	if stream.stream().open {
		t.Fatal("the stream that raced the context's end was left open")
	}
}

// An attempt that starts without Repeats, as the first attempt of a pipeline
// does during its baseline, writes every epoch to the stream its first write
// opened. When a later certification is lost, the next attempt, with Repeats,
// finds the lost rows on that stream and skips them.
func TestExactlyOnceAttemptWithoutRepeatsKeepsItsStream(t *testing.T) {
	server := &fakePersistentServer{}
	first := openEOS(t, server, nil)
	if err := first.apply(ids(1, 2), 2); err != nil {
		t.Fatal(err)
	}
	certified := first.commit(false)
	second := openEOS(t, server, sameAttempt(certified))
	if err := second.apply(ids(3, 4), 2); err != nil {
		t.Fatal(err)
	}
	certified = second.commit(false)
	if e := offsetOf(t, certified); e.Stream != "stream-1" || e.Offset != 3 {
		t.Fatalf("evidence after the attempt's second epoch = %+v, want the stream its first write opened", e)
	}
	lost := openEOS(t, server, sameAttempt(certified))
	if err := lost.apply(ids(5, 6), 2); err != nil {
		t.Fatal(err)
	}
	_ = lost.commit(false) // committed, never certified
	replay := openEOS(t, server, map[string]filament.ResumedEvidence{"users": {Evidence: certified["users"].Evidence, Repeats: true}})
	if err := replay.apply(ids(5, 7), 3); err != nil {
		t.Fatal(err)
	}
	next := replay.commit(true)
	if got, want := server.userIDs(t, "main.sales.users"), ids(1, 7); !reflect.DeepEqual(got, want) {
		t.Fatalf("table rows = %v, want %v", got, want)
	}
	if e := offsetOf(t, next); e.Stream != "stream-1" || e.Offset != 6 || server.created != 1 {
		t.Fatalf("evidence = %+v, streams created %d", e, server.created)
	}
}

// Only exactly_once needs a source whose replay repeats its rows, so a
// continuous run plans it only with such a source.
func TestExactlyOnceRequiresARepeatableReplay(t *testing.T) {
	s := &Sink{}
	for delivery, want := range map[string]bool{"": false, "at_least_once": false, "exactly_once": true, " exactly_once ": true} {
		got, err := s.RequiresRepeatableReplay(filament.NewConfig(map[string]any{"delivery": delivery}))
		if err != nil || got != want {
			t.Fatalf("delivery %q: %v, %v, want %v", delivery, got, err, want)
		}
	}
	if _, err := s.RequiresRepeatableReplay(filament.NewConfig(map[string]any{"delivery": "twice"})); err == nil {
		t.Fatal("unknown delivery accepted")
	}
}
