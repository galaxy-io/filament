//go:build integration

package rabbitmq_test

import (
	"testing"

	tc "github.com/galaxy-io/filament/tests/testcontainers"
)

func TestRabbitMQContainerStartup(t *testing.T) {
	ctr := tc.RabbitMQContainer(t)

	if ctr.GetContainerID() == "" {
		t.Fatal("missing container ID")
	}

	code, _, err := ctr.Exec(
		t.Context(),
		[]string{"rabbitmq-diagnostics", "-q", "ping"},
	)
	if err != nil {
		t.Fatalf("broker health: %v", err)
	}

	if code != 0 {
		t.Fatalf("broker health exit: %d", code)
	}

	code, _, err = ctr.Exec(
		t.Context(),
		[]string{"rabbitmq-diagnostics", "-q", "check_port_listener", "5552"},
	)
	if err != nil {
		t.Fatalf("stream listener: %v", err)
	}

	if code != 0 {
		t.Fatalf("stream listener exit: %d", code)
	}

	host, err := ctr.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	port, err := ctr.MappedPort(t.Context(), "5552/tcp")
	if err != nil {
		t.Fatal(err)
	}

	if host == "" || port.Port() == "" {
		t.Fatal("missing mapped endpoint")
	}

	t.Logf("RabbitMQ mapped endpoint: %s:%s", host, port.Port())
}
