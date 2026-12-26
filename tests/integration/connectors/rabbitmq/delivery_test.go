//go:build integration

package rabbitmq_test

import (
	"context"
	"net"
	"net/url"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/rabbitmq/rabbitmq-stream-go-client/pkg/amqp"
	rmq "github.com/rabbitmq/rabbitmq-stream-go-client/pkg/stream"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	rabbitmqsource "github.com/galaxy-io/filament/connectors/rabbitmq/source"
	"github.com/galaxy-io/filament/rowmodel"
	tc "github.com/galaxy-io/filament/tests/testcontainers"
)

type deliverySink struct {
	filament.StreamRecordSink
	builders []*arrowbatch.Builder
	batches  []*arrowbatch.Batch
	controls []filament.Control
}

func (s *deliverySink) Chunk(b *arrowbatch.Batch) error {
	s.batches = append(s.batches, b)
	return nil
}

func (*deliverySink) Drained(rowmodel.Meta, int) error {
	return nil
}

func (s *deliverySink) Builder(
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

func (s *deliverySink) Control(
	_ context.Context,
	c filament.Control,
) error {
	for _, b := range s.builders {
		if err := b.Flush(); err != nil {
			return err
		}
	}
	s.controls = append(s.controls, c)
	return nil
}

func (s *deliverySink) cleanup(t *testing.T) {
	t.Helper()

	for _, b := range s.builders {
		if err := b.Close(); err != nil {
			t.Error("close builder:", err)
		}
	}

	for _, b := range s.batches {
		b.Release()
	}
}

func readRabbitMQCoverage(
	t *testing.T,
	ctx context.Context,
	session filament.StreamSession,
	sink *deliverySink,
) filament.Coverage {
	t.Helper()

	for i := 0; i < 10; i++ {
		coverage, err := session.Read(
			ctx,
			sink,
			filament.Boundary{
				MaxWait: 2 * time.Second,
			},
		)
		if err != nil {
			t.Fatal("read:", err)
		}

		if len(coverage.Positions) > 0 {
			return coverage
		}
	}

	t.Fatal("no coverage received")
	return filament.Coverage{}
}

func assertRabbitMQPosition(
	t *testing.T,
	coverage filament.Coverage,
	domain filament.DomainKey,
	expected string,
) {
	t.Helper()

	p, ok := coverage.Positions[domain]

	if len(coverage.Positions) != 1 ||
		!ok || string(p.Value) != expected {
		t.Fatalf(
			"expected checkpoint %s, got %+v",
			expected,
			coverage,
		)
	}
}

func assertRabbitMQControl(
	t *testing.T,
	sink *deliverySink,
	index int,
	domain filament.DomainKey,
	coverage filament.Coverage,
) {
	t.Helper()

	if len(sink.controls) != index+1 {
		t.Fatalf(
			"expected %d progress controls, got %d",
			index+1,
			len(sink.controls),
		)
	}

	control := sink.controls[index]

	if control.Kind != filament.ProgressBoundary {
		t.Fatalf("unexpected control kind: %v", control.Kind)
	}

	if control.Domain != domain {
		t.Fatalf("unexpected control domain: %v", control.Domain)
	}

	expected, ok := coverage.Positions[domain]
	if !ok {
		t.Fatal("missing coverage position")
	}

	if !reflect.DeepEqual(control.Position, expected) {
		t.Fatalf(
			"control position mismatch: got %+v, want %+v",
			control.Position,
			expected,
		)
	}
}

func assertRabbitMQRow(
	t *testing.T,
	sink *deliverySink,
	expectedStream string,
	expectedName string,
	expectedOffset int64,
	expectedActive bool,
) string {
	t.Helper()

	if len(sink.batches) != 1 {
		t.Fatalf("expected one batch, got %d", len(sink.batches))
	}

	rows := sink.batches[0].Rows()

	if rows.NumRows() != 1 {
		t.Fatalf("expected one row, got %d", rows.NumRows())
	}

	field := func(name string) int {
		indices := rows.Schema().FieldIndices(name)

		if len(indices) != 1 {
			t.Fatalf("missing or duplicate field: %s", name)
		}

		if rows.Column(indices[0]).IsNull(0) {
			t.Fatalf("unexpected null field: %s", name)
		}

		return indices[0]
	}

	stream, ok := rows.Column(field("stream")).(*array.String)
	if !ok || stream.Value(0) != expectedStream {
		t.Fatal("stream identity mismatch")
	}

	offset, ok := rows.Column(field("offset")).(*array.Int64)
	if !ok || offset.Value(0) != expectedOffset {
		t.Fatal("message offset mismatch")
	}

	name, ok := rows.Column(field("name")).(*array.String)
	if !ok || name.Value(0) != expectedName {
		t.Fatal("message payload mismatch")
	}

	active, ok := rows.Column(field("active")).(*array.Boolean)
	if !ok || active.Value(0) != expectedActive {
		t.Fatal("boolean payload mismatch")
	}

	event, ok := rows.Column(
		field(rowmodel.EventIDField),
	).(*array.String)

	if !ok || event.Value(0) == "" {
		t.Fatal("invalid event identity")
	}

	return event.Value(0)
}

func TestRabbitMQSourceDeliveryAndResume(t *testing.T) {
	if uri := os.Getenv("FILAMENT_RMQ_TEST_ENDPOINT"); uri != "" {
		runTestRabbitMQSourceDeliveryAndResumeScenario(t, uri)
		return
	}

	ctr := tc.RabbitMQContainer(t)

	ctx, cancel := context.WithTimeout(
		t.Context(),
		90*time.Second,
	)
	defer cancel()

	host, err := ctr.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}

	port, err := ctr.MappedPort(ctx, "5552/tcp")
	if err != nil {
		t.Fatal(err)
	}

	endpoint := url.URL{
		Scheme:  "rabbitmq-stream",
		User:    url.UserPassword("guest", "guest"),
		Host:    net.JoinHostPort(host, port.Port()),
		Path:    "//",
		RawPath: "/%2f",
	}

	output, err := runRabbitMQTestProcess(
		ctx,
		"TestRabbitMQSourceDeliveryAndResume",
		[]string{
			"FILAMENT_RMQ_TEST_ENDPOINT=" + endpoint.String(),
		},
	)

	t.Logf("RabbitMQ child process output:\n%s", output)

	if err != nil {
		t.Fatalf("RabbitMQ child process: %v", err)
	}

	t.Log("DELIVERY PROCESS DEADLINE INTEGRATED")
}

