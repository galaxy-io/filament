package server

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"

	"github.com/galaxy-io/filament"
	v1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/internal/compile"
	"github.com/galaxy-io/filament/internal/continuity"
	"github.com/galaxy-io/filament/internal/runs"
)

type reviewStore struct{ filament.DataStore }

func (reviewStore) ReviewReplicationStream(_ context.Context, s filament.ReplicationStream) (*continuity.Review, error) {
	return &continuity.Review{Route: s.Route, Reason: "destination changed", Token: "token-" + s.Route}, nil
}

func TestReviewStreams(t *testing.T) {
	runs := make([]compile.CompiledRun, 2)
	for i, route := range []string{"a", "b"} {
		runs[i].Submission.DesiredReplicationStream = &filament.ReplicationStream{Route: route}
	}
	for _, tokens := range [][]string{nil, {"token-a"}, {"token-a", "stale"}} {
		_, err := reviewStreams(t.Context(), reviewStore{}, runs, tokens)
		var rpc *connect.Error
		if !errors.As(err, &rpc) || rpc.Code() != connect.CodeFailedPrecondition || len(rpc.Details()) != 2 {
			t.Fatalf("missing reviews: %v", err)
		}
		for i, d := range rpc.Details() {
			msg, err := d.Value()
			review, ok := msg.(*v1.StreamContinuityReview)
			s := runs[i].Submission.DesiredReplicationStream
			if err != nil || !ok || review.Route != s.Route || review.Token != "token-"+s.Route || review.Reason == "" || s.NewGenerationToken != "" {
				t.Fatalf("partial approval or invalid detail: %v %v", msg, err)
			}
		}
	}
	if _, err := reviewStreams(t.Context(), reviewStore{}, runs, []string{"token-b", "token-a"}); err != nil {
		t.Fatal(err)
	}
	for _, run := range runs {
		s := run.Submission.DesiredReplicationStream
		if s.NewGenerationToken != "token-"+s.Route {
			t.Fatal("approval routed incorrectly")
		}
	}
}

type admittedReviewStore struct{ reviewStore }

func (admittedReviewStore) LoadRun(_ context.Context, _ filament.TenantID, id filament.RunID) (filament.RunState, error) {
	if id != runs.IDFor(filament.RunRequest{IdempotencyKey: "retry"}) {
		return filament.RunState{}, filament.ErrNotFound
	}
	return filament.RunState{Run: "original", Status: filament.RunScheduled, Request: filament.RunRequest{IdempotencyKey: "retry", ReplicationStream: &filament.StreamRef{ID: "active"}}}, nil
}

func TestReviewRetryAfterActivation(t *testing.T) {
	compiled := make([]compile.CompiledRun, 1)
	s := &compiled[0].Submission
	s.Request.IdempotencyKey = "retry"
	s.DesiredReplicationStream = &filament.ReplicationStream{Route: "a"}
	if prior, err := reviewStreams(t.Context(), admittedReviewStore{}, compiled, []string{"old"}); err != nil || prior["retry"].Run != "original" || s.DesiredReplicationStream.NewGenerationToken != "" {
		t.Fatal("retry requested another activation", err)
	}
	second := compile.CompiledRun{}
	second.Submission.Request.IdempotencyKey = "other"
	second.Submission.DesiredReplicationStream = &filament.ReplicationStream{Route: "b"}
	pair := append(compiled, second)
	if prior, err := reviewStreams(t.Context(), admittedReviewStore{}, pair, []string{"old", "token-b"}); err != nil || prior["retry"].Run != "original" || second.Submission.DesiredReplicationStream.NewGenerationToken != "token-b" {
		t.Fatal("partial retry lost an admitted run", err)
	}
	if _, err := reviewStreams(t.Context(), admittedReviewStore{}, pair, []string{"old", "outdated"}); err == nil {
		t.Fatal("accepted a changed second route")
	}
	s.Request.IdempotencyKey = "new"
	if _, err := reviewStreams(t.Context(), admittedReviewStore{}, compiled, []string{"old"}); err == nil {
		t.Fatal("reused stale approval")
	}
}
