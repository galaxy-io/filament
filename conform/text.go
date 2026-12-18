package conform

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// KindText bounds the length and content of a type that travels as text.
const KindText Kind = "text"

// Rule identities of the text rule.
const (
	// RuleTextLength: more bytes than the destination holds. A string is cut
	// at the last whole character that fits. Any other text type, such as
	// JSON, has no meaningful prefix and lands as null.
	RuleTextLength = "text.length"
	RuleTextSpaces = "text.trailing_spaces"
	// RuleTextNUL: the NUL characters were removed.
	RuleTextNUL = "text.nul"
	// RuleTextEncoding reports UTF-8 repairs and values nulled because
	// a destination character set cannot represent them.
	RuleTextEncoding = "text.encoding"
)

// Charset measures a string in a destination encoding. Prefix returns the
// UTF-8 offset of the longest encodable prefix within maxBytes (zero means
// unlimited), or -1 for an unrepresentable character. It must be safe for
// concurrent calls.
type Charset interface {
	Prefix(v string, maxBytes int) int
}

// Text bounds a type that travels as text: a string, or JSON, a UUID or an
// array in its text form. The zero Text holds valid UTF-8 of any length with
// no NUL character.
type Text struct {
	TrimSpaces bool // A fixed CHAR strips trailing spaces on read.
	// Charset measures a destination code page. Nil means UTF-8.
	// A character outside the code page nulls the value.
	Charset Charset
	// MaxBytes limits the encoded size. Zero is unbounded.
	MaxBytes     int
	MaxUTF16     int // Maximum UTF-16 code units, zero when unbounded.
	DefaultChars int // Character limit when the destination does not declare one.
	MaxChars     int // Unicode code points, zero for no limit.
	// NUL reports that the type holds the character U+0000.
	NUL bool
	// InvalidUTF8 reports that the type holds bytes that are not UTF-8.
	InvalidUTF8 bool
}

// Kind implements Constraint.
func (Text) Kind() Kind { return KindText }

// ForColumn adds the character limit without dropping the byte limit.
func (t Text) ForColumn(f rowmodel.Field) Constraint {
	if f.Logical == rowmodel.LogicalString && f.Length > 0 && (t.MaxChars == 0 || f.Length < t.MaxChars) {
		t.MaxChars = f.Length
	}
	return t
}

type textRule struct{}

func (textRule) Kind() Kind { return KindText }

func (textRule) Plan(f rowmodel.Field, from, to Constraint) (Step, error) {
	if arrowbatch.Type(f).ID() != arrow.STRING {
		return nil, fmt.Errorf("a text constraint cannot bound %q", f.Logical)
	}
	src, err := constraintAs[Text](from)
	if err != nil {
		return nil, err
	}
	dst, err := constraintAs[Text](to)
	if err != nil {
		return nil, err
	}
	if src == nil {
		src = &Text{NUL: true, InvalidUTF8: true}
	}
	step := textStep{
		field:    f,
		trim:     dst.TrimSpaces,
		cut:      f.Logical == rowmodel.LogicalString,
		nul:      src.NUL && !dst.NUL,
		encoding: src.InvalidUTF8 && !dst.InvalidUTF8,
	}
	if dst.Charset != nil {
		step.charset = dst.Charset
		step.max = dst.MaxBytes
	} else if dst.MaxBytes > 0 && (src.Charset != nil || step.encoding || src.MaxBytes == 0 || src.MaxBytes > dst.MaxBytes) {
		step.max = dst.MaxBytes
	}
	chars := dst.MaxChars
	if chars == 0 {
		chars = dst.DefaultChars
	}
	if chars > 0 && (src.MaxChars == 0 || src.MaxChars > chars) {
		step.chars = chars
	}
	step.units = dst.MaxUTF16
	if step.charset == nil && step.max == 0 && step.chars == 0 && step.units == 0 && !step.trim && !step.nul && !step.encoding {
		return nil, nil
	}
	return step, nil
}

