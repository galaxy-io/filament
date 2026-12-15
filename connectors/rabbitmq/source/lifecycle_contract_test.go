package source

import (
	"context"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	istream "github.com/galaxy-io/filament/internal/stream"
)

func newContractSession(t *testing.T) *session {
	t.Helper()

	lifecycle, err := istream.NewSourceLifecycle(
		filament.AttemptRef{
			RunID:       "test-run",
			ExecutionID: "test-execution",
			StreamID:    "test-stream",
			Generation:  1,
			Token:       1,
		},
		func(context.Context) error {
			return nil
		},
	)

	if err != nil {
		t.Fatal(err)
	}

	return &session{
		lifecycle:      lifecycle,
		streams:        map[string]*streamState{},
		done:           make(chan struct{}),
		deliveries:     make(chan delivery, 16),
		consumerClosed: make(chan string, 16),
	}
}

func TestLifecycleContractUnconfiguredSource(t *testing.T) {
	src := New()

	_, err := src.OpenStream(
		t.Context(),
		filament.StreamOpenOpts{},
	)

	if err == nil {
		t.Fatal("unconfigured source accepted")
	}
}

func TestLifecycleContractInvalidBoundary(t *testing.T) {
	s := newContractSession(t)

	_, err := s.Read(
		t.Context(),
		&controlRecorder{},
		filament.Boundary{},
	)

	if err == nil {
		t.Fatal("invalid boundary accepted")
	}
}

func TestLifecycleContractIdleRead(t *testing.T) {
	s := newContractSession(t)

	coverage, err := s.Read(
		t.Context(),
		&controlRecorder{},
		filament.Boundary{
			MaxWait: 10 * time.Millisecond,
		},
	)

	if err != nil {
		t.Fatal(err)
	}

	if len(coverage.Positions) != 0 {
		t.Fatal("idle read returned unexpected progress")
	}
}

func TestLifecycleContractCanceledRead(t *testing.T) {
	s := newContractSession(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := s.Read(
		ctx,
		&controlRecorder{},
		filament.Boundary{
			MaxWait: time.Second,
		},
	)

	if err == nil {
		t.Fatal("canceled read accepted")
	}
}

func TestLifecycleContractConsumerClosed(t *testing.T) {
	s := newContractSession(t)

	s.consumerClosed <- "orders"

	_, err := s.Read(
		t.Context(),
		&controlRecorder{},
		filament.Boundary{
			MaxWait: time.Second,
		},
	)

	if err == nil {
		t.Fatal("consumer closure was not reported")
	}
}

func TestLifecycleContractIdempotentClose(t *testing.T) {
	s := newContractSession(t)

	for i := 0; i < 2; i++ {
		if err := s.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	select {
	case <-s.done:
	default:
		t.Fatal("session shutdown channel remains open")
	}
}

func TestLifecycleContractReadAfterClose(t *testing.T) {
	s := newContractSession(t)

	if err := s.Close(t.Context()); err != nil {
		t.Fatal(err)
	}

	_, err := s.Read(
		t.Context(),
		&controlRecorder{},
		filament.Boundary{
			MaxWait: time.Second,
		},
	)

	if err == nil {
		t.Fatal("read accepted after session closure")
	}
}
