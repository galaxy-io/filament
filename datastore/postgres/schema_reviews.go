package postgres

import (
	"context"
	"errors"

	"github.com/galaxy-io/filament/internal/resolution"

	"github.com/jackc/pgx/v5"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/datastore/postgres/sqlcgen"
)

// HourlySchemaChecks lists active pipelines whose current version opts in.
func (s *Store) HourlySchemaChecks(ctx context.Context) ([]filament.SchemaCheckTarget, error) {
	rows, err := s.q.HourlySchemaChecks(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]filament.SchemaCheckTarget, 0, len(rows))
	for _, row := range rows {
		out = append(out, filament.SchemaCheckTarget{Tenant: filament.TenantID(row.TenantID), PipelineID: row.ID, VersionID: row.VersionID})
	}
	return out, nil
}

// ObserveSchema projects a run only while its saved pipeline version is current.
func (s *Store) ObserveSchema(ctx context.Context, tenant filament.TenantID, run filament.RunID, seq uint64, r filament.SchemaRevision) (bool, error) {
	return s.foldSchema(ctx, tenant, seq, filament.SchemaCheck{Review: filament.SchemaReview{RunID: string(run), Revision: r}}, false)
}

// ConfirmSchema marks the matching committed preparation applied.
func (s *Store) ConfirmSchema(ctx context.Context, tenant filament.TenantID, run filament.RunID, seq uint64, resource string) error {
	_, err := s.foldSchema(ctx, tenant, seq, filament.SchemaCheck{Review: filament.SchemaReview{RunID: string(run), Revision: filament.SchemaRevision{Resource: resource}}}, true)
	return err
}

// ObserveSchemaCheck folds a read-only check against its pinned version.
func (s *Store) ObserveSchemaCheck(ctx context.Context, tenant filament.TenantID, seq uint64, c filament.SchemaCheck) (bool, error) {
	return s.foldSchema(ctx, tenant, seq, c, false)
}

type schemaRepo struct {
	ctx              context.Context
	q                *sqlcgen.Queries
	tenant, pipeline string
}

func (s *Store) foldSchema(ctx context.Context, tenant filament.TenantID, seq uint64, c filament.SchemaCheck, confirm bool) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := s.q.WithTx(tx)
	repo := schemaRepo{ctx, q, string(tenant), c.PipelineID}
	row := c.Review
	var version int64
	if row.RunID != "" {
		scope, err := q.SchemaRunScope(ctx, sqlcgen.SchemaRunScopeParams{TenantID: string(tenant), RunID: row.RunID})
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		row.Route, row.SourceID, row.SinkID = scope.Route, scope.SourceID, scope.SinkID
		repo.pipeline, version = scope.PipelineID, scope.Version
	} else {
		v, err := q.LockSchemaVersion(ctx, sqlcgen.LockSchemaVersionParams{TenantID: string(tenant), PipelineID: c.PipelineID})
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if v.ID != c.VersionID {
			return false, nil
		}
		version = v.Version
	}
	opened, err := resolution.Fold(repo, row, seq, version, confirm)
	if err != nil {
		return false, err
	}
	return opened, tx.Commit(ctx)
}

func (r schemaRepo) Get(row filament.SchemaReview) (resolution.Entry, error) {
	e := resolution.Entry{SchemaReview: filament.SchemaReview{Route: row.Route, SourceID: row.SourceID, SinkID: row.SinkID}}
	v, err := r.q.GetSchemaObservation(r.ctx, sqlcgen.GetSchemaObservationParams{TenantID: r.tenant, PipelineID: r.pipeline, Route: row.Route, SourceID: row.SourceID, SinkID: row.SinkID, ResourceName: row.Revision.Resource})
	if errors.Is(err, pgx.ErrNoRows) {
		return e, nil
	}
	if err != nil {
		return e, err
	}
	e.Sequence, e.Opened, e.Fingerprint = v.EventSeq, v.OpenedSeq, v.Fingerprint
	err = e.Decode(v.Snapshot, v.Lifecycle, v.ObservationID, v.IsCheck != 0)
	return e, err
}

func (r schemaRepo) Save(e resolution.Entry) error {
	snapshot, lifecycle, events, err := e.Encode()
	if err != nil {
		return err
	}
	arg := sqlcgen.SaveSchemaObservationParams{TenantID: r.tenant, PipelineID: r.pipeline, Route: e.Route, SourceID: e.SourceID, SinkID: e.SinkID, ResourceName: e.Revision.Resource, EventSeq: e.Sequence, OpenedSeq: e.Opened, Fingerprint: e.Fingerprint, ObservationID: e.RunID, Snapshot: snapshot, Lifecycle: lifecycle}
	if e.CheckID != "" {
		arg.ObservationID, arg.IsCheck = e.CheckID, 1
	}
	if err := r.q.SaveSchemaObservation(r.ctx, arg); err != nil {
		return err
	}
	for _, event := range events {
		if err := r.q.RecordSchemaTransition(r.ctx, sqlcgen.RecordSchemaTransitionParams{TenantID: r.tenant, PipelineID: r.pipeline, TransitionData: event}); err != nil {
			return err
		}
	}
	return nil
}

func (r schemaRepo) List(pending bool) ([]resolution.Entry, error) {
	rows, err := r.q.PipelineSchemaReviews(r.ctx, sqlcgen.PipelineSchemaReviewsParams{TenantID: r.tenant, PipelineID: r.pipeline, PendingOnly: pending})
	if err != nil {
		return nil, err
	}
	out := make([]resolution.Entry, 0, len(rows))
	for _, v := range rows {
		e := resolution.Entry{SchemaReview: filament.SchemaReview{Route: v.Route, SourceID: v.SourceID, SinkID: v.SinkID}, Sequence: v.EventSeq, Opened: v.OpenedSeq, Fingerprint: v.Fingerprint}
		if err := e.Decode(v.Snapshot, v.Lifecycle, v.ObservationID, v.IsCheck != 0); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// PipelineSchemaReviews returns the current projections in this tenant and pipeline.
func (s *Store) PipelineSchemaReviews(ctx context.Context, tenant filament.TenantID, pipeline string, pendingOnly bool) ([]filament.SchemaReview, error) {
	rows, err := (schemaRepo{ctx, s.q, string(tenant), pipeline}).List(pendingOnly)
	if err != nil {
		return nil, err
	}
	out := make([]filament.SchemaReview, len(rows))
	for i, e := range rows {
		out[i] = e.SchemaReview
	}
	return out, nil
}

// SchemaTransitions returns recent proposal history independently of run retention.
func (s *Store) SchemaTransitions(ctx context.Context, tenant filament.TenantID, pipeline string) ([]filament.SchemaTransition, error) {
	rows, err := s.q.ListSchemaTransitions(ctx, sqlcgen.ListSchemaTransitionsParams{TenantID: string(tenant), PipelineID: pipeline})
	if err != nil {
		return nil, err
	}
	return resolution.History(rows)
}
