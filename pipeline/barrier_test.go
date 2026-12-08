package pipeline

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/telemetry"
)

func boundary(kind rowmodel.ControlKind) rowmodel.Control {
	c := rowmodel.Control{Kind: kind, Domain: rowmodel.DomainKey{Incarnation: "source", Domain: "log"}, Position: rowmodel.Position{Codec: "opaque", Value: []byte("position")}}
	if kind == rowmodel.TxnBegin || kind == rowmodel.TxnEnd {
		c.TxnID = "txn"
	}
	return c
}

func streamForTest(t *testing.T, sink filament.Sink, order filament.Ordering) *Pipeline {
	t.Helper()
	return streamWithPolicy(t, sink, order, filament.WritePolicyForIngestion(filament.IngestionFullReplace))
}

func streamWithPolicy(t *testing.T, sink filament.Sink, order filament.Ordering, policy filament.WritePolicy) *Pipeline {
	t.Helper()
	alloc := memory.NewCheckedAllocator(memory.DefaultAllocator)
	p, err := NewStream(Config{Sink: sink, Allocator: alloc, Options: filament.RunOptions{BatchMaxRows: 100, SnapshotParallelism: 8}, FlushInterval: time.Hour, WritePolicies: map[string]filament.WritePolicy{"": policy}}, order)
	if err != nil {
		t.Fatal(err)
	}
	if p.writers != 1 {
		t.Fatal("stream must have one writer")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	p.Start(ctx)
	t.Cleanup(func() {
		p.CloseIngest(p.Err())
		_ = p.Wait()
		cancel()
		alloc.AssertSize(t, 0)
	})
	return p
}

func streamRow(t *testing.T, w arrowbatch.RowWriter, id int64) {
	t.Helper()
	w.Int64(id)
	w.String("x")
	if err := w.EndRow(rowmodel.Meta{LSN: "bounded-must-not-checkpoint", Coarse: true}); err != nil {
		t.Fatal(err)
	}
}

func streamBuilder(t *testing.T, p *Pipeline, resource string) arrowbatch.RowWriter {
	t.Helper()
	w, err := p.Records().Builder(resource, 0, schema)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestStreamRepeatedBarriersFlushIdleRows(t *testing.T) {
	sink := &fakeSink{}
	p := streamForTest(t, sink, filament.OrderingNone)
	w := streamBuilder(t, p, "users")
	for i := range 2 {
		streamRow(t, w, int64(i))
		control := boundary(rowmodel.ProgressBoundary)
		r, err := p.Barrier(context.Background(), control)
		if err != nil {
			t.Fatal(err)
		}
		control.Position.Value[0] = 'X'
		if r.Sequence != uint64(i+1) || string(r.Boundary.Position.Value) != "position" {
			t.Fatalf("wrong receipt: %+v", r)
		}
		batches := sink.batches()
		if len(batches) != i+1 || batches[i].rows != 1 || batches[i].cursor != nil {
			t.Fatalf("wrong batches: %+v", batches)
		}
	}
	if err := w.Drain(rowmodel.Meta{Coarse: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Barrier(context.Background(), boundary(rowmodel.ProgressBoundary)); err != nil {
		t.Fatal(err)
	}
	if len(sink.batches()) != 2 {
		t.Fatal("control or drain reached sink")
	}
}

type blockingStreamSink struct {
	fakeSink
	entered chan struct{}
	release chan struct{}
}

func (s *blockingStreamSink) Apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	select {
	case <-s.release:
		return s.fakeSink.Apply(ctx, b, opts)
	case <-ctx.Done():
		return filament.WriteReceipt{}, ctx.Err()
	}
}

func TestStreamBarrierWaitsForApply(t *testing.T) {
	sink := &blockingStreamSink{entered: make(chan struct{}, 1), release: make(chan struct{})}
	p := streamForTest(t, sink, filament.OrderingNone)
	result := make(chan error, 1)
	go func() {
		// The same goroutine owns row production and the control.
		err := push(p.Records(), []row{rec("users", 1)})
		if err == nil {
			_, err = p.Barrier(context.Background(), boundary(rowmodel.ProgressBoundary))
		}
		result <- err
	}()
	select {
	case <-sink.entered:
	case <-time.After(time.Second):
		t.Fatal("Apply not reached")
	}
	select {
	case err := <-result:
		t.Fatalf("barrier completed while Apply blocked: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(sink.release)
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("barrier did not complete")
	}
}

func TestStreamBarrierCancellation(t *testing.T) {
	sink := &blockingStreamSink{entered: make(chan struct{}, 1), release: make(chan struct{})}
	p := streamForTest(t, sink, filament.OrderingNone)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		err := push(p.Records(), []row{rec("users", 1)})
		if err == nil {
			_, err = p.Barrier(ctx, boundary(rowmodel.ProgressBoundary))
		}
		result <- err
	}()
	select {
	case <-sink.entered:
	case <-time.After(time.Second):
		t.Fatal("Apply not reached")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation blocked")
	}
	if _, err := p.Barrier(context.Background(), boundary(rowmodel.ProgressBoundary)); err == nil {
		t.Fatal("barrier after cancellation succeeded")
	}
}

func TestStreamBarrierWriteFailures(t *testing.T) {
	for name, sink := range map[string]*fakeSink{"apply": {failOn: 1}, "integrity": {corrupt: true}, "encoded": {encodedIntegrity: true, omitEncoded: true}} {
		t.Run(name, func(t *testing.T) {
			p := streamForTest(t, sink, filament.OrderingNone)
			streamRow(t, streamBuilder(t, p, "users"), 1)
			if _, err := p.Barrier(context.Background(), boundary(rowmodel.ProgressBoundary)); err == nil {
				t.Fatal("failed write accepted")
			}
			if _, err := p.Barrier(context.Background(), boundary(rowmodel.ProgressBoundary)); err == nil {
				t.Fatal("later barrier accepted")
			}
		})
	}
}

func TestStreamEmptyTransaction(t *testing.T) {
	sink := &fakeSink{}
	p := streamForTest(t, sink, filament.OrderingTransaction)
	in := p.Records().(filament.StreamRecordSink)
	for range 2 {
		if err := in.Control(context.Background(), boundary(rowmodel.TxnBegin)); err != nil {
			t.Fatal(err)
		}
		if err := in.Control(context.Background(), boundary(rowmodel.TxnEnd)); err != nil {
			t.Fatal(err)
		}
	}
	if len(sink.batches()) != 0 {
		t.Fatal("empty transaction wrote data")
	}
}

func TestStreamRejectsProgressInsideTransaction(t *testing.T) {
	p := streamForTest(t, &fakeSink{}, filament.OrderingTransaction)
	if _, err := p.Barrier(context.Background(), boundary(rowmodel.TxnBegin)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Barrier(context.Background(), boundary(rowmodel.ProgressBoundary)); err == nil {
		t.Fatal("progress inside transaction accepted")
	}
}

func TestStreamFlushRejectsPartialRow(t *testing.T) {
	p := streamForTest(t, &fakeSink{}, filament.OrderingNone)
	w := streamBuilder(t, p, "users")
	streamRow(t, w, 1)
	w.Int64(2)
	if _, err := p.Barrier(context.Background(), boundary(rowmodel.ProgressBoundary)); err == nil {
		t.Fatal("partial row accepted")
	}
}

func TestStreamStrictResourceSwitch(t *testing.T) {
	sink := &fakeSink{}
	p := streamForTest(t, sink, filament.OrderingGlobalStrict)
	a, b := streamBuilder(t, p, "a"), streamBuilder(t, p, "b")
	streamRow(t, a, 1)
	streamRow(t, b, 2)
	streamRow(t, a, 3)
	if _, err := p.Barrier(context.Background(), boundary(rowmodel.ProgressBoundary)); err != nil {
		t.Fatal(err)
	}
	var resources []string
	for _, batch := range sink.batches() {
		resources = append(resources, batch.resource)
	}
	if !reflect.DeepEqual(resources, []string{"a", "b", "a"}) {
		t.Fatalf("reordered: %v", resources)
	}
}

func TestStreamStrictSwitchRejectsPartialRow(t *testing.T) {
	p := streamForTest(t, &fakeSink{}, filament.OrderingGlobalStrict)
	a, b := streamBuilder(t, p, "a"), streamBuilder(t, p, "b")
	a.Int64(1)
	b.Int64(2)
	if err := b.EndRow(rowmodel.Meta{}); err == nil {
		t.Fatal("mid-row switch accepted")
	}
}

func TestStreamRejectsPartitionScheduling(t *testing.T) {
	for _, order := range []filament.Ordering{"", filament.OrderingPartition, "unknown"} {
		if _, err := NewStream(Config{}, order); err == nil {
			t.Fatalf("accepted %q", order)
		}
	}
	p := New(Config{})
	if _, ok := p.Records().(filament.StreamRecordSink); ok {
		t.Fatal("bounded inlet exposes streaming controls")
	}
	if _, err := p.Barrier(context.Background(), boundary(rowmodel.ProgressBoundary)); err == nil {
		t.Fatal("bounded barrier accepted")
	}
}

func TestStreamCancellationUnblocksOwnerFlush(t *testing.T) {
	sink := &blockingStreamSink{entered: make(chan struct{}, 1), release: make(chan struct{})}
	p := streamForTest(t, sink, filament.OrderingNone)
	// Four partial builders exceed the queue capacity while the first Apply blocks.
	for _, resource := range []string{"a", "b", "c", "d"} {
		streamRow(t, streamBuilder(t, p, resource), 1)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := p.Barrier(ctx, boundary(rowmodel.ProgressBoundary)); result <- err }()
	select {
	case <-sink.entered:
	case <-time.After(time.Second):
		t.Fatal("Apply not reached")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("owner flush did not cancel")
	}
}

func TestStreamClosedWriterDoesNotBlockSwitch(t *testing.T) {
	sink := &fakeSink{}
	p := streamForTest(t, sink, filament.OrderingGlobalStrict)
	a, b := streamBuilder(t, p, "a"), streamBuilder(t, p, "b")
	streamRow(t, a, 1)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	streamRow(t, b, 2)
	if _, err := p.Barrier(context.Background(), boundary(rowmodel.ProgressBoundary)); err != nil {
		t.Fatal(err)
	}
	if len(sink.batches()) != 2 {
		t.Fatal("closed writer lost rows")
	}
}

func TestStreamCloseRejectsOpenTransaction(t *testing.T) {
	alloc := memory.NewCheckedAllocator(memory.DefaultAllocator)
	p, err := NewStream(Config{Sink: &fakeSink{}, Allocator: alloc}, filament.OrderingTransaction)
	if err != nil {
		t.Fatal(err)
	}
	p.Start(context.Background())
	if _, err = p.Barrier(context.Background(), boundary(rowmodel.TxnBegin)); err != nil {
		p.CloseIngest(err)
		_ = p.Wait()
		t.Fatal(err)
	}
	p.CloseIngest(nil)
	if err := p.Wait(); err == nil {
		t.Fatal("clean closure accepted an open transaction")
	}
	alloc.AssertSize(t, 0)
	if _, err := p.Barrier(context.Background(), boundary(rowmodel.TxnEnd)); err == nil {
		t.Fatal("barrier accepted after closure")
	}
}

// baselineSink records truncates and each Apply's KnownNewKeys, in order.
type baselineSink struct {
	fakeSink
	truncateErr error
	log         []string
}

func (s *baselineSink) Truncate(_ context.Context, resource string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log = append(s.log, "truncate "+resource)
	return s.truncateErr
}

func (s *baselineSink) Apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	s.mu.Lock()
	s.log = append(s.log, fmt.Sprintf("apply %s known=%t landing=%s", b.Resource, opts.KnownNewKeys, opts.Landing))
	s.mu.Unlock()
	return s.fakeSink.Apply(ctx, b, opts)
}

func baselineControl(kind rowmodel.ControlKind, resource string) rowmodel.Control {
	c := boundary(kind)
	c.Resource = resource
	if kind == rowmodel.KnownNewKeys {
		c.Landing = resource + "/window"
	}
	return c
}

func TestStreamBaselineControlsReachSinkInOrder(t *testing.T) {
	sink := &baselineSink{}
	p := streamForTest(t, sink, filament.OrderingNone)
	users := streamBuilder(t, p, "users")
	orders := streamBuilder(t, p, "orders")
	barrier := func(c rowmodel.Control) {
		t.Helper()
		if _, err := p.Barrier(context.Background(), c); err != nil {
			t.Fatal(err)
		}
	}
	barrier(boundary(rowmodel.TxnBegin))
	barrier(baselineControl(rowmodel.Truncate, "users"))
	barrier(baselineControl(rowmodel.KnownNewKeys, "users"))
	streamRow(t, users, 1)
	streamRow(t, orders, 2) // not marked
	barrier(boundary(rowmodel.TxnEnd))
	// The mark ends with its transaction.
	barrier(boundary(rowmodel.TxnBegin))
	streamRow(t, users, 3)
	barrier(boundary(rowmodel.TxnEnd))

	want := []string{"truncate users", "apply users known=true landing=users/window", "apply orders known=false landing=", "apply users known=false landing="}
	if !reflect.DeepEqual(sink.log, want) {
		t.Fatalf("sink log = %q, want %q", sink.log, want)
	}
}

func TestStreamKnownNewKeysCoversOnlyInserts(t *testing.T) {
	sink := &baselineSink{}
	policy := filament.WritePolicyForIngestion(filament.IngestionCDCMerge)
	policy.Keys = []string{"id"}
	p := streamWithPolicy(t, sink, filament.OrderingNone, policy)
	users := streamBuilder(t, p, "users")
	for _, c := range []rowmodel.Control{boundary(rowmodel.TxnBegin), baselineControl(rowmodel.KnownNewKeys, "users")} {
		if _, err := p.Barrier(context.Background(), c); err != nil {
			t.Fatal(err)
		}
	}
	users.Int64(1)
	users.String("x")
	if err := users.EndRow(rowmodel.Meta{Op: rowmodel.OpUpdate}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Barrier(context.Background(), boundary(rowmodel.TxnEnd)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"apply users known=false landing="}; !reflect.DeepEqual(sink.log, want) {
		t.Fatalf("sink log = %q, want %q", sink.log, want)
	}
}

// A transform may rewrite the keys of the resource it names, so that one's
// rows merge. It changes nothing for another resource, or for a truncate.
func TestStreamBaselineControlsUnderTransform(t *testing.T) {
	sink := &baselineSink{}
	policy := filament.WritePolicyForIngestion(filament.IngestionFullReplace)
	p, err := NewStream(Config{Sink: sink, Options: filament.RunOptions{BatchMaxRows: 100}, FlushInterval: time.Hour, WritePolicies: map[string]filament.WritePolicy{"": policy}, Transform: renameAndSet}, filament.OrderingNone)
	if err != nil {
		t.Fatal(err)
	}
	p.Start(t.Context())
	control := func(kind rowmodel.ControlKind, resource string) {
		t.Helper()
		c := boundary(kind)
		if resource != "" {
			c = baselineControl(kind, resource)
		}
		if _, err := p.Barrier(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}
	for i, resource := range []string{"users", "orders"} {
		w := streamBuilder(t, p, resource)
		control(rowmodel.TxnBegin, "")
		control(rowmodel.Truncate, resource)
		control(rowmodel.KnownNewKeys, resource)
		streamRow(t, w, int64(i))
		control(rowmodel.TxnEnd, "")
	}
	p.CloseIngest(nil)
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	want := []string{"truncate users", "apply users known=false landing=", "truncate orders", "apply orders known=true landing=orders/window"}
	if !reflect.DeepEqual(sink.log, want) {
		t.Fatalf("sink log = %q, want %q", sink.log, want)
	}
}

// A sink without the contract merges the rows and keeps what it holds.
func TestStreamBaselineControlsIgnoredByPlainSink(t *testing.T) {
	sink := &fakeSink{}
	p := streamForTest(t, sink, filament.OrderingNone)
	users := streamBuilder(t, p, "users")
	for _, c := range []rowmodel.Control{boundary(rowmodel.TxnBegin), baselineControl(rowmodel.Truncate, "users"), baselineControl(rowmodel.KnownNewKeys, "users")} {
		if _, err := p.Barrier(context.Background(), c); err != nil {
			t.Fatal(err)
		}
	}
	streamRow(t, users, 1)
	if _, err := p.Barrier(context.Background(), boundary(rowmodel.TxnEnd)); err != nil {
		t.Fatal(err)
	}
	if len(sink.batches()) != 1 {
		t.Fatalf("batches = %+v", sink.batches())
	}
}

func TestStreamBaselineControlFailures(t *testing.T) {
	t.Run("outside transaction", func(t *testing.T) {
		p := streamForTest(t, &baselineSink{}, filament.OrderingNone)
		if _, err := p.Barrier(context.Background(), baselineControl(rowmodel.Truncate, "users")); err == nil {
			t.Fatal("truncate outside a transaction was accepted")
		}
	})
	t.Run("missing resource", func(t *testing.T) {
		p := streamForTest(t, &baselineSink{}, filament.OrderingNone)
		if _, err := p.Barrier(context.Background(), boundary(rowmodel.TxnBegin)); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Barrier(context.Background(), boundary(rowmodel.KnownNewKeys)); err == nil {
			t.Fatal("mark without a resource was accepted")
		}
	})
	t.Run("truncate fails", func(t *testing.T) {
		boom := errors.New("catalog down")
		p := streamForTest(t, &baselineSink{truncateErr: boom}, filament.OrderingNone)
		if _, err := p.Barrier(context.Background(), boundary(rowmodel.TxnBegin)); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Barrier(context.Background(), baselineControl(rowmodel.Truncate, "users")); !errors.Is(err, boom) {
			t.Fatalf("truncate failure = %v, want %v", err, boom)
		}
	})
}

// An append destination is a history. A baseline read again adds to it and
// never empties it.
func TestStreamTruncateKeepsAppendHistory(t *testing.T) {
	sink := &baselineSink{}
	p := streamWithPolicy(t, sink, filament.OrderingNone, filament.WritePolicyForIngestion(filament.IngestionCDCAppend))
	for _, c := range []rowmodel.Control{boundary(rowmodel.TxnBegin), baselineControl(rowmodel.Truncate, "users"), boundary(rowmodel.TxnEnd)} {
		if _, err := p.Barrier(context.Background(), c); err != nil {
			t.Fatal(err)
		}
	}
	if len(sink.log) != 0 {
		t.Fatalf("append destination saw %q", sink.log)
	}
}

// A truncate must come before the resource's rows in the epoch, in whichever
// transaction they arrived. Another resource's rows do not matter.
func TestStreamTruncateFollowsNoRows(t *testing.T) {
	for name, tc := range map[string]struct {
		rows             string
		newTxn, newEpoch bool
		accepted         bool
	}{
		"same transaction":    {rows: "users"},
		"earlier transaction": {rows: "users", newTxn: true},
		"earlier epoch":       {rows: "users", newTxn: true, newEpoch: true, accepted: true},
		"another resource":    {rows: "orders", accepted: true},
	} {
		t.Run(name, func(t *testing.T) {
			sink := &baselineSink{}
			p := streamForTest(t, sink, filament.OrderingNone)
			ref := filament.EpochRef{Attempt: filament.AttemptRef{RunID: "run", ExecutionID: "exec", StreamID: "s", Generation: 1, Token: 1}, Epoch: 1, MembershipRevision: 1}
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			barrier := func(c rowmodel.Control) error {
				_, err := p.Barrier(t.Context(), c)
				return err
			}
			must(p.BindEpoch(ref))
			w := streamBuilder(t, p, tc.rows)
			must(barrier(boundary(rowmodel.TxnBegin)))
			streamRow(t, w, 1)
			if tc.newTxn {
				must(barrier(boundary(rowmodel.TxnEnd)))
			}
			if tc.newEpoch {
				_, err := p.SealEpoch()
				must(err)
				ref.Epoch++
				must(p.BindEpoch(ref))
			}
			if tc.newTxn {
				must(barrier(boundary(rowmodel.TxnBegin)))
			}
			err := barrier(baselineControl(rowmodel.Truncate, "users"))
			if (err == nil) != tc.accepted || slices.Contains(sink.log, "truncate users") != tc.accepted {
				t.Fatalf("truncate = %v, sink log %q, want accepted %t", err, sink.log, tc.accepted)
			}
		})
	}
}

type panickingSink struct{ baselineSink }

func (*panickingSink) Truncate(context.Context, string) error { panic("nil catalog") }

// A sink that panics on a control fails the barrier, not the process.
func TestStreamTruncatePanicFailsTheBarrier(t *testing.T) {
	p := streamForTest(t, &panickingSink{}, filament.OrderingNone)
	if _, err := p.Barrier(t.Context(), boundary(rowmodel.TxnBegin)); err != nil {
		t.Fatal(err)
	}
	_, err := p.Barrier(t.Context(), baselineControl(rowmodel.Truncate, "users"))
	if err == nil || !strings.Contains(err.Error(), "nil catalog") || telemetry.ErrorType(err) != telemetry.ErrorTypeSinkWrite {
		t.Fatalf("barrier = %v, want the panic as a sink write error", err)
	}
}

// Rows name no domain, so a baseline's controls would cover the rows of any
// transaction open beside it.
func TestStreamBaselineTransactionIsExclusive(t *testing.T) {
	other := func(kind rowmodel.ControlKind) rowmodel.Control {
		c := boundary(kind)
		c.Domain.Domain = "other"
		return c
	}
	mark := baselineControl(rowmodel.KnownNewKeys, "users")
	for name, tc := range map[string]struct {
		controls []rowmodel.Control
		accepted bool
	}{
		"mark beside another transaction": {[]rowmodel.Control{boundary(rowmodel.TxnBegin), other(rowmodel.TxnBegin), mark}, false},
		"transaction beside a mark":       {[]rowmodel.Control{boundary(rowmodel.TxnBegin), mark, other(rowmodel.TxnBegin)}, false},
		"transaction after the mark ends": {[]rowmodel.Control{boundary(rowmodel.TxnBegin), mark, boundary(rowmodel.TxnEnd), other(rowmodel.TxnBegin), other(rowmodel.TxnEnd)}, true},
	} {
		t.Run(name, func(t *testing.T) {
			p := streamForTest(t, &baselineSink{}, filament.OrderingNone)
			var err error
			for i, c := range tc.controls {
				if _, err = p.Barrier(t.Context(), c); err != nil && i < len(tc.controls)-1 {
					t.Fatalf("control %d: %v", i, err)
				}
			}
			if (err == nil) != tc.accepted {
				t.Fatalf("last control = %v, want accepted %t", err, tc.accepted)
			}
		})
	}
}