func runTestRabbitMQSourceDeliveryAndResumeScenario(t *testing.T, uri string) {
	ctx, cancel := context.WithTimeout(
		t.Context(),
		90*time.Second,
	)
	defer cancel()

	endpoint, err := url.Parse(uri)
	if err != nil {
		t.Fatal("parse endpoint:", err)
	}

	env, err := rmq.NewEnvironment(
		rmq.NewEnvironmentOptions().SetUri(endpoint.String()),
	)
	if err != nil {
		t.Fatal("producer environment:", err)
	}
	defer env.Close()

	name := "filament-delivery-resume"

	if err := env.DeclareStream(name, nil); err != nil {
		t.Fatal("declare stream:", err)
	}

	producer, err := env.NewProducer(name, nil)
	if err != nil {
		t.Fatal("producer:", err)
	}
	defer producer.Close()

	confirmations := producer.NotifyPublishConfirmation()

	publish := func(payload string) {
		t.Helper()

		if err := producer.Send(
			amqp.NewMessage([]byte(payload)),
		); err != nil {
			t.Fatal("publish:", err)
		}

		select {
		case statuses, ok := <-confirmations:
			if !ok || len(statuses) != 1 {
				t.Fatal("invalid publish confirmation")
			}

			if !statuses[0].IsConfirmed() {
				t.Fatal(
					"publish rejected:",
					statuses[0].GetError(),
				)
			}

		case <-time.After(15 * time.Second):
			t.Fatal("publish confirmation timeout")

		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}

	publish(`{"name":"integration-sample","active":true}`)

	src := rabbitmqsource.New()

	cfg := filament.NewConfig(map[string]any{
		"uri":     endpoint.String(),
		"streams": []string{name},
	})

	if err := src.Configure(ctx, cfg); err != nil {
		t.Fatal("configure source:", err)
	}

	defer func() {
		if err := src.Teardown(context.Background()); err != nil {
			t.Error("teardown:", err)
		}
	}()

	opts := filament.StreamOpenOpts{
		SourceConnectionID: "integration-connection",
		Resources:          []string{name},
		Attempt: filament.AttemptRef{
			RunID:       "integration-run",
			ExecutionID: "integration-execution",
			StreamID:    "integration-stream",
			Generation:  1,
			Token:       1,
		},
		CheckAuthority: func(ctx context.Context) error {
			return ctx.Err()
		},
	}

	session, err := src.OpenStream(ctx, opts)
	if err != nil {
		t.Fatal("open stream:", err)
	}

	sink := &deliverySink{}
	defer sink.cleanup(t)
	defer session.Close(context.Background())

	initial := readRabbitMQCoverage(
		t, ctx, session, sink,
	)

	if len(initial.Positions) != 1 {
		t.Fatal("expected one initial domain")
	}

	var domain filament.DomainKey

	for d := range initial.Positions {
		domain = d
	}

	assertRabbitMQPosition(t, initial, domain, "0")
	assertRabbitMQControl(t, sink, 0, domain, initial)

	if len(sink.batches) != 0 || len(sink.controls) != 1 {
		t.Fatal("invalid initial progress boundary")
	}

	if err := session.Acknowledge(ctx, initial); err != nil {
		t.Fatal("acknowledge initial progress:", err)
	}

	t.Log("INITIAL CHECKPOINT VERIFIED: 0")

	received := readRabbitMQCoverage(
		t, ctx, session, sink,
	)

	assertRabbitMQPosition(t, received, domain, "1")
	assertRabbitMQControl(t, sink, 1, domain, received)

	firstEvent := assertRabbitMQRow(
		t, sink, name, "integration-sample", 0, true,
	)

	if len(sink.controls) != 2 {
		t.Fatal("missing delivery progress boundary")
	}

	if err := session.Acknowledge(ctx, received); err != nil {
		t.Fatal("acknowledge first message:", err)
	}

	t.Log("LIVE MESSAGE FLOW VERIFIED")
	t.Log("ARROW STRING BOOLEAN OFFSET VERIFIED")
	t.Log("FIRST CHECKPOINT VERIFIED: 1")

	committed := received.Clone()

	if err := session.Close(ctx); err != nil {
		t.Fatal("close first session:", err)
	}

	if err := src.Teardown(ctx); err != nil {
		t.Fatal("teardown first source:", err)
	}

	publish(`{"name":"resume-sample","active":false}`)

	resumedSource := rabbitmqsource.New()

	if err := resumedSource.Configure(ctx, cfg); err != nil {
		t.Fatal("configure resumed source:", err)
	}

	defer func() {
		if err := resumedSource.Teardown(context.Background()); err != nil {
			t.Error("resume teardown:", err)
		}
	}()

	opts.CommittedPositions = committed.Positions
	opts.Attempt.ExecutionID = "integration-resume-execution"
	opts.Attempt.Generation = 2
	opts.Attempt.Token = 2

	resumed, err := resumedSource.OpenStream(ctx, opts)
	if err != nil {
		t.Fatal("resume session:", err)
	}

	resumeSink := &deliverySink{}
	defer resumeSink.cleanup(t)
	defer resumed.Close(context.Background())

	resumedCoverage := readRabbitMQCoverage(
		t, ctx, resumed, resumeSink,
	)

	assertRabbitMQPosition(t, resumedCoverage, domain, "2")
	assertRabbitMQControl(t, resumeSink, 0, domain, resumedCoverage)

	secondEvent := assertRabbitMQRow(
		t, resumeSink, name, "resume-sample", 1, false,
	)

	if firstEvent == secondEvent {
		t.Fatal("event identity collision")
	}

	if len(resumeSink.controls) != 1 {
		t.Fatal("invalid resumed progress boundary")
	}

	if err := resumed.Acknowledge(ctx, resumedCoverage); err != nil {
		t.Fatal("acknowledge resumed message:", err)
	}

	t.Log("RESUMED CHECKPOINT VERIFIED: 2")
	t.Log("LIVE CHECKPOINT RESUME VERIFIED")
	t.Log("DISTINCT EVENT IDENTITIES VERIFIED")
	t.Log("FIRST MESSAGE NOT REPEATED ON RESUME")

	if err := resumed.Close(ctx); err != nil {
		t.Fatal("close resumed session:", err)
	}

	if err := resumedSource.Teardown(ctx); err != nil {
		t.Fatal("teardown resumed source:", err)
	}

	// Replay from the earlier test-held checkpoint.
	replaySource := rabbitmqsource.New()

	if err := replaySource.Configure(ctx, cfg); err != nil {
		t.Fatal("configure replay source:", err)
	}

	defer func() {
		if err := replaySource.Teardown(context.Background()); err != nil {
			t.Error("replay teardown:", err)
		}
	}()

	replayOpts := opts
	replayOpts.CommittedPositions = committed.Clone().Positions
	replayOpts.Attempt.ExecutionID = "integration-replay-execution"
	replayOpts.Attempt.Generation = 3
	replayOpts.Attempt.Token = 3

	replay, err := replaySource.OpenStream(ctx, replayOpts)
	if err != nil {
		t.Fatal("open replay session:", err)
	}

	replaySink := &deliverySink{}
	defer replaySink.cleanup(t)
	defer replay.Close(context.Background())

	replayCoverage := readRabbitMQCoverage(
		t, ctx, replay, replaySink,
	)

	assertRabbitMQPosition(
		t, replayCoverage, domain, "2",
	)

	assertRabbitMQControl(t, replaySink, 0, domain, replayCoverage)
	replayedEvent := assertRabbitMQRow(
		t, replaySink, name, "resume-sample", 1, false,
	)

	if replayedEvent != secondEvent {
		t.Fatal("event identity changed during replay")
	}

	if replayedEvent == firstEvent {
		t.Fatal("replayed event identity collision")
	}

	if len(replaySink.controls) != 1 {
		t.Fatal("invalid replay progress boundary")
	}

	if err := replay.Acknowledge(ctx, replayCoverage); err != nil {
		t.Fatal("acknowledge replay:", err)
	}

	t.Log("REPLAY OFFSET VERIFIED: 1")
	t.Log("REPLAY CHECKPOINT VERIFIED: 2")
	t.Log("REPLAY EVENT ID STABILITY VERIFIED")

	if err := replay.Close(ctx); err != nil {
		t.Fatal("close replay session:", err)
	}

	if err := replaySource.Teardown(ctx); err != nil {
		t.Fatal("teardown replay source:", err)
	}

	// Identical payload at a new offset must have a distinct identity.
	publish(`{"name":"resume-sample","active":false}`)

	thirdSource := rabbitmqsource.New()

	if err := thirdSource.Configure(ctx, cfg); err != nil {
		t.Fatal("configure third source:", err)
	}

	defer func() {
		if err := thirdSource.Teardown(context.Background()); err != nil {
			t.Error("third source teardown:", err)
		}
	}()

	thirdOpts := opts
	thirdOpts.CommittedPositions = resumedCoverage.Clone().Positions
	thirdOpts.Attempt.ExecutionID = "integration-third-execution"
	thirdOpts.Attempt.Generation = 4
	thirdOpts.Attempt.Token = 4

	thirdSession, err := thirdSource.OpenStream(ctx, thirdOpts)
	if err != nil {
		t.Fatal("open third session:", err)
	}

	thirdSink := &deliverySink{}
	defer thirdSink.cleanup(t)
	defer thirdSession.Close(context.Background())

	thirdCoverage := readRabbitMQCoverage(
		t, ctx, thirdSession, thirdSink,
	)

	assertRabbitMQPosition(t, thirdCoverage, domain, "3")
	assertRabbitMQControl(t, thirdSink, 0, domain, thirdCoverage)

	thirdEvent := assertRabbitMQRow(
		t, thirdSink, name, "resume-sample", 2, false,
	)

	if thirdEvent == secondEvent || thirdEvent == firstEvent {
		t.Fatal("event identity collision across different offsets")
	}

	if err := thirdSession.Acknowledge(ctx, thirdCoverage); err != nil {
		t.Fatal("acknowledge third message:", err)
	}

	t.Log("BOOLEAN TRUE AND FALSE VERIFIED")
	t.Log("IDENTICAL PAYLOAD DISTINCT EVENT IDS VERIFIED")
	t.Log("SECOND COMMITTED POSITION VERIFIED: 2")
	t.Log("THIRD OFFSET VERIFIED: 2")
	t.Log("THIRD CHECKPOINT VERIFIED: 3")
}
