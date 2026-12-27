package conform

import (
	"encoding/json"
	"fmt"
	"strconv"
	"unicode/utf8"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/rowmodel"
)

// KindJSON requires a JSON type to hold a document its destination can parse.
const KindJSON Kind = "json"

// Rule identities of the JSON rule.
const (
	// RuleJSONInvalid covers invalid syntax, Unicode and unsupported numbers.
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
	// UnpairedSurrogates permits syntactically valid Unicode escapes in
	// storage that preserves the raw document without decoding strings.
	UnpairedSurrogates bool
	// Numeric limits apply to tokens outside strings after accounting for
	// the exponent. Zero leaves the corresponding side unbounded.
	MaxIntegerDigits  int
	MaxFractionDigits int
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
	return jsonStep{field: f, parse: src == nil, dst: *dst}, nil
}

// jsonStep nulls the documents the destination cannot parse or store.
type jsonStep struct {
	field rowmodel.Field
	parse bool
	dst   JSON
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
	var number decimalText
	for i := range c.Len() {
		if c.IsNull(i) {
			continue
		}
		doc := text[ends[i]-ends[0] : ends[i+1]-ends[0]]
		switch s.check(doc, &number) {
		case RuleJSONInvalid:
			invalid = append(invalid, i)
		case RuleJSONNUL:
			nul = append(nul, i)
		}
	}
	out := nulled(RuleJSONInvalid, len(invalid))
	out = append(out, nulled(RuleJSONNUL, len(nul))...)
	return withNulls(mem, col, append(invalid, nul...)), out, nil
}

// A syntax guarantee does not guarantee paired surrogates or that numeric
// tokens fit. Walk escapes and numbers without decoding strings or floats.
func (s jsonStep) check(doc []byte, number *decimalText) string {
	if !utf8.Valid(doc) || (s.parse && !json.Valid(doc)) {
		return RuleJSONInvalid
	}
	bounded := s.dst.MaxIntegerDigits > 0 || s.dst.MaxFractionDigits > 0
	quoted := false
	for i := 0; i < len(doc); i++ {
		switch {
		case doc[i] == '"':
			quoted = !quoted
		case quoted && doc[i] == '\\':
			width, rule := s.escape(doc[i:])
			if rule != "" {
				return rule
			}
			i += width - 1
		case bounded && !quoted && doc[i] >= '0' && doc[i] <= '9':
			start := i
			for i+1 < len(doc) && numberByte(doc[i+1]) {
				i++
			}
			if number.parse(string(doc[start:i+1])) != nil || !s.dst.holdsNumber(number) {
				return RuleJSONInvalid
			}
		}
	}
	return ""
}

// escape consumes one complete escape or UTF-16 surrogate pair. Consuming
// escaped backslashes here keeps literal text such as \\ud800 intact.
func (s jsonStep) escape(doc []byte) (int, string) {
	if len(doc) < 2 {
		return 0, RuleJSONInvalid
	}
	if doc[1] != 'u' {
		return 2, ""
	}
	code, ok := unicodeEscape(doc[1:])
	if !ok || (!s.dst.UnpairedSurrogates && code >= 0xdc00 && code <= 0xdfff) {
		return 0, RuleJSONInvalid
	}
	if code == 0 && !s.dst.EscapedNUL {
		return 0, RuleJSONNUL
	}
	if s.dst.UnpairedSurrogates || code < 0xd800 || code > 0xdbff {
		return 6, ""
	}
	if len(doc) < 12 || doc[6] != '\\' {
		return 0, RuleJSONInvalid
	}
	low, ok := unicodeEscape(doc[7:])
	if !ok || low < 0xdc00 || low > 0xdfff {
		return 0, RuleJSONInvalid
	}
	return 12, ""
}

func unicodeEscape(doc []byte) (uint64, bool) {
	if len(doc) < 5 || doc[0] != 'u' {
		return 0, false
	}
	value, err := strconv.ParseUint(string(doc[1:5]), 16, 16)
	return value, err == nil
}

func numberByte(b byte) bool {
	return b >= '0' && b <= '9' || b == '.' || b == 'e' || b == 'E' || b == '+' || b == '-'
}

func (j JSON) holdsNumber(d *decimalText) bool {
	if j.MaxFractionDigits > 0 && d.scale > j.MaxFractionDigits {
		return false
	}
	n := len(d.significant())
	return n == 0 || j.MaxIntegerDigits == 0 || n-d.scale <= j.MaxIntegerDigits
}
