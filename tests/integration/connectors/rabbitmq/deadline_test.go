//go:build integration

package rabbitmq_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
)

func runRabbitMQTestProcess(
	ctx context.Context,
	testName string,
	env []string,
) ([]byte, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}

	cmd := exec.CommandContext(
		ctx,
		executable,
		"-test.run=^"+testName+"$",
		"-test.v",
	)

	cmd.Env = append(os.Environ(), env...)
	cmd.WaitDelay = 2 * time.Second

	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return output, ctx.Err()
	}

	return output, err
}

func TestRabbitMQProcessDeadline(t *testing.T) {
	if os.Getenv("FILAMENT_RMQ_DEADLINE_PROBE") == "1" {
		time.Sleep(30 * time.Second)
		return
	}

	ctx, cancel := context.WithTimeout(
		t.Context(),
		time.Second,
	)
	defer cancel()

	start := time.Now()

	_, err := runRabbitMQTestProcess(
		ctx,
		"TestRabbitMQProcessDeadline",
		[]string{
			"FILAMENT_RMQ_DEADLINE_PROBE=1",
		},
	)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline error, got %v", err)
	}

	elapsed := time.Since(start)
	if elapsed > 10*time.Second {
		t.Fatalf("deadline exceeded test budget: %s", elapsed)
	}

	t.Logf("PROCESS DEADLINE VERIFIED: %s", elapsed)
}
