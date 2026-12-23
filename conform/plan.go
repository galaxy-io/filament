package conform

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// ErrViolation identifies a value the destination cannot store and the plan
// may not alter.
var ErrViolation = errors.New("conformance violation")

// RuleNotNull identifies an existing null refused by the destination.
const RuleNotNull = "not_null"

// Why a plan may not alter a value.
const (
	// CauseDisabled: the plan was compiled in Enforce mode.
	CauseDisabled = "disabled"
	// CauseKey: the column is part of the primary key, where an altered value
	// can collide with another row's.
	CauseKey = "key"
	// CauseNotNull: the best fit is null and the column is not nullable.
	CauseNotNull = "not_null"
)

// ViolationError reports the first alteration a plan refused. It carries no
// row values.
type ViolationError struct {
	Resource string
	Column   string
	Rule     string
	Action   Action
	Values   int64
	Cause    string
}

func (e *ViolationError) Error() string {
	var why string
	switch e.Cause {
	case CauseKey:
		why = "a primary key column is never altered"
	case CauseNotNull:
		why = "the column is not nullable"
	default:
		why = "conformance is disabled"
	}
	return fmt.Sprintf("conformance: column %q of %q holds %d value(s) the destination cannot store (%s) and %s", e.Column, e.Resource, e.Values, e.Rule, why)
}

func (e *ViolationError) Unwrap() error { return ErrViolation }

// Option adjusts Compile.
type Option func(*compiler)

// WithMode sets what the plan does with a value that does not fit. The
// default is Conform.
func WithMode(m Mode) Option { return func(c *compiler) { c.mode = m } }

// WithRules replaces the built-in rule registry.
func WithRules(r *Registry) Option { return func(c *compiler) { c.rules = r } }

// WithDestination applies the sizes and protections of existing columns.
func WithDestination(schema rowmodel.Schema) Option {
	return func(c *compiler) { c.destination.Schema = schema }
}

// WithSourceSchema preserves source protections through transforms and CDC shaping.
func WithSourceSchema(schema rowmodel.Schema) Option {
	return func(c *compiler) { c.source = schema }
}

// WithOutputColumn resolves source flags once at compile time. Supply
// WithSourceSchema when the transform renames or drops input columns.
func WithOutputColumn(resolve func(string) string) Option {
	return func(c *compiler) { c.outputColumn = resolve }
}

type compiler struct {
	outputColumn func(string) string
	destination  Destination
	source       rowmodel.Schema
	mode         Mode
	rules        *Registry
}

// plannedStep is one step bound to its column.
type plannedStep struct {
	idx  int
	step Step
}

// A budget belongs to one application, never to the shared plan.
type batchBudget struct{ decimalExpansion int }

type budgetedStep interface {
	applyBatch(memory.Allocator, arrow.Array, *batchBudget) (arrow.Array, []Alteration, error)
}

func (b *batchBudget) apply(step Step, mem memory.Allocator, col arrow.Array) (arrow.Array, []Alteration, error) {
	if s, ok := step.(budgetedStep); ok {
		return s.applyBatch(mem, col, b)
	}
	return step.Apply(mem, col)
}

// Plan is the compiled conformance of one resource: the schema it lands as
// and the column steps that fit its batches. A Plan never changes after
// Compile returns and may be applied from many goroutines at once.
type Plan struct {
	sourceKeys, sourceRequired map[string]bool
	outputColumns              map[string]string
	in                         rowmodel.Schema
	out                        rowmodel.Schema
	mode                       Mode
	keys                       map[string]bool
	required                   map[string]bool
	liveRequired               []int

	steps []plannedStep
	// fields are the Arrow fields of the columns the steps rewrite, by index.
	fields map[int]arrow.Field
}

