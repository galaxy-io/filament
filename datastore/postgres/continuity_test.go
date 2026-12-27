package postgres_test

import (
	"errors"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/datastore/postgres"
	"github.com/galaxy-io/filament/internal/continuity"
)

func confirmGeneration(t *testing.T, s *postgres.Store, desired *filament.ReplicationStream) {
	t.Helper()
	review, err := s.ReviewReplicationStream(t.Context(), *desired)
	if err != nil || review == nil || review.Token == "" {
		t.Fatalf("expected review, got %v %v", review, err)
	}
	desired.NewGenerationToken = review.Token
}

func TestStreamContinuityAdmission(t *testing.T) {
	s, desired, versions := admissionFixture(t)
	ctx := t.Context()
	original, err := s.ResolveReplicationStream(ctx, desired)
	if err != nil {
		t.Fatal(err)
	}
	desired.ID = replicationTwo
	desired.ConsumerName = "replacement"
	desired.CreatedFromPipelineVersionID = versions[1]
	desired.LegacyFingerprint = original.ContinuityFingerprint
	desired.ContinuityFingerprint = "v2:source:sink:append"
	upgraded, err := s.ResolveReplicationStream(ctx, desired)
	if err != nil || upgraded.ID != original.ID || upgraded.Generation != original.Generation {
		t.Fatal(upgraded, err)
	}
	desired.LegacyFingerprint = "different"
	desired.ContinuityFingerprint = "v2:source:other:append"
	confirmGeneration(t, s, &desired)
	approved := desired
	desired.ContinuityFingerprint = "v2:source:another:append"
	for _, token := range []string{"", approved.NewGenerationToken} {
		desired.NewGenerationToken = token
		var review *continuity.Review
		if _, err := s.ResolveReplicationStream(ctx, desired); !errors.As(err, &review) {
			t.Fatalf("expected review: %v", err)
		}
		prior, err := s.LoadReplicationStream(ctx, original.ID)
		if err != nil || prior.Status != filament.ReplicationStreamActive || prior.ContinuityFingerprint != upgraded.ContinuityFingerprint {
			t.Fatal(prior, err)
		}
	}
	next, err := s.ResolveReplicationStream(ctx, approved)
	if err != nil || next.Generation != original.Generation+1 {
		t.Fatal(next, err)
	}
}
