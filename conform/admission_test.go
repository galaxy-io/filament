package conform_test

import (
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestExistingNullInRequiredColumn(t *testing.T) {
	mem := checked(t)
	schema, rec := record(t, mem, column{nullable("name", rowmodel.LogicalString), []any{"a", nil, "b"}})
	live := schema.Clone()
	live.Fields[0].Nullable = false
	for _, mode := range []conform.Mode{conform.Conform, conform.Enforce} {
		p, err := conform.Compile(schema, conform.Profile{}, conform.Profile{}, conform.WithDestination(live), conform.WithMode(mode))
		if err != nil {
			t.Fatal(err)
		}
		if p.Identity() {
			t.Error("required column check would be skipped")
		}
		slice := rec.NewSlice(1, 3)
		defer slice.Release()
		out, changes, err := p.Apply(mem, slice)
		if out != nil {
			out.Release()
		}
		var v *conform.ViolationError
		if !errors.As(err, &v) || v.Column != "name" || v.Cause != conform.CauseNotNull || v.Values != 1 || len(changes) != 0 {
			t.Errorf("unexpected admission: %v, %v", err, changes)
		}
	}
}

func TestConcurrentSlicedNulls(t *testing.T) {
	mem := checked(t)
	schema, rec := record(t, mem, column{nullable("v", rowmodel.LogicalFloat64), []any{nil, nil, 3.0, math.NaN(), nil}})
	slice := rec.NewSlice(1, 4)
	defer slice.Release()
	p, err := conform.Compile(schema, conform.Profile{}, profile(rowmodel.LogicalFloat64, conform.Float{}))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			out, _, err := p.Apply(mem, slice)
			if err != nil {
				t.Error(err)
				return
			}
			defer out.Release()
			if out.Column(0).NullN() != 2 || out.Column(0).IsNull(1) {
				t.Error("incorrect validity bitmap")
			}
		})
	}
	wg.Wait()
}

func TestTimeTextOverlap(t *testing.T) {
	mem := checked(t)
	schema, rec := record(t, mem, column{nullable("v", rowmodel.LogicalTime), []any{
		25*time.Hour + 456*time.Microsecond, time.Microsecond, 25 * time.Hour,
	}})
	dst := profile(rowmodel.LogicalTime, conform.Resolution{Micros: 1000}, conform.Day, conform.LandsAs{Logical: rowmodel.LogicalString})
	p, err := conform.Compile(schema, conform.Profile{}, dst)
	if err != nil {
		t.Fatal(err)
	}
	out, changes, err := p.Apply(mem, rec)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	if len(changes) != 2 || changes[0].Values != 2 || changes[1].Values != 2 || changes[0].Repeated+changes[1].Repeated != 1 {
		t.Fatal(changes)
	}
}

func TestNanosecondTimeText(t *testing.T) {
	mem := checked(t)
	dt := &arrow.Time64Type{Unit: arrow.Nanosecond}
	b := array.NewRecordBuilder(mem, arrow.NewSchema([]arrow.Field{{Name: "v", Type: dt}}, nil))
	defer b.Release()
	b.Field(0).(*array.Time64Builder).AppendValues([]arrow.Time64{1000, 1001, 1, 1234567890}, nil)
	rec := b.NewRecordBatch()
	defer rec.Release()
	schema := rowmodel.Schema{Fields: []rowmodel.Field{nullable("v", rowmodel.LogicalTime)}}
	p, err := conform.Compile(schema, conform.Profile{}, profile(rowmodel.LogicalTime, conform.LandsAs{Logical: rowmodel.LogicalString}), conform.WithMode(conform.Enforce))
	if err != nil {
		t.Fatal(err)
	}
	out, changes := apply(t, mem, p, rec)
	equal(t, text(out.Column(0)), []string{"00:00:00.000001", "00:00:00.000001001", "00:00:00.000000001", "00:00:01.23456789"})
	if len(changes) != 0 {
		t.Fatal(changes)
	}
}

func TestNegativeTimeText(t *testing.T) {
	mem := checked(t)
	schema := rowmodel.Schema{Fields: []rowmodel.Field{nullable("v", rowmodel.LogicalTime)}}
	p, err := conform.Compile(schema, conform.Profile{}, profile(rowmodel.LogicalTime, conform.LandsAs{Logical: rowmodel.LogicalString}))
	if err != nil {
		t.Fatal(err)
	}
	for _, unit := range []arrow.TimeUnit{arrow.Nanosecond, arrow.Microsecond} {
		dt := &arrow.Time64Type{Unit: unit}
		b := array.NewRecordBuilder(mem, arrow.NewSchema([]arrow.Field{{Name: "v", Type: dt}}, nil))
		defer b.Release()
		for _, v := range []arrow.Time64{-1, -arrow.Time64(time.Second / unit.Multiplier()), math.MinInt64} {
			b.Field(0).(*array.Time64Builder).Append(v)
			rec := b.NewRecordBatch()
			out, _, err := p.Apply(mem, rec)
			rec.Release()
			if out != nil {
				out.Release()
			}
			if err == nil {
				t.Errorf("accepted negative %s time %d", unit, v)
			}
		}
	}
}

