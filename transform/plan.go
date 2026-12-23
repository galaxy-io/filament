package transform

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/compute"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/arrow/scalar"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// Plan is a compiled transform for one resource: the schema it produces and
// the ordered column operations that produce it. A Plan never changes after
// Compile returns and may be applied from many goroutines at once.
type Plan struct {
	outputs  map[string]string
	in       rowmodel.Schema
	out      rowmodel.Schema
	arrowOut *arrow.Schema
	ops      []op
}

// newPlan binds the compiler's output to the Arrow schema Apply will emit.
func newPlan(in, out rowmodel.Schema, ops []op) *Plan {
	return &Plan{in: in.Clone(), out: out, arrowOut: arrowbatch.Schema(out), ops: ops}
}

// OutputColumn resolves a source column through renames. It returns an empty
// string for a dropped column even if a later step reuses its name.
func (p *Plan) OutputColumn(name string) string { return p.outputs[name] }

// Invokes reports whether Apply calls an alchemy function.
func (p *Plan) Invokes() bool {
	return slices.ContainsFunc(p.ops, func(o op) bool { _, ok := o.(alchemyOp); return ok })
}

// Reshapes reports whether Apply may return a different number of rows than it was given.
func (p *Plan) Reshapes() bool {
	return slices.ContainsFunc(p.ops, func(o op) bool { a, ok := o.(alchemyOp); return ok && a.free })
}

// Schema is the schema of every record Apply returns.
func (p *Plan) Schema() rowmodel.Schema { return p.out.Clone() }

// Apply runs the plan over rec and returns a new record the caller owns. The
// leading columns of rec must match the schema the plan was compiled against.
// Any columns after them pass through unchanged and land after the plan's
// output, so a caller may append its own fields to a batch without the plan
// knowing. Columns the plan does not touch are shared with rec, not copied.
func (p *Plan) Apply(ctx context.Context, mem memory.Allocator, rec arrow.RecordBatch) (arrow.RecordBatch, error) {
	if err := p.checkInput(rec.Schema()); err != nil {
		return nil, err
	}
	if mem == nil {
		mem = memory.DefaultAllocator
	}
	ctx = compute.WithAllocator(ctx, mem)

	// Pass-through columns stay out of the frame so a step that adds a column
	// lands before them, in the order outputSchema promises.
	n := len(p.in.Fields)
	f := frame{rows: int(rec.NumRows()), cols: slices.Clone(rec.Columns()[:n])}
	for _, c := range f.cols {
		c.Retain()
	}
	defer f.release()

	for _, o := range p.ops {
		if err := o.apply(ctx, &f); err != nil {
			return nil, fmt.Errorf("transform: %w", err)
		}
	}
	pass := rec.Columns()[n:]
	if int64(f.rows) != rec.NumRows() && len(pass) > 0 {
		resized, err := resize(mem, pass, f.rows)
		if err != nil {
			return nil, fmt.Errorf("transform: a step returned %d rows for %d: %w", f.rows, rec.NumRows(), err)
		}
		defer func() {
			for _, c := range resized {
				c.Release()
			}
		}()
		pass = resized
	}
	cols := append(slices.Clone(f.cols), pass...)
	return array.NewRecordBatch(p.outputSchema(rec.Schema()), cols, int64(f.rows)), nil
}

// resize rebuilds pass-through columns at rows rows. Only a column that holds one value throughout, as a run's
// lineage columns do, can follow a changed row count.
func resize(mem memory.Allocator, pass []arrow.Array, rows int) (out []arrow.Array, err error) {
	defer func() {
		if err != nil {
			for _, c := range out {
				c.Release()
			}
		}
	}()
	for _, col := range pass {
		if col.Len() == 0 {
			return out, errors.New("pass-through columns of an empty batch cannot be rebuilt")
		}
		value, err := scalar.GetScalar(col, 0)
		if err != nil {
			return out, err
		}
		same, err := scalar.MakeArrayFromScalar(value, col.Len(), mem)
		if err != nil {
			return out, err
		}
		constant := array.Equal(col, same)
		same.Release()
		if !constant {
			return out, errors.New("pass-through columns vary by row and no longer line up")
		}
		resized, err := scalar.MakeArrayFromScalar(value, rows, mem)
		if err != nil {
			return out, err
		}
		out = append(out, resized)
	}
	return out, nil
}

// outputSchema is the plan's output schema followed by any pass-through
// fields taken from in.
func (p *Plan) outputSchema(in *arrow.Schema) *arrow.Schema {
	n := len(p.in.Fields)
	if in.NumFields() == n {
		return p.arrowOut
	}
	fields := append(slices.Clone(p.arrowOut.Fields()), in.Fields()[n:]...)
	return arrow.NewSchema(fields, nil)
}

// checkInput confirms the record was built from the compiled schema, by
// column count and by name at each position.
func (p *Plan) checkInput(s *arrow.Schema) error {
	if s.NumFields() < len(p.in.Fields) {
		return fmt.Errorf("transform: record has %d columns, plan expects at least %d", s.NumFields(), len(p.in.Fields))
	}
	for i, f := range p.in.Fields {
		if got := s.Field(i).Name; got != f.Name {
			return fmt.Errorf("transform: column %d is %q, plan expects %q", i, got, f.Name)
		}
	}
	return nil
}