// textStep fits text to the destination's length and content.
type textStep struct {
	field rowmodel.Field
	// max is the byte limit to enforce, or zero for none.
	max, chars, units int
	charset           Charset
	// cut reports that a value over the limit is cut rather than nulled.
	cut                 bool
	nul, encoding, trim bool
}

func (s textStep) Field() rowmodel.Field { return s.field }

func (s textStep) firstAltered(c *array.String) int {
	for i := range c.Len() {
		if c.IsValid(i) && s.alters(c.Value(i)) {
			return i
		}
	}
	return -1
}

func (s textStep) Apply(mem memory.Allocator, col arrow.Array) (arrow.Array, []Alteration, error) {
	c, ok := col.(*array.String)
	if !ok {
		return nil, nil, fmt.Errorf("a %q column is stored as %s", s.field.Logical, col.DataType())
	}
	n := c.Len()
	first := s.firstAltered(c)
	if first < 0 {
		col.Retain()
		return col, nil, nil
	}

	b := array.NewStringBuilder(mem)
	defer b.Release()
	b.Reserve(n)
	encoding := Alteration{Rule: RuleTextEncoding, Action: ActionReplace}
	unencodable := Alteration{Rule: RuleTextEncoding, Action: ActionNull}
	nul := Alteration{Rule: RuleTextNUL, Action: ActionStrip}
	length := Alteration{Rule: RuleTextLength, Action: ActionTruncate}
	if !s.cut {
		length.Action = ActionNull
	}
	spaces := Alteration{Rule: RuleTextSpaces, Action: ActionStrip}
	for i := range n {
		if c.IsNull(i) {
			b.AppendNull()
			continue
		}
		v := c.Value(i)
		if i < first || !s.alters(v) {
			b.Append(v)
			continue
		}
		changed := false
		record := func(a *Alteration) {
			a.Values++
			if changed {
				a.Repeated++
			}
			changed = true
		}
		if s.encoding && !utf8.ValidString(v) {
			v = strings.ToValidUTF8(v, "�")
			record(&encoding)
		}
		if s.nul && strings.IndexByte(v, 0) >= 0 {
			v = strings.ReplaceAll(v, "\x00", "")
			record(&nul)
		}
		limit := s.limit(v)
		if limit < 0 {
			record(&unencodable)
			b.AppendNull()
			continue
		}
		if limit < len(v) {
			record(&length)
			if !s.cut {
				b.AppendNull()
				continue
			}
			v = prefix(v, limit)
		}
		if s.trim && strings.HasSuffix(v, " ") {
			v = strings.TrimRight(v, " ")
			record(&spaces)
		}
		b.Append(v)
	}
	var out []Alteration
	for _, a := range [...]Alteration{encoding, nul, unencodable, length, spaces} {
		if a.Values > 0 {
			out = append(out, a)
		}
	}
	return b.NewArray(), out, nil
}

// alters reports whether the step would change v.
func (s textStep) alters(v string) bool {
	switch {
	case s.trim && strings.HasSuffix(v, " "):
		return true
	case s.limit(v) < len(v):
		return true
	case s.nul && strings.IndexByte(v, 0) >= 0:
		return true
	case s.encoding && !utf8.ValidString(v):
		return true
	}
	return false
}

// prefix is the longest prefix of v within limit bytes that ends on a whole
// character.
func prefix(v string, limit int) string {
	for limit > 0 && !utf8.RuneStart(v[limit]) {
		limit--
	}
	return v[:limit]
}

func (s textStep) limit(v string) int {
	limit := len(v)
	if s.max > 0 && s.charset == nil {
		limit = min(limit, s.max)
	}
	if s.units > 0 && limit > s.units {
		left := s.units
		for i, r := range v {
			if i >= limit {
				break
			}
			left--
			if r > 0xffff {
				left--
			}
			if left < 0 {
				limit = i
				break
			}
		}
	}
	if s.chars > 0 && limit > s.chars {
		left := s.chars
		for i := range v {
			if i >= limit {
				break
			}
			if left == 0 {
				limit = i
				break
			}
			left--
		}
	}
	if s.charset != nil {
		return min(limit, s.charset.Prefix(v, s.max))
	}
	return limit
}