func TestTemporalSnapshotsAndIntersection(t *testing.T) {
	mem := checked(t)
	schema, rec := record(t, mem, column{nullable("v", rowmodel.LogicalTimestamp), []any{time.UnixMicro(450), time.UnixMicro(1450), time.UnixMicro(-1)}})
	live := schema.Clone()
	live.Fields[0].Resolution = 125
	minimum, maximum := time.UnixMicro(0), time.UnixMicro(999)
	dst := profile(rowmodel.LogicalTimestamp, conform.Temporal{Min: &minimum, Max: &maximum}, conform.Resolution{Micros: 200})
	p, err := conform.Compile(schema, conform.Profile{}, dst, conform.WithDestination(live))
	if err != nil {
		t.Fatal(err)
	}
	minimum, maximum = time.UnixMicro(-2000), time.UnixMicro(2000)
	out, _ := apply(t, mem, p, rec)
	c := out.Column(0).(*array.Timestamp)
	if p.Schema().Fields[0].Resolution != 1000 || c.IsNull(0) || c.Value(0) != 0 || !c.IsNull(1) || !c.IsNull(2) {
		t.Fatalf("unexpected grid or bounds: %v", c)
	}
}

func TestUUIDBeforeTextWidth(t *testing.T) {
	mem := checked(t)
	const id = "550e8400-e29b-41d4-a716-446655440000"
	schema, rec := record(t, mem, column{nullable("id", rowmodel.LogicalUUID), []any{"{" + id + "}"}})
	dst := profile(rowmodel.LogicalUUID, conform.Text{MaxBytes: 36})
	live := conform.Destination{Schema: schema}
	live.Add("id", conform.UUID{})
	p, err := conform.Compile(schema, conform.Profile{}, dst, conform.WithColumns(live))
	if err != nil {
		t.Fatal(err)
	}
	out, changes := apply(t, mem, p, rec)
	if len(changes) != 0 || out.Column(0).ValueStr(0) != id {
		t.Fatal(changes)
	}
}

func TestNumberRejectsText(t *testing.T) {
	for _, pair := range [][2]rowmodel.LogicalType{
		{rowmodel.LogicalString, rowmodel.LogicalUUID},
		{rowmodel.LogicalJSON, rowmodel.LogicalString},
		{rowmodel.LogicalString, rowmodel.LogicalArray},
		{rowmodel.LogicalInt32, rowmodel.LogicalFloat32},
	} {
		schema := rowmodel.Schema{Fields: []rowmodel.Field{nullable("v", pair[0])}}
		live := rowmodel.Schema{Fields: []rowmodel.Field{nullable("v", pair[1])}}
		if _, err := conform.Compile(schema, conform.Profile{}, profile(pair[0], conform.Number{}), conform.WithDestination(live)); err == nil {
			t.Errorf("accepted %v", pair)
		}
	}
}

type elementCounts struct{ field rowmodel.Field }

func (elementCounts) Kind() conform.Kind { return customBound{}.Kind() }
func (r elementCounts) Plan(f rowmodel.Field, _, _ conform.Constraint) (conform.Step, error) {
	r.field = f
	return r, nil
}
func (r elementCounts) Field() rowmodel.Field { return r.field }
func (elementCounts) Apply(_ memory.Allocator, a arrow.Array) (arrow.Array, []conform.Alteration, error) {
	counts := []conform.Alteration{{Rule: "empty", Action: conform.ActionNull}}
	if a.ValueStr(0) == "changed" {
		counts = append(counts, conform.Alteration{Rule: "positive", Action: conform.ActionReplace, Values: 1})
	}
	a.Retain()
	return a, counts, nil
}

func TestArrayAdmission(t *testing.T) {
	mem := checked(t)
	f := rowmodel.Field{Name: "v", Logical: rowmodel.LogicalArray}
	decode := func(mem memory.Allocator, v string) (arrow.Array, func(arrow.Array) (string, error), error) {
		b := array.NewStringBuilder(mem)
		defer b.Release()
		b.Append(v)
		return b.NewArray(), func(a arrow.Array) (string, error) {
			if a.IsNull(0) {
				return "{NULL}", nil
			}
			return a.ValueStr(0), nil
		}, nil
	}
	schema, rec := record(t, mem, column{f, []any{"changed"}})
	e := conform.Elements{Logical: rowmodel.LogicalString, Decode: decode, Bound: conform.Enum{Labels: []string{"ok"}}}
	dst := profile(f.Logical, e)
	p, err := conform.Compile(schema, conform.Profile{}, dst)
	if err != nil {
		t.Fatal(err)
	}
	out, changes := apply(t, mem, p, rec)
	if out.Column(0).ValueStr(0) != "{NULL}" || changes["v/enum.invalid"] != 1 {
		t.Fatal(changes)
	}
	for _, mode := range []conform.Mode{conform.Conform, conform.Enforce} {
		keyed := schema.Clone()
		keyed.PrimaryKey = []string{"v"}
		if mode == conform.Enforce {
			keyed.PrimaryKey = nil
		}
		p, err = conform.Compile(keyed, conform.Profile{}, dst, conform.WithMode(mode))
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := p.Apply(mem, rec); !errors.Is(err, conform.ErrViolation) {
			t.Fatalf("expected protected array violation: %v", err)
		}
	}
	rules := conform.Rules()
	rules.Register(elementCounts{})
	e.Bound = customBound{}
	p, err = conform.Compile(schema, conform.Profile{}, profile(f.Logical, e), conform.WithRules(rules))
	if err != nil {
		t.Fatal(err)
	}
	result, counts, err := p.Apply(mem, rec)
	if err != nil {
		t.Fatal(err)
	}
	defer result.Release()
	if len(counts) != 1 || counts[0].Values != 1 || counts[0].Repeated != 0 {
		t.Fatal(counts)
	}
	_, unchanged := record(t, mem, column{f, []any{"ok"}})
	p, err = conform.Compile(schema, conform.Profile{}, profile(f.Logical, e), conform.WithRules(rules), conform.WithMode(conform.Enforce))
	if err != nil {
		t.Fatal(err)
	}
	if _, got := apply(t, mem, p, unchanged); len(got) != 0 {
		t.Fatalf("counted empty leaf alteration: %v", got)
	}
}
