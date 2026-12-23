package filament

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
)

// SchemaReview identifies the latest observation for a single pipeline route.
type SchemaReview struct {
	Route, SourceID, SinkID, RunID, CheckID string
	Revision                                SchemaRevision
	Proposals                               []SchemaTransition
}

// SchemaTransition is an immutable change to a proposal scoped to one destination.
type SchemaTransition struct {
	ID, Resource, Destination, Route, Column, Kind, Token, State string
	Actor, RunID, CheckID                                        string
	Version, ChangedAt                                           int64
}

// SchemaProposalStore journals decisions and confirms committed preparations.
type SchemaProposalStore interface {
	ConfirmSchema(context.Context, TenantID, RunID, uint64, string) error
	SchemaTransitions(context.Context, TenantID, string) ([]SchemaTransition, error)
}

// SchemaCheckTarget pins a scheduled inspection to its opted-in version.
type SchemaCheckTarget struct {
	Tenant                TenantID
	PipelineID, VersionID string
}

// SchemaCheck records the saved version that produced an observation.
type SchemaCheck struct {
	PipelineID, VersionID string
	Review                SchemaReview
}

// SchemaCheckStore tracks independent inspections and scheduler opt-ins.
type SchemaCheckStore interface {
	ObserveSchemaCheck(context.Context, TenantID, uint64, SchemaCheck) (bool, error)
	HourlySchemaChecks(context.Context) ([]SchemaCheckTarget, error)
}

// SchemaReviewScope binds approvals to the same endpoints on preview and execution.
func SchemaReviewScope(tenant TenantID, pipeline, route, source, sink string, destination Ref) string {
	cfg := NewConfig(destination.Config)
	return fmt.Sprintf("%q", []string{string(tenant), pipeline, route, source, sink, cfg.String("schema"), cfg.String("database")})
}

// SchemaReviewStore retains open decisions independently of run retention.
type SchemaReviewStore interface {
	ObserveSchema(context.Context, TenantID, RunID, uint64, SchemaRevision) (bool, error)
	PipelineSchemaReviews(context.Context, TenantID, string, bool) ([]SchemaReview, error)
}

// ReviewFingerprint excludes timestamps, run IDs and delivery metadata.
func (r SchemaRevision) ReviewFingerprint() string {
	if r.Outcome != "pending approval" && r.Outcome != "blocked" {
		return ""
	}
	// Presentation labels differ between inspections and runs.
	r.Changes = nil
	raw, _ := json.Marshal(r)
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}
