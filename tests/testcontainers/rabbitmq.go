//go:build integration || e2e

package testcontainers

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"testing"
	"time"

	tc "github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

func RabbitMQContainer(t testing.TB) tc.Container {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	ctr, err := tc.GenericContainer(ctx, tc.GenericContainerRequest{
		ProviderType: providerType(t),
		ContainerRequest: tc.ContainerRequest{
			Image:        Image(t, "RABBITMQ_IMAGE"),
			ExposedPorts: []string{"5552/tcp"},
			WaitingFor:   wait.ForLog("Server startup complete").WithStartupTimeout(2 * time.Minute),
		},
		Started: true,
	})

	if ctr != nil {
		cleanupContainer(t, "rabbitmq", ctr)
	}

	if err != nil {
		t.Fatalf("start rabbitmq: %v", err)
	}

	code, _, err := ctr.Exec(ctx, []string{
		"rabbitmq-plugins", "enable", "rabbitmq_stream",
	})
	if err != nil {
		t.Fatalf("enable rabbitmq stream: %v", err)
	}
	if code != 0 {
		t.Fatalf("enable rabbitmq stream exit: %d", code)
	}

	host, err := ctr.Host(ctx)
	if err != nil {
		t.Fatalf("resolve rabbitmq host: %v", err)
	}

	port, err := ctr.MappedPort(ctx, "5552/tcp")
	if err != nil {
		t.Fatalf("resolve rabbitmq port: %v", err)
	}

	advertisedPort, err := strconv.Atoi(port.Port())
	if err != nil || advertisedPort < 1 || advertisedPort > 65535 {
		t.Fatalf("invalid rabbitmq mapped port %q: %v", port.Port(), err)
	}

	expression := fmt.Sprintf(
		`ok = application:set_env(rabbitmq_stream, advertised_host, %q), ok = application:set_env(rabbitmq_stream, advertised_port, %d), {application:get_env(rabbitmq_stream, advertised_host), application:get_env(rabbitmq_stream, advertised_port)}.`,
		host,
		advertisedPort,
	)

	code, output, err := ctr.Exec(ctx, []string{
		"rabbitmqctl", "eval", expression,
	})
	if err != nil {
		t.Fatalf("configure advertised address: %v", err)
	}

	details, err := io.ReadAll(output)
	if err != nil {
		t.Fatalf("read advertised address output: %v", err)
	}

	if code != 0 {
		t.Fatalf("configure advertised address exit %d: %s", code, details)
	}

	t.Logf("RabbitMQ advertised endpoint: %s:%s", host, port.Port())
	t.Logf("RabbitMQ address configuration: %s", details)

	return ctr
}