// Compile plans how schema, whose values lie within from, fits into to.
func Compile(schema rowmodel.Schema, from, to Profile, opts ...Option) (*Plan, error) {
	c := compiler{}
	for _, opt := range opts {
		opt(&c)
	}
	if c.mode != Conform && c.mode != Enforce {
		return nil, fmt.Errorf("conformance: unknown mode %d", c.mode)
	}
	if c.rules == nil {
		c.rules = Rules()
	}
	p := &Plan{in: schema.Clone(), out: schema.Clone(), mode: c.mode, keys: make(map[string]bool, len(schema.PrimaryKey)), fields: make(map[int]arrow.Field)}
	p.required = make(map[string]bool)

	p.protectSource(c)
	for _, k := range schema.PrimaryKey {
		p.keys[k] = true
	}

	live := make(map[string]rowmodel.Field, len(c.destination.Fields))
	for _, f := range c.destination.Fields {
		live[f.Name] = f
	}
	for i, f := range schema.Fields {
		dest, exists, err := c.destination.lookup(live, f.Name)
		if err != nil {
			return nil, err
		}
		if slices.Contains(c.destination.PrimaryKey, f.Name) || (exists && slices.Contains(c.destination.PrimaryKey, dest.Name)) {
			p.keys[f.Name] = true
		}
		p.required[f.Name] = p.required[f.Name] || !f.Nullable || (exists && !dest.Nullable)
		if exists && !dest.Nullable {
			p.liveRequired = append(p.liveRequired, i)
		}
		steps, landed, err := c.fit(schema.Engine, f, from, to, dest)
		if err != nil {
			return nil, fmt.Errorf("conformance: column %q of %q: %w", f.Name, schema.Resource, err)
		}
		if (landed.Logical == rowmodel.LogicalString || landed.Logical == rowmodel.LogicalBytes) && dest.Logical == landed.Logical && dest.Length > 0 {
			landed.Length = dest.Length
			landed.Native = ""
		}
		p.out.Fields[i] = landed
		if len(steps) == 0 && landed == f {
			continue
		}
		for _, s := range steps {
			p.steps = append(p.steps, plannedStep{idx: i, step: s})
		}
		p.fields[i] = arrowbatch.Field(landed)
	}
	return p, nil
}

func (p *Plan) protectSource(c compiler) {
	if c.outputColumn != nil {
		p.outputColumns = make(map[string]string, len(c.source.Fields))
		if len(c.source.Fields) == 0 {
			c.source = p.in
		}
	}
	output := func(name string) string {
		if c.outputColumn == nil {
			return name
		}
		if _, ok := p.outputColumns[name]; !ok {
			p.outputColumns[name] = c.outputColumn(name)
		}
		return p.outputColumns[name]
	}
	p.sourceKeys, p.sourceRequired = map[string]bool{}, map[string]bool{}
	for _, k := range c.source.PrimaryKey {
		p.sourceKeys[k] = true
		p.keys[output(k)] = true
	}
	for _, f := range c.source.Fields {
		name := output(f.Name)
		p.sourceRequired[f.Name] = !f.Nullable
		if !f.Nullable {
			p.required[name] = true
		}
	}
	delete(p.keys, "")
	delete(p.required, "")
}

// lookup prefers an exact match. A folded name must identify a single column.
func (d Destination) lookup(live map[string]rowmodel.Field, name string) (rowmodel.Field, bool, error) {
	dest, found := live[name]
	if found || !d.FoldNames {
		return dest, found, nil
	}
	for _, col := range d.Fields {
		if !strings.EqualFold(name, col.Name) {
			continue
		}
		if found {
			return rowmodel.Field{}, false, fmt.Errorf("ambiguous destination column %q", name)
		}
		dest, found = col, true
	}
	return dest, found, nil
}

// A live width also applies when no connector constraint specializes it.
// A width alone makes no promises about encoding or NUL characters.
func withLiveWidth(bounds []Constraint, logical rowmodel.LogicalType, dest rowmodel.Field) []Constraint {
	if logical != dest.Logical || dest.Length <= 0 {
		return bounds
	}
	var width Constraint
	switch logical {
	case rowmodel.LogicalString:
		width = Text{NUL: true, InvalidUTF8: true}
	case rowmodel.LogicalBytes:
		width = Binary{}
	default:
		return bounds
	}
	for _, b := range bounds {
		if b.Kind() == width.Kind() {
			return bounds
		}
	}
	return append(slices.Clip(bounds), width)
}

// fit chains the steps that fit one field, and returns the field as it lands.
// A step that changes the logical type restarts the walk under the new type's
// constraints.
func (c compiler) fit(sourceEngine string, f rowmodel.Field, from, to Profile, dest rowmodel.Field) ([]Step, rowmodel.Field, error) {
	var steps []Step
	seen := map[rowmodel.LogicalType]bool{}
	for !seen[f.Logical] {
		seen[f.Logical] = true
		logical := f.Logical
		bounds := to.Types[logical]
		if extra := c.destination.Extra[dest.Name]; len(extra) > 0 {
			bounds = slices.Concat(bounds, extra)
		}
		bounds = withLiveWidth(bounds, logical, dest)
		// Normalize UUIDs before measuring text and truncate times before
		// checking the destination range, including column-specific bounds.
		if idx := slices.IndexFunc(bounds, func(b Constraint) bool {
			return b.Kind() == KindResolution || b.Kind() == KindUUID
		}); idx > 0 {
			bounds = slices.Clone(bounds)
			first := bounds[idx]
			copy(bounds[1:], bounds[:idx])
			bounds[0] = first
		}
		for _, bound := range bounds {
			if selector, ok := bound.(FieldConstraint); ok {
				bound = selector.ForField(sourceEngine, f, dest)
				if bound == nil {
					continue
				}
			}
			if column, ok := bound.(ColumnConstraint); ok && dest.Name != "" {
				bound = column.ForColumn(dest)
			}
			rule, err := c.rules.rule(bound.Kind())
			if err != nil {
				return nil, f, err
			}
			step, err := rule.Plan(f, from.constraint(logical, bound.Kind()), bound)
			if err != nil {
				return nil, f, err
			}
			if step == nil {
				continue
			}
			steps = append(steps, step)
			f = step.Field()
			// Source guarantees describe the original values only.
			from = Profile{}
			if f.Logical != logical {
				break
			}
		}
		if f.Logical == logical {
			return steps, f, nil
		}
	}
	return nil, f, fmt.Errorf("type conversion cycle at %q", f.Logical)
}

