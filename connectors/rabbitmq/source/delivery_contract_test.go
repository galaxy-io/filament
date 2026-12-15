package source

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/rabbitmq/rabbitmq-stream-go-client/pkg/amqp"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/streamkit"
)

type contractDeliverySink struct {
	filament.StreamRecordSink
	builders []*arrowbatch.Builder
	batches  []*arrowbatch.Batch
	controls []filament.Control
}

func (s *contractDeliverySink) Chunk(b *arrowbatch.Batch) error {
	s.batches = append(s.batches, b)
	return nil
}

func (*contractDeliverySink) Drained(rowmodel.Meta, int) error {
	return nil
}

func (s *contractDeliverySink) Builder(
	_ string,
	_ int,
	schema rowmodel.Schema,
) (arrowbatch.RowWriter, error) {
	b := arrowbatch.NewBuilder(
		arrowbatch.Schema(schema),
		memory.DefaultAllocator,
		arrowbatch.Options{MaxRows: 100},
		s,
	)
	s.builders = append(s.builders, b)
	return b, nil
}

func (s *contractDeliverySink) Control(
	_ context.Context,
	c filament.Control,
) error {
	s.controls = append(s.controls, c)
	return nil
}

func (s *contractDeliverySink) cleanup() {
	for _, b := range s.builders {
		_ = b.Close()
	}
	for _, b := range s.batches {
		b.Release()
	}
}

func TestDeliveryContractJSON(t *testing.T) {
	s := newContractSession(t)
	domain := streamDomain("test-connection", "orders")

	s.streams["orders"] = &streamState{
		domain: domain,
		next:   10,
	}

	s.writers = map[string]arrowbatch.RowWriter{}
	s.columns = map[string]*streamkit.MessageColumns{}
	s.projectors = map[string]*streamkit.Projector{}
	s.codecs = New()

	sink := &contractDeliverySink{}
	defer sink.cleanup()

	s.deliveries <- delivery{
		stream: "orders",
		offset: 10,
		msg:    &amqp.Message{Data: [][]byte{[]byte(`{"name":"sample","active":true}`)}},
	}

	cov, err := s.Read(
		t.Context(),
		sink,
		filament.Boundary{MaxWait: time.Second},
	)

	if err != nil {
		t.Fatal(err)
	}

	p, ok := cov.Positions[domain]
	if !ok || string(p.Value) != "11" {
		t.Fatalf("unexpected coverage: %+v", cov)
	}

	if got := s.streams["orders"].next; got != 10 {
		t.Fatalf("checkpoint advanced before acknowledgement: got %d, want 10", got)
	}

	if len(sink.controls) != 1 {
		t.Fatal("expected one progress control")
	}

	control := sink.controls[0]

	if control.Kind != filament.ProgressBoundary {
		t.Fatalf("unexpected control kind: %v", control.Kind)
	}

	if control.Domain != domain {
		t.Fatalf("unexpected control domain: %v", control.Domain)
	}

	if !reflect.DeepEqual(control.Position, position(11)) {
		t.Fatalf("unexpected control position: got %+v, want %+v", control.Position, position(11))
	}

	for _, b := range sink.builders {
		if err := b.Flush(); err != nil {
			t.Fatal(err)
		}
	}

	if len(sink.batches) != 1 {
		t.Fatal("expected one Arrow batch")
	}

	rows := sink.batches[0].Rows()

	if rows.NumRows() != 1 {
		t.Fatal("expected exactly one row")
	}

	streamIdx := rows.Schema().FieldIndices("stream")
	offsetIdx := rows.Schema().FieldIndices("offset")
	nameIdx := rows.Schema().FieldIndices("name")
	eventIdx := rows.Schema().FieldIndices(rowmodel.EventIDField)

	if len(streamIdx) != 1 || len(offsetIdx) != 1 ||
		len(nameIdx) != 1 || len(eventIdx) != 1 {
		t.Fatal("required message fields are missing")
	}

	if rows.Column(streamIdx[0]).(*array.String).Value(0) != "orders" {
		t.Fatal("stream identity mismatch")
	}

	if rows.Column(offsetIdx[0]).(*array.Int64).Value(0) != 10 {
		t.Fatal("message offset mismatch")
	}

	if rows.Column(nameIdx[0]).(*array.String).Value(0) != "sample" {
		t.Fatal("message payload mismatch")
	}

	if rows.Column(eventIdx[0]).(*array.String).Value(0) == "" {
		t.Fatal("empty event identity")
	}

	if err := s.Acknowledge(t.Context(), cov); err != nil {
		t.Fatal(err)
	}

	if s.streams["orders"].next != 11 {
		t.Fatal("acknowledged progress mismatch")
	}
}
