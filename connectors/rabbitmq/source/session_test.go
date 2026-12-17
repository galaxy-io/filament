package source

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	istream "github.com/galaxy-io/filament/internal/stream"
)

type controlRecorder struct {
	filament.StreamRecordSink
	controls []filament.Control
}

func (c *controlRecorder) Control(_ context.Context, ctl filament.Control) error {
	c.controls = append(c.controls, ctl)
	return nil
}

func TestReadEmitsBoundaryForEveryFreshStream(t *testing.T) {
	da := streamDomain("conn", "a")
	db := streamDomain("conn", "b")
	s := &session{streams: map[string]*streamState{
		"a": {domain: da, initial: true},
		"b": {domain: db, initial: true},
	}}
	var err error
	s.lifecycle, err = istream.NewSourceLifecycle(
		filament.AttemptRef{RunID: "r", ExecutionID: "e", StreamID: "s", Generation: 1, Token: 1},
		func(context.Context) error { return nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	out := &controlRecorder{}
	cov, err := s.Read(t.Context(), out, filament.Boundary{MaxWait: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.controls) != 2 {
		t.Fatalf("boundaries = %d, want 2", len(out.controls))
	}
	for _, d := range []filament.DomainKey{da, db} {
		p, ok := cov.Positions[d]
		if !ok {
			t.Fatalf("coverage missing domain %+v", d)
		}
		if string(p.Value) != "0" {
			t.Fatalf("position = %q, want 0", p.Value)
		}
	}
}

func TestSpecDeclaresSourcePolicy(t *testing.T) {
	spec := New().Spec()
	if err := filament.ValidateSourceIngestion(spec, filament.IngestionFullAppend); err != nil {
		t.Fatal(err)
	}
	if spec.Stream == nil || spec.Stream.Input != filament.InputMessages {
		t.Fatal("rabbitmq must declare a message stream")
	}
}

func TestCheckResumeCovered(t *testing.T) {
	tests := []struct {
		name     string
		next     int64
		first    int64
		firstErr error
		wantErr  bool
	}{
		{name: "fresh frontier", next: 0, first: 15},
		{name: "exact resume offset retained", next: 10, first: 10},
		{name: "resume inside retained chunk", next: 12, first: 10},
		{name: "retention deleted resume offset", next: 10, first: 15, wantErr: true},
		{name: "stream empty after certified reads", next: 10, first: -1, firstErr: errors.New("FirstOffset not found for orders"), wantErr: true},
		{name: "fresh frontier on empty stream", next: 0, first: -1, firstErr: errors.New("FirstOffset not found for orders")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkResumeCovered("orders", tc.next, tc.first, tc.firstErr)
			if tc.wantErr && err == nil {
				t.Fatal("expected retention gap error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
