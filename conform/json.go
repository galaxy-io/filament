package conform

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/rowmodel"
)

// KindJSON requires a JSON type to hold a document its destination can parse.
const KindJSON Kind = "json"

// Rule identities of the JSON rule.
const (
	// RuleJSONInvalid: the text is not a JSON document.
	RuleJSONInvalid = "json.invalid"
	// RuleJSONNUL: the document has the escape \u0000 in a string, which the
	// destination's JSON type refuses.
	RuleJSONNUL = "json.nul"
)

// JSON says the type parses what it stores, so text that is not a JSON
// document lands as null. A source declares it to say every value it emits
// is one.
type JSON struct {
	// EscapedNUL reports that a string in the document may hold the escape
	// \u0000.
	EscapedNUL bool
}

// Kind implements Constraint.
func (JSON) Kind() Kind { return KindJSON }

type jsonRule struct{}

func (jsonRule) Kind() Kind { return KindJSON }

func (jsonRule) Plan(f rowmodel.Field, from, to Constraint) (Step, error) {
	if f.Logical != rowmodel.LogicalJSON {
		return nil, fmt.Errorf("a JSON constraint cannot bound %q", f.Logical)
	}
	src, err := constraintAs[JSON](from)
	if err != nil {
		return nil, err
	}
	dst, err := constraintAs[JSON](to)
	if err != nil {
		return nil, err
	}
	step := jsonStep{field: f, parse: src == nil, nul: (src == nil || src.EscapedNUL) && !dst.EscapedNUL}
	if !step.parse && !step.nul {
		return nil, nil
	}
	return step, nil
}

// jsonStep nulls the documents the destination cannot parse or store.
type jsonStep struct {
	field      rowmodel.Field
	parse, nul bool
}

func (s jsonStep) Field() rowmodel.Field { return s.field }

func (s jsonStep) Apply(mem memory.Allocator, col arrow.Array) (arrow.Array, []Alteration, error) {
	c, ok := col.(*array.String)
	if !ok {
		return nil, nil, fmt.Errorf("a JSON column is stored as %s", col.DataType())
	}
	// ValueOffsets has one more entry than the column has values, and both
	// it and ValueBytes start at the column's own first value.
	text, ends := c.ValueBytes(), c.ValueOffsets()
	var invalid, nul []int
	for i := range c.Len() {
		if c.IsNull(i) {
			continue
		}
		doc := text[ends[i]-ends[0] : ends[i+1]-ends[0]]
		switch {
		case s.parse && !json.Valid(doc):
			invalid = append(invalid, i)
		case s.nul && escapedNUL(doc):
			nul = append(nul, i)
		}
	}
	out := nulled(RuleJSONInvalid, len(invalid))
	out = append(out, nulled(RuleJSONNUL, len(nul))...)
	return withNulls(mem, col, append(invalid, nul...)), out, nil
}

// escapedNUL reports whether doc spells the escape \u0000. A backslash that
// is itself escaped does not start one.
func escapedNUL(doc []byte) bool {
	const escape = `\u0000`
	for {
		i := bytes.Index(doc, []byte(escape))
		if i < 0 {
			return false
		}
		slashes := 0
		for j := i - 1; j >= 0 && doc[j] == '\\'; j-- {
			slashes++
		}
		if slashes%2 == 0 {
			return true
		}
		doc = doc[i+len(escape):]
	}
}
