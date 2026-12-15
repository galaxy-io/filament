//go:build integration

package rabbitmq_test

import (
	"context"
	"net"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/rabbitmq/rabbitmq-stream-go-client/pkg/amqp"
	rmq "github.com/rabbitmq/rabbitmq-stream-go-client/pkg/stream"

	"github.com/galaxy-io/filament"
	rabbitmqsource "github.com/galaxy-io/filament/connectors/rabbitmq/source"
	tc "github.com/galaxy-io/filament/tests/testcontainers"
)

func TestRabbitMQSourceConnection(t *testing.T) {
	ctr := tc.RabbitMQContainer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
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

	src := rabbitmqsource.New()

	cfg := filament.NewConfig(map[string]any{
		"uri": endpoint.String(),
	})

	if err := src.Configure(ctx, cfg); err != nil {
		t.Fatalf("configure source: %v", err)
	}

	t.Cleanup(func() {
		src.Teardown(context.Background())
	})

	if err := src.TestConnection(ctx, cfg); err != nil {
		t.Fatalf("test source connection: %v", err)
	}

	name := "filament-integration-stream"

	empty, err := src.Discover(ctx, filament.DiscoverOpts{})
	if err != nil {
		t.Fatal("empty discovery:", err)
	}
	if len(empty.Resources) != 0 {
		t.Fatal("unexpected resources without configured streams")
	}

	partition := name + "-0"

	discoveryConfig := filament.NewConfig(map[string]any{
		"uri":     endpoint.String(),
		"streams": []string{partition},
	})

	discovered := rabbitmqsource.New()

	if err := discovered.Configure(ctx, discoveryConfig); err != nil {
		t.Fatal("configure stream:", err)
	}

	defer func() {
		if err := discovered.Teardown(context.Background()); err != nil {
			t.Error("teardown discovery source:", err)
		}
	}()

	if _, err := discovered.Discover(ctx, filament.DiscoverOpts{}); err == nil {
		t.Fatal("expected discovery failure for nonexistent stream")
	}

	t.Log("MISSING STREAM DISCOVERY VERIFIED")

	exitCode, _, err := ctr.Exec(ctx, []string{
		"rabbitmq-streams", "add_super_stream", name,
		"--partitions", "1",
	})
	if err != nil || exitCode != 0 {
		t.Fatalf("create test stream: exit=%d err=%v", exitCode, err)
	}

	result, err := discovered.Discover(ctx, filament.DiscoverOpts{})
	if err != nil {
		t.Fatal("discover:", err)
	}

	if len(result.Resources) != 1 {
		t.Fatalf("resource count: %d", len(result.Resources))
	}

	if result.Resources[0].Name != partition ||
		!result.Resources[0].Selectable {
		t.Fatal("unexpected discovered resource")
	}

	t.Log("RabbitMQ stream discovery verified")

	output, err := runRabbitMQTestProcess(
		ctx,
		"TestRabbitMQProducerProcess",
		[]string{
			"FILAMENT_RMQ_PRODUCER_ENDPOINT=" + endpoint.String(),
			"FILAMENT_RMQ_PRODUCER_STREAM=" + partition,
		},
	)

	t.Logf("RabbitMQ producer process output:\n%s", output)

	if err != nil {
		t.Fatalf("RabbitMQ producer process: %v", err)
	}

	t.Log("SOURCE PRODUCER DEADLINE INTEGRATED")
}

func TestRabbitMQProducerProcess(t *testing.T) {
	uri := os.Getenv("FILAMENT_RMQ_PRODUCER_ENDPOINT")
	partition := os.Getenv("FILAMENT_RMQ_PRODUCER_STREAM")

	if uri == "" && partition == "" {
		t.Skip("producer subprocess only")
	}

	if uri == "" || partition == "" {
		t.Fatal("incomplete producer subprocess configuration")
	}

	ctx, cancel := context.WithTimeout(
		t.Context(),
		60*time.Second,
	)
	defer cancel()

	env, err := rmq.NewEnvironment(
		rmq.NewEnvironmentOptions().SetUri(uri),
	)
	if err != nil {
		t.Fatal("producer environment:", err)
	}
	defer env.Close()

	producer, err := env.NewProducer(partition, nil)
	if err != nil {
		t.Fatal("producer:", err)
	}
	defer producer.Close()

	confirmations := producer.NotifyPublishConfirmation()

	if err := producer.Send(amqp.NewMessage(
		[]byte(`{"name":"integration-sample","active":true}`),
	)); err != nil {
		t.Fatal("publish:", err)
	}

	select {
	case statuses, ok := <-confirmations:
		if !ok || len(statuses) != 1 {
			t.Fatal("unexpected publish confirmation")
		}

		if !statuses[0].IsConfirmed() {
			t.Fatal("message not confirmed:", statuses[0].GetError())
		}

	case <-time.After(15 * time.Second):
		t.Fatal("publish confirmation timeout")

	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	t.Log("RabbitMQ JSON publish confirmed")
}
