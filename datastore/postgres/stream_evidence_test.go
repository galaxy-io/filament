package postgres_test

import (
	"context"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/rowmodel"
)

// epochWithEvidence certifies three rows of events, with payload as the
// receipt's evidence when it is not empty.
func (f runtimeFixture) epochWithEvidence(t *testing.T, a filament.Attempt, epoch int64, value, payload string) filament.EpochCommit {
	t.Helper()
	req := f.epochPosition(t, a, epoch, rowmodel.Position{Codec: "counter", Value: []byte(value)}, "source", 3)
	if payload != "" {
		req.Certificate.Receipts[0].Evidence = &filament.ReceiptEvidence{Format: "test", Version: 1, Payload: []byte(payload)}
	}
	return req
}

// The store keeps the latest certified evidence of each resource with the
// epoch's positions. An epoch that writes a resource without evidence drops
// what an earlier epoch certified, since it moved the destination past it, and
// a lost-response retry changes nothing.
func TestRuntimeEpochKeepsCumulativeEvidence(t *testing.T) {
	f := newRuntimeFixture(t)
	a := f.start(t)
	ctx := context.Background()
	evidenceAt := func(want string) {
		t.Helper()
		state, err := f.store.LoadStreamState(ctx, f.activation.StreamStateRequest)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := state.CommittedEvidence["events"]
		if !ok || got.Format != "test" || got.Version != 1 || string(got.Payload) != want {
			t.Fatalf("committed evidence = %+v, want payload %q", state.CommittedEvidence, want)
		}
	}
	state, err := f.store.LoadStreamState(ctx, f.activation.StreamStateRequest)
	if err != nil || len(state.CommittedEvidence) != 0 {
		t.Fatalf("evidence before any epoch: %+v %v", state.CommittedEvidence, err)
	}
	if _, err := f.store.CommitEpoch(ctx, f.epochWithEvidence(t, a, 1, "10", "stream-a@2")); err != nil {
		t.Fatal(err)
	}
	evidenceAt("stream-a@2")
	if _, err := f.store.CommitEpoch(ctx, f.epochWithEvidence(t, a, 2, "11", "")); err != nil {
		t.Fatal(err)
	}
	state, err = f.store.LoadStreamState(ctx, f.activation.StreamStateRequest)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := state.CommittedEvidence["events"]; ok {
		t.Fatalf("evidence after an epoch without any = %+v, want none", got)
	}
	third := f.epochWithEvidence(t, a, 3, "12", "stream-a@5")
	if _, err := f.store.CommitEpoch(ctx, third); err != nil {
		t.Fatal(err)
	}
	evidenceAt("stream-a@5")
	third.Completion = filament.EpochCompletion{}
	if _, err := f.store.CommitEpoch(ctx, third); err != nil {
		t.Fatalf("lost-response retry: %v", err)
	}
	evidenceAt("stream-a@5")
	historical, err := f.store.GetEpoch(ctx, filament.EpochLookup{Tenant: tenantA, Key: third.Certificate.Ref.Key()})
	if err != nil || historical.Certificate.Receipts[0].Evidence == nil || string(historical.Certificate.Receipts[0].Evidence.Payload) != "stream-a@5" {
		t.Fatalf("historical certificate lost its evidence: %+v %v", historical.Certificate.Receipts, err)
	}
}
