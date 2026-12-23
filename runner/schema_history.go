package runner

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/pipeline"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
)

func emitPendingTables(em *emitter, spec filament.RunSpec) {
	for _, name := range spec.PendingTables {
		emit(em, events.SchemaRevision, name, events.SchemaRevisionEvent{Resource: name, Destination: name, Policy: "review", Outcome: "pending approval"})
	}
}

func prepareDestination(ctx context.Context, em *emitter, sink filament.Schematized, c *pipeline.Conformance, resource, dest string, source, landed rowmodel.Schema) error {
	r := events.SchemaRevisionEvent{Resource: resource, Destination: dest, Source: filament.HistoryModel(source), Landed: filament.HistoryModel(landed), Outcome: "prepared"}
	if p, ok := sink.(filament.SchemaPolicySink); ok {
		r.Policy = string(p.SchemaPolicy())
	}
	if c != nil {
		if live, ok := c.Destinations[resource]; ok {
			r.Inspected = true
			r.Before = filament.HistoryModel(live.Schema)
		}
	}
	var review schema.Review
	if c != nil {
		review = c.Reviews[resource]
		review.Scope = c.ReviewScope
	}
	if (review.Required || len(review.RetainColumns) > 0 || len(review.KeepLimits) > 0) && r.Policy == "" {
		return &schema.BlockError{Resource: dest, Reasons: []string{"schema review requires a checked schema evolution policy"}}
	}
	ctx = schema.WithReview(ctx, review, func(p schema.Proposal) { r.Proposals = append(r.Proposals, p) })
	observed := schema.WithObserver(ctx, func(name string, d schema.Detection) {
		if name == dest {
			for _, change := range d.Changes {
				action := strings.ReplaceAll(string(change.Kind), "_", " ")
				if r.Policy == string(schema.SafeWiden) && change.Kind == schema.ChangeType {
					action = "type change for"
				}
				r.Changes = append(r.Changes, strings.TrimSpace("Sink "+action+" "+change.Field))
			}
		}
		if em != nil {
			emit(em, events.SchemaDetected, name, events.SchemaDetectedEvent(d))
		}
	})
	err := sink.EnsureSchema(observed, dest, landed)
	if errors.Is(err, schema.ErrBlocked) {
		r.Outcome = "blocked"
		if schema.Rejected(err) {
			r.Outcome = "rejected"
		} else if schema.Pending(err) {
			r.Outcome = "pending approval"
		}
	} else if err != nil {
		r.Outcome = "failed"
	}
	if em != nil {
		if err == nil && (len(r.Proposals) > 0 || r.Inspected && len(r.Before.Fields) == 0) {
			em.prepareMu.Lock()
			if em.prepared == nil {
				em.prepared = map[string]bool{}
			}
			em.prepared[resource] = true
			em.prepareMu.Unlock()
		}
		emit(em, events.SchemaRevision, resource, r)
	}
	return err
}

// Confirm once, after the bounded commit or the first certified epoch
// covering this resource. Preparation alone cannot prove a durable write.
func (e *emitter) confirmPrepared(resource string) {
	e.prepareMu.Lock()
	defer e.prepareMu.Unlock()
	if !e.prepared[resource] {
		return
	}
	if err := emitAt(e, events.SchemaVerified, resource, time.Now(), events.SchemaVerifiedEvent{}); err == nil {
		delete(e.prepared, resource)
	}
}
