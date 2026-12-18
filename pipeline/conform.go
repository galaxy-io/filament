package pipeline

import (
	"fmt"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/telemetry"
	"github.com/galaxy-io/filament/transform"
)

// Conformance configures the stage that fits each batch to the sink's types
// before the read-side CRC, so the CRC covers what the sink is handed.
type Conformance struct {
	// From bounds what the source may emit and To what the sink holds.
	From, To conform.Profile
	// Mode is Conform to alter and count, or Enforce to fail the resource on
	// the first value that would have to be altered.
	Mode conform.Mode
	// Rules replaces the built-in rule registry when set.
	Rules *conform.Registry
	// Destinations holds live column bounds keyed by source resource.
	Destinations map[string]conform.Destination
}

// Landed is the schema a resource's batches carry to the sink, given the
// shaped schema they are built in. The runner materializes the same schema
// before the first Apply.
func (c *Conformance) Landed(shaped rowmodel.Schema) (rowmodel.Schema, error) {
	// The landed schema depends on the sink's bounds alone.
	plan, err := c.compile(shaped, conform.Profile{}, rowmodel.Schema{}, nil)
	if err != nil {
		return rowmodel.Schema{}, err
	}
	return plan.Schema(), nil
}

func (c *Conformance) compile(shaped rowmodel.Schema, from conform.Profile, source rowmodel.Schema, transformed *transform.Plan) (*conform.Plan, error) {
	live := c.Destinations[shaped.Resource]
	opts := []conform.Option{conform.WithMode(c.Mode), conform.WithColumns(live), conform.WithSourceSchema(source)}
	if transformed != nil {
		opts = append(opts, conform.WithOutputColumn(transformed.OutputColumn))
	}
	if c.Rules != nil {
		opts = append(opts, conform.WithRules(c.Rules))
	}
	return conform.Compile(shaped, from, c.To, opts...)
}

// conformFor compiles the conformance of one resource against the layout its
// batches reach the writer in: the transform's output when it has one,
// shaped like the builder's. Called with registryMu held.
func (p *Pipeline) conformFor(resource string, built, source rowmodel.Schema, transformed *transform.Plan) (*conform.Plan, error) {
	if p.conformance == nil {
		return nil, nil
	}
	shaped, from := built, p.conformance.From
	if transformed != nil {
		// A transform can compute a value its source never emits, such as a
		// NaN from a division, so the source's bounds no longer hold.
		from = conform.Profile{}
	}
	shaped.Resource = resource
	plan, err := p.conformance.compile(shaped, from, source, transformed)
	if err != nil {
		return nil, conformanceError(fmt.Errorf("pipeline: %w", err))
	}
	return plan, nil
}

// conformBatch fits b to the sink's types. It returns the batch the writer
// goes on with, which replaces b when a column changed, and false after
// reporting a failure. b is released when it is replaced.
func (p *Pipeline) conformBatch(b *arrowbatch.Batch, mode filament.WriteMode) (*arrowbatch.Batch, bool) {
	p.registryMu.Lock()
	plan := p.schemas[b.Resource].conform
	p.registryMu.Unlock()
	if plan == nil || (plan.Identity() && len(b.Flagged) == 0) {
		return b, true
	}
	altered := make([]conform.ColumnAlteration, 0, len(b.Flagged))
	for _, f := range b.Flagged {
		altered = append(altered, conform.ColumnAlteration{Column: f.Column, Alteration: conform.Alteration{Rule: f.Rule, Action: conform.ActionNull, Values: f.Values}})
	}
	out := b
	err := plan.Admit(altered)
	if err == nil && !plan.Identity() {
		var ops arrowbatch.Operations
		if mode == filament.WriteMerge {
			ops = b.Operations()
		}
		rows, fitted, applyErr := plan.ApplyMerge(p.alloc, b.Rows(), ops)
		if err = applyErr; err == nil {
			out = b.WithRows(rows)

			altered = append(altered, fitted...)
		}
	}
	if err != nil {
		p.drop(b, Failure{Resource: b.Resource, Scope: ScopeResource, Err: conformanceError(fmt.Errorf("conform %s seq %d: %w", b.Resource, b.Seq, err))})
		return b, false
	}
	if len(altered) > 0 {
		columns := make([]events.ConformedColumn, len(altered))
		for i, a := range altered {
			columns[i] = events.ConformedColumn{Column: a.Column, Rule: a.Rule, Action: string(a.Action), Values: a.Values, Repeated: a.Repeated}
		}
		if in := p.stream; in != nil && in.epoch != nil {
			state := filament.ResourceState{Conformed: in.epochConformed[b.Resource]}
			for _, a := range columns {
				state.AddConformed(a.Column, a.Rule, a.Action, a.Values, a.Repeated)
			}
			in.epochConformed[b.Resource] = state.Conformed
		}
		p.publish(events.NewFact(events.BatchConformed, events.Envelope{Resource: b.Resource}, events.BatchConformedEvent{Alterations: columns}))
	}
	out.Flagged = nil
	if out != b {
		b.Release()
	}
	return out, true
}

// conformanceError marks a failure of the conformance stage.
func conformanceError(err error) error {
	return telemetry.WithErrorType(telemetry.ErrorTypeConformance, err)
}
