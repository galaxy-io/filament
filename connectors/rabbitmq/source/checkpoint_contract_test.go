package source

import (
	"testing"
	"time"

	"github.com/galaxy-io/filament"
)

func TestCheckpointContractInitialAcknowledgement(t *testing.T) {
	s := newContractSession(t)
	domain := streamDomain("test-connection", "orders")

	st := &streamState{
		domain:  domain,
		initial: true,
	}

	s.streams["orders"] = st

	coverage, err := s.Read(
		t.Context(),
		&controlRecorder{},
		filament.Boundary{MaxWait: time.Second},
	)

	if err != nil {
		t.Fatal(err)
	}

	if !st.initial {
		t.Fatal("initial state changed before acknowledgement")
	}

	if err := s.Acknowledge(t.Context(), coverage); err != nil {
		t.Fatal(err)
	}

	if st.initial {
		t.Fatal("initial state remained after acknowledgement")
	}

	if st.next != 0 {
		t.Fatalf("next offset = %d, want 0", st.next)
	}
}

func TestCheckpointContractCertifiedProgress(t *testing.T) {
	s := newContractSession(t)
	domain := streamDomain("test-connection", "orders")

	st := &streamState{
		domain: domain,
		next:   10,
	}

	s.streams["orders"] = st

	coverage := filament.Coverage{
		Positions: filament.DomainPositions{
			domain: position(11),
		},
	}

	if err := s.lifecycle.MarkRead(coverage); err != nil {
		t.Fatal(err)
	}

	if st.next != 10 {
		t.Fatal("progress changed before acknowledgement")
	}

	if err := s.Acknowledge(t.Context(), coverage); err != nil {
		t.Fatal(err)
	}

	if st.next != 11 {
		t.Fatalf("next offset = %d, want 11", st.next)
	}
}

func TestCheckpointContractMultipleStreams(t *testing.T) {
	s := newContractSession(t)

	a := streamDomain("test-connection", "orders")
	b := streamDomain("test-connection", "customers")

	s.streams["orders"] = &streamState{
		domain: a,
		next:   10,
	}

	s.streams["customers"] = &streamState{
		domain: b,
		next:   20,
	}

	coverage := filament.Coverage{
		Positions: filament.DomainPositions{
			a: position(11),
			b: position(21),
		},
	}

	if err := s.lifecycle.MarkRead(coverage); err != nil {
		t.Fatal(err)
	}

	if err := s.Acknowledge(t.Context(), coverage); err != nil {
		t.Fatal(err)
	}

	if s.streams["orders"].next != 11 {
		t.Fatal("orders checkpoint mismatch")
	}

	if s.streams["customers"].next != 21 {
		t.Fatal("customers checkpoint mismatch")
	}
}

func TestCheckpointContractIndependentProgress(t *testing.T) {
	s := newContractSession(t)

	a := streamDomain("test-connection", "orders")
	b := streamDomain("test-connection", "customers")

	s.streams["orders"] = &streamState{
		domain: a,
		next:   10,
	}

	s.streams["customers"] = &streamState{
		domain: b,
		next:   20,
	}

	coverage := filament.Coverage{
		Positions: filament.DomainPositions{
			a: position(11),
		},
	}

	if err := s.lifecycle.MarkRead(coverage); err != nil {
		t.Fatal(err)
	}

	if err := s.Acknowledge(t.Context(), coverage); err != nil {
		t.Fatal(err)
	}

	if s.streams["orders"].next != 11 {
		t.Fatal("orders checkpoint did not advance")
	}

	if s.streams["customers"].next != 20 {
		t.Fatal("unrelated checkpoint changed")
	}
}