// Schema is the schema of every record Apply returns.
func (p *Plan) Schema() rowmodel.Schema { return p.out.Clone() }

// Identity reports that the plan changes nothing, so Apply can be skipped.
func (p *Plan) Identity() bool { return len(p.fields) == 0 && len(p.liveRequired) == 0 }

// Apply fits rec and returns a record the caller owns, with what it altered.
// The leading columns of rec must match the schema the plan was compiled
// against. Any columns after them pass through unchanged. Columns no step
// touches are shared with rec, not copied. It returns a *ViolationError when
// a value would have to be altered and the plan may not alter it.
func (p *Plan) Apply(mem memory.Allocator, rec arrow.RecordBatch) (arrow.RecordBatch, []ColumnAlteration, error) {
	return p.ApplyMerge(mem, rec, arrowbatch.Operations{})
}

func requiredNulls(col arrow.Array, ops arrowbatch.Operations, key bool, unchanged arrowbatch.Unchanged, idx int) int {
	n := nullCount(col)
	if n == 0 || ops.Len() == 0 || key {
		return n
	}
	for i := range col.Len() {
		if col.IsNull(i) && (ops.At(i) == rowmodel.OpDelete || unchanged.At(i, idx)) {
			n--
		}
	}
	return n
}

// ApplyMerge fits a merge batch. Delete rows carry only keys, so null
// placeholders in their other columns do not violate live NOT NULL bounds.
// An empty operation vector denotes inserts.
func (p *Plan) ApplyMerge(mem memory.Allocator, rec arrow.RecordBatch, ops arrowbatch.Operations) (arrow.RecordBatch, []ColumnAlteration, error) {
	return p.applyMerge(mem, rec, ops, arrowbatch.Unchanged{})
}

// ApplyMergeBatch fits a merge batch without treating inherited fields as SQL nulls.
func (p *Plan) ApplyMergeBatch(mem memory.Allocator, b *arrowbatch.Batch) (arrow.RecordBatch, []ColumnAlteration, error) {
	return p.applyMerge(mem, b.Rows(), b.Operations(), b.Unchanged())
}

func (p *Plan) applyMerge(mem memory.Allocator, rec arrow.RecordBatch, ops arrowbatch.Operations, unchanged arrowbatch.Unchanged) (arrow.RecordBatch, []ColumnAlteration, error) {
	if ops.Len() != 0 && int64(ops.Len()) != rec.NumRows() {
		return nil, nil, fmt.Errorf("conformance: got %d operations for %d rows", ops.Len(), rec.NumRows())
	}
	if err := p.checkInput(rec.Schema()); err != nil {
		return nil, nil, err
	}
	for _, idx := range p.liveRequired {
		n := requiredNulls(rec.Column(idx), ops, p.keys[p.in.Fields[idx].Name], unchanged, idx)
		if n > 0 {
			return nil, nil, &ViolationError{
				Resource: p.in.Resource, Column: p.in.Fields[idx].Name,
				Rule: RuleNotNull, Cause: CauseNotNull, Values: int64(n),
			}
		}
	}
	if len(p.fields) == 0 {
		rec.Retain()
		return rec, nil, nil
	}
	if mem == nil {
		mem = memory.DefaultAllocator
	}
	cols := slices.Clone(rec.Columns())
	for _, c := range cols {
		c.Retain()
	}
	defer func() {
		for _, c := range cols {
			c.Release()
		}
	}()

	var altered []ColumnAlteration
	var budget batchBudget
	start := 0
	for i, s := range p.steps {
		if i == 0 || p.steps[i-1].idx != s.idx {
			start = len(altered)
		}
		out, alterations, err := budget.apply(s.step, mem, cols[s.idx])
		if err != nil {
			return nil, nil, fmt.Errorf("conformance: column %q of %q: %w", p.in.Fields[s.idx].Name, p.in.Resource, err)
		}
		// A rule may null a leaf while keeping its enclosing column valid.
		required := p.required
		if len(alterations) > 0 && required[p.in.Fields[s.idx].Name] && nullCount(out) == nullCount(cols[s.idx]) {
			required = nil
		}
		cols[s.idx].Release()
		cols[s.idx] = out
		for _, a := range alterations {
			if a.Values == 0 {
				continue
			}
			ca := ColumnAlteration{Column: p.in.Fields[s.idx].Name, Alteration: a}
			if err := p.check(ca, p.keys, required); err != nil {
				return nil, nil, err
			}
			altered = append(altered, ca)
		}
		// Attribute overlap while the arrays still have comparable storage.
		// A later lossless cast may turn the time into a string.
		if len(alterations) > 0 && p.in.Fields[s.idx].Logical != rowmodel.LogicalDecimal && len(altered)-start > 1 {
			markRepeated(rec.Column(s.idx), out, altered[start:])
		}
	}
	fields := slices.Clone(rec.Schema().Fields())
	for i, f := range p.fields {
		// Time and timestamp steps preserve the input array's storage unit.
		if f.Type.ID() == arrow.TIMESTAMP || f.Type.ID() == arrow.TIME64 {
			f.Type = cols[i].DataType()
		}
		fields[i] = f
	}
	metadata := rec.Schema().Metadata()
	return array.NewRecordBatch(arrow.NewSchema(fields, &metadata), cols, rec.NumRows()), altered, nil
}

