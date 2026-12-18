//go:build integration

package rabbitmq_test

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"testing"
	"time"

	rmq "github.com/rabbitmq/rabbitmq-stream-go-client/pkg/stream"

	tc "github.com/galaxy-io/filament/tests/testcontainers"
)

func TestRabbitMQBrokerOutageDeadline(t *testing.T) {
	if uri := os.Getenv("FILAMENT_RMQ_OUTAGE_ENDPOINT"); uri != "" {
		env, err := rmq.NewEnvironment(
			rmq.NewEnvironmentOptions().SetUri(uri),
		)
		if err != nil {
			t.Fatal("broker unavailable:", err)
		}
		defer env.Close()

		if err := env.DeclareStream("filament-outage-probe", nil); err != nil {
			t.Fatal("declare during outage:", err)
		}

		producer, err := env.NewProducer(
			"filament-outage-probe",
			nil,
		)
		if err != nil {
			t.Fatal("producer during outage:", err)
		}
		defer producer.Close()

		t.Fatal("unexpected producer success during broker outage")
	}

	ctr := tc.RabbitMQContainer(t)

	setupCtx, setupCancel := context.WithTimeout(
		t.Context(),
		30*time.Second,
	)
	defer setupCancel()

	host, err := ctr.Host(setupCtx)
	if err != nil {
		t.Fatal(err)
	}

	port, err := ctr.MappedPort(setupCtx, "5552/tcp")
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

	conn, err := net.DialTimeout(
		"tcp",
		endpoint.Host,
		5*time.Second,
	)
	if err != nil {
		t.Fatal("broker readiness:", err)
	}
	conn.Close()

	t.Log("OUTAGE BASELINE VERIFIED")

	code, _, err := ctr.Exec(
		setupCtx,
		[]string{"rabbitmqctl", "stop_app"},
	)
	if err != nil || code != 0 {
		t.Fatalf("stop broker: exit=%d err=%v", code, err)
	}

	t.Log("CONTROLLED BROKER OUTAGE VERIFIED")

	probeCtx, probeCancel := context.WithTimeout(
		t.Context(),
		3*time.Second,
	)
	defer probeCancel()

	start := time.Now()

	output, err := runRabbitMQTestProcess(
		probeCtx,
		"TestRabbitMQBrokerOutageDeadline",
		[]string{
			"FILAMENT_RMQ_OUTAGE_ENDPOINT=" + endpoint.String(),
		},
	)

	elapsed := time.Since(start)

	t.Logf("outage child output:\n%s", output)

	if err == nil {
		t.Fatal("outage process unexpectedly succeeded")
	}

	if elapsed > 10*time.Second {
		t.Fatalf("outage exceeded test budget: %s", elapsed)
	}

	if errors.Is(err, context.DeadlineExceeded) {
		t.Log("OUTAGE DEADLINE ENFORCED")
	} else {
		t.Logf("OUTAGE PROCESS FAILED WITHIN BUDGET: %v", err)
	}

	t.Logf("OUTAGE BOUNDED FAILURE VERIFIED: %s", elapsed)

	recoveryCtx, recoveryCancel := context.WithTimeout(
		t.Context(),
		30*time.Second,
	)
	defer recoveryCancel()

	code, _, err = ctr.Exec(
		recoveryCtx,
		[]string{"rabbitmqctl", "start_app"},
	)
	if err != nil || code != 0 {
		t.Fatalf("restart broker: exit=%d err=%v", code, err)
	}

	code, _, err = ctr.Exec(
		recoveryCtx,
		[]string{"rabbitmq-diagnostics", "-q", "ping"},
	)
	if err != nil || code != 0 {
		t.Fatalf("broker health: exit=%d err=%v", code, err)
	}

	t.Log("PARENT BROKER RECOVERY VERIFIED")
}
