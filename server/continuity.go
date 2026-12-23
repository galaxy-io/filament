package server

import (
	"context"
	"errors"
	"slices"

	"connectrpc.com/connect"

	"github.com/galaxy-io/filament"
	v1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/internal/compile"
	"github.com/galaxy-io/filament/internal/continuity"
	"github.com/galaxy-io/filament/internal/runs"
)

type streamReviewer interface {
	ReviewReplicationStream(context.Context, filament.ReplicationStream) (*continuity.Review, error)
}

// Check all routes before starting the first one. Scheduled runs have no
// consent tokens and are guarded by the same check at admission.
func reviewStreams(ctx context.Context, store filament.DataStore, compiled []compile.CompiledRun, tokens []string) (map[string]filament.RunState, error) {
	reviewer, ok := store.(streamReviewer)
	if !ok {
		return nil, nil
	}
	var reviews []*continuity.Review
	var streams []*filament.ReplicationStream
	admitted := make(map[string]filament.RunState)
	for _, run := range compiled {
		desired := run.Submission.DesiredReplicationStream
		if desired == nil {
			continue
		}
		// A retry may arrive after the approved generation is already active.
		// A successor waiting for its predecessor to drain is also admitted.
		req := run.Submission.Request
		if len(tokens) > 0 && req.IdempotencyKey != "" {
			state, err := store.LoadRun(ctx, req.Tenant, runs.IDFor(req))
			if err != nil && !errors.Is(err, filament.ErrNotFound) {
				return nil, connect.NewError(connect.CodeInternal, err)
			}
			if err == nil && state.Request.ReplicationStream != nil && state.Request.IdempotencyKey == req.IdempotencyKey && state.Request.PipelineID == req.PipelineID {
				admitted[req.IdempotencyKey] = state
				continue
			}
		}
		review, err := reviewer.ReviewReplicationStream(ctx, *desired)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		if review == nil {
			continue
		}
		reviews = append(reviews, review)
		streams = append(streams, desired)
	}
	if len(reviews) == 0 && len(tokens) > len(admitted) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("stream settings changed, start the run again"))
	}
	if len(tokens) > len(reviews)+len(admitted) || len(tokens) < len(reviews) || slices.ContainsFunc(reviews, func(r *continuity.Review) bool { return !slices.Contains(tokens, r.Token) }) {
		return nil, reviewRequired(reviews)
	}
	for i, review := range reviews {
		streams[i].NewGenerationToken = review.Token
	}
	return admitted, nil
}

func streamReviewError(err error) error {
	var review *continuity.Review
	if errors.As(err, &review) {
		return reviewRequired([]*continuity.Review{review})
	}
	return nil
}

func reviewRequired(reviews []*continuity.Review) error {
	err := connect.NewError(connect.CodeFailedPrecondition, reviews[0])
	for _, r := range reviews {
		detail, detailErr := connect.NewErrorDetail(&v1.StreamContinuityReview{Route: r.Route, Reason: r.Reason, Token: r.Token})
		if detailErr != nil {
			return connect.NewError(connect.CodeInternal, detailErr)
		}
		err.AddDetail(detail)
	}
	return err
}