// Admit applies the plan's policy to alterations made outside it, such as a
// source that had to null a value its storage type cannot carry. On success,
// renamed columns are reported under their output names.
func (p *Plan) Admit(altered []ColumnAlteration) error {
	for _, a := range altered {
		if a.Values == 0 {
			continue
		}
		if p.outputColumns != nil {
			if err := p.check(a, p.sourceKeys, p.sourceRequired); err != nil {
				return err
			}
			if name, ok := p.outputColumns[a.Column]; ok {
				a.Column = name
			}
			if a.Column == "" {
				continue
			}
		}
		if err := p.admit(a); err != nil {
			return err
		}
	}
	if p.outputColumns != nil {
		for i, a := range altered {
			if name := p.outputColumns[a.Column]; name != "" {
				altered[i].Column = name
			}
		}
	}
	return nil
}

func (p *Plan) admit(a ColumnAlteration) error {
	return p.check(a, p.keys, p.required)
}

func (p *Plan) check(a ColumnAlteration, keys, required map[string]bool) error {
	var cause string
	switch {
	case p.mode == Enforce:
		cause = CauseDisabled
	case keys[a.Column]:
		cause = CauseKey
	case a.Action == ActionNull && required[a.Column]:
		cause = CauseNotNull
	default:
		return nil
	}
	return &ViolationError{Resource: p.in.Resource, Column: a.Column, Rule: a.Rule, Action: a.Action, Values: a.Values, Cause: cause}
}

// checkInput confirms the record was built from the compiled schema, by
// column count and by name at each position.
func (p *Plan) checkInput(s *arrow.Schema) error {
	if s.NumFields() < len(p.in.Fields) {
		return fmt.Errorf("conformance: record has %d columns, plan expects at least %d", s.NumFields(), len(p.in.Fields))
	}
	for i, f := range p.in.Fields {
		if got := s.Field(i).Name; got != f.Name {
			return fmt.Errorf("conformance: column %d is %q, plan expects %q", i, got, f.Name)
		}
	}
	return nil
}

// Text cleanup can precede JSON validation, and a timestamp may lose
// precision before a narrower live range nulls it. Count each cell once.
func markRepeated(before, after arrow.Array, counts []ColumnAlteration) {
	var changed int64
	switch a := before.(type) {
	case *array.String:
		if b, ok := after.(*array.String); ok {
			changed = changedValues(a, b)
		} else {
			return
		}
	case *array.Timestamp:
		if b, ok := after.(*array.Timestamp); ok {
			changed = changedValues(a, b)
		} else {
			return
		}
	case *array.Time64:
		if b, ok := after.(*array.Time64); ok {
			changed = changedValues(a, b)
		} else {
			return
		}
	default:
		return
	}
	for i := range counts {
		first := min(changed, counts[i].Values-counts[i].Repeated)
		counts[i].Repeated = counts[i].Values - first
		changed -= first
	}
}

type comparableArray[T comparable] interface {
	arrow.Array
	Value(int) T
}

func changedValues[T comparable](a, b comparableArray[T]) int64 {
	var changed int64
	for i := range a.Len() {
		if a.IsValid(i) && (b.IsNull(i) || a.Value(i) != b.Value(i)) {
			changed++
		}
	}
	return changed
}
