package conform

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/internal/arrowtext"
	"github.com/galaxy-io/filament/rowmodel"
)

// KindDecimal bounds the precision, scale and special values of a decimal type.
const KindDecimal Kind = "decimal"

// maxFixedPrecision is the widest decimal that travels as decimal128. A
// wider one, or one with no declared precision, travels as its text.
const maxFixedPrecision = 38

// Rule identities of the decimal rule.
const (
	// RuleDecimalScale: fraction digits past the destination's scale were
	// rounded away, half away from zero.
	RuleDecimalScale = "decimal.scale"
	// RuleDecimalOverflow: more whole digits than the destination holds. No
	// rounding fits such a value, so it lands as null.
	RuleDecimalOverflow = "decimal.overflow"
	RuleDecimalNaN      = "decimal.nan"
	RuleDecimalInfinity = "decimal.infinity"
	// RuleDecimalInvalid: the text of a decimal is not a number.
	RuleDecimalInvalid = "decimal.invalid"
)

// Decimal bounds a decimal type.
type Decimal struct {
	// MaxPrecision and MaxScale are the widest declared decimal the type
	// holds. A zero MaxPrecision leaves a declared decimal unbounded.
	// With a positive MaxPrecision, MaxScale bounds the absolute scale,
	// so a zero MaxScale permits only scale zero.
	MaxPrecision               int
	MaxScale                   int
	KeepNative                 bool   // Carry the live type name when it selects a distinct storage family.
	Int64At19                  bool   // A 19-digit coefficient must also fit signed 64-bit storage.
	TextStorage                bool   // Encode fitted numbers as text, including supported special values.
	Int256At77                 bool   // A 77-digit coefficient must also fit signed 256-bit storage.
	FixedNative                string // Optional live decimal storage family.
	FixedPrecision, FixedScale int    // Exact destination shape when FixedPrecision is positive.
	// Unbounded reports that the type holds a decimal with no declared
	// precision. Otherwise such a column lands as
	// decimal(DefaultPrecision, DefaultScale).
	Unbounded        bool
	DefaultPrecision int
	DefaultScale     int
	// NaN and Infinity report the special values the type holds. A decimal
	// of 38 digits or fewer travels in storage that holds neither, whatever
	// these say.
	NaN      bool
	Infinity bool
	// InfinityUnboundedOnly limits infinity support to decimals without a declared precision.
	InfinityUnboundedOnly bool
	// Text reports that a decimal which travels as text, one with no
	// declared precision or with more than 38 digits, is kept as that text.
	// It then holds every spelling: any length, the special values, exponent
	// forms and text that is not a number. MaxPrecision and MaxScale bound
	// only the decimals of 38 digits or fewer. A source declares it when it
	// may emit a spelling other than plain digits and the canonical special
	// values NaN, Infinity and -Infinity.
	Text bool
	// Exponent allows a numeric destination to parse exponent notation
	// directly when the value fits without rounding.
	Exponent bool
	// AnyScale reports that the type holds a negative scale and a scale
	// above its precision. Otherwise such a decimal lands at the equivalent
	// size with a scale from zero to its precision, which loses nothing.
	AnyScale      bool
	ExtendedScale bool // Live database columns may round to negative scales or scales above precision.
}

func (d Decimal) holdsInfinity(precision int) bool {
	return d.Infinity && (!d.InfinityUnboundedOnly || precision <= 0)
}

// Kind implements Constraint.
func (Decimal) Kind() Kind { return KindDecimal }

// ForColumn fits directly to the live size to avoid rounding twice.
func (d Decimal) ForColumn(f rowmodel.Field) Constraint {
	if f.Logical != rowmodel.LogicalDecimal {
		return d
	}
	d.FixedPrecision, d.FixedScale = f.Precision, f.Scale
	if f.Precision > 0 {
		d.Infinity = false
		d.Text = false
		if d.KeepNative {
			d.FixedNative = f.Native
		}
	}
	return d
}

type decimalRule struct{}

func (decimalRule) Kind() Kind { return KindDecimal }

func (decimalRule) Plan(f rowmodel.Field, from, to Constraint) (Step, error) {
	if f.Logical != rowmodel.LogicalDecimal {
		return nil, fmt.Errorf("a decimal constraint cannot bound %q", f.Logical)
	}
	src, err := constraintAs[Decimal](from)
	if err != nil {
		return nil, err
	}
	dst, err := constraintAs[Decimal](to)
	if err != nil {
		return nil, err
	}
	if src == nil {
		src = &Decimal{NaN: true, Infinity: true, Text: true}
	}

	prec, scale, err := dst.size(f)
	if err != nil {
		return nil, err
	}

	landed := f
	landed.Precision, landed.Scale = prec, scale
	landed.DecimalAsText = dst.requiresText(f, prec, scale)
	resize := prec != max(f.Precision, 0) || scale != f.Scale || landed.DecimalAsText != f.DecimalAsText
	if resize {
		// The native spelling names the size the column no longer has.
		landed.Native = ""
	}
	if dst.FixedNative != "" {
		landed.Native = dst.FixedNative
	}
	step := decimalStep{
		field:       landed,
		inText:      arrowbatch.Type(f).ID() == arrow.STRING,
		outText:     arrowbatch.Type(landed).ID() == arrow.STRING,
		prec:        prec,
		scale:       scale,
		from:        f.Scale,
		resize:      resize,
		exponent:    dst.Exponent,
		int64Limit:  dst.Int64At19 && prec == 19,
		int256Limit: dst.Int256At77 && prec == 77,
	}
	step.verbatim = step.outText && dst.Text && !step.int256Limit
	if step.inText && !step.verbatim {
		// Text is the only storage that carries a special value or a
		// spelling that is not plain digits.
		step.nan = !step.outText || ((src.NaN || src.Text) && !dst.NaN)
		step.inf = !step.outText || ((src.holdsInfinity(f.Precision) || src.Text) && !dst.holdsInfinity(prec))
		step.plain = src.Text && !dst.Text
	}
	if !resize && !step.int64Limit && !step.int256Limit && landed.Native == f.Native && !step.nan && !step.inf && !step.plain {
		return nil, nil
	}
	return step, nil
}

// Keep extended fixed and default shapes on the text path. A scale beyond
// Decimal128's multiplier range always requires text, even for inferred sizes.
func (d Decimal) requiresText(source rowmodel.Field, prec, scale int) bool {
	if d.TextStorage || scale > maxFixedPrecision || scale < -maxFixedPrecision {
		return true
	}
	explicit := d.FixedPrecision > 0 || (source.Precision <= 0 && prec > 0)
	return explicit && (scale < 0 || scale > prec)
}

// decimalStep fits a decimal column to the destination's size and special
// values. A decimal of at most 38 digits is stored as decimal128 and any
// other as its text, on both sides of the step.
type decimalStep struct {
	field           rowmodel.Field
	inText, outText bool
	// prec and scale are the landed size. prec is zero when it is unbounded.
	prec, scale int
	// from is the scale of a decimal128 input.
	from        int
	resize      bool
	int64Limit  bool
	int256Limit bool
	nan, inf    bool
	// plain rewrites text to plain digits and nulls text that is not a
	// number. verbatim keeps every text as written, for a destination that
	// stores the text itself.
	plain, verbatim, exponent bool
}

func (s decimalStep) Field() rowmodel.Field { return s.field }

func (s decimalStep) Apply(mem memory.Allocator, col arrow.Array) (arrow.Array, []Alteration, error) {
	return s.applyBatch(mem, col, &batchBudget{})
}

func (s decimalStep) applyBatch(mem memory.Allocator, col arrow.Array, budget *batchBudget) (arrow.Array, []Alteration, error) {
	switch c := col.(type) {
	case *array.Decimal128:
		if s.inText {
			break
		}
		if s.outText {
			return s.fixedToText(mem, c, budget)
		}
		return s.resizeFixed(mem, c)
	case *array.String:
		if !s.inText {
			break
		}
		if s.verbatim {
			col.Retain()
			return col, nil, nil
		}
		if !s.resize && !s.plain && !s.int64Limit && !s.int256Limit {
			return s.specials(mem, c)
		}
		return s.resizeText(mem, c, budget)
	}
	return nil, nil, fmt.Errorf("a decimal(%d,%d) column is stored as %s", s.field.Precision, s.field.Scale, col.DataType())
}

// decimalCount tallies what one Apply altered.
type decimalCount struct {
	rounded, overflow, nan, inf, invalid, roundedOverflow int
}

func (c *decimalCount) record(rounded, overflow bool) {
	if rounded {
		c.rounded++
	}
	if overflow {
		c.overflow++
	}
	if rounded && overflow {
		c.roundedOverflow++
	}
}

func (c decimalCount) alterations() []Alteration {
	var out []Alteration
	if c.rounded > 0 {
		out = append(out, Alteration{Rule: RuleDecimalScale, Action: ActionRound, Values: int64(c.rounded), Repeated: int64(c.roundedOverflow)})
	}
	out = append(out, nulled(RuleDecimalOverflow, c.overflow)...)
	out = append(out, nulled(RuleDecimalNaN, c.nan)...)
	out = append(out, nulled(RuleDecimalInfinity, c.inf)...)
	return append(out, nulled(RuleDecimalInvalid, c.invalid)...)
}

// resizeFixed narrows decimal128 values to the landed precision and scale.
func (s decimalStep) resizeFixed(mem memory.Allocator, col *array.Decimal128) (arrow.Array, []Alteration, error) {
	b := array.NewDecimal128Builder(mem, &arrow.Decimal128Type{Precision: int32(s.prec), Scale: int32(s.scale)}) //nolint:gosec // both are at most 38
	defer b.Release()
	n := col.Len()
	b.Reserve(n)
	var count decimalCount
	// Arrow permits int32 source scales. Beyond 38 places every nonzero
	// coefficient either rounds to zero or overflows the landed precision.
	delta := int64(s.from) - int64(s.scale)
	drop := int32(min(max(delta, -maxFixedPrecision), maxFixedPrecision+1))
	prec := int32(s.prec) //nolint:gosec // at most 38
	for i := range n {
		if col.IsNull(i) {
			b.AppendNull()
			continue
		}
		v := col.Value(i)
		if drop < 0 {
			// Increasing the scale spells out zeros it previously implied.
			if v != (decimal128.Num{}) && (-drop >= prec || !v.FitsInPrecision(prec+drop)) {
				count.overflow++
				b.AppendNull()
				continue
			}
			if v != (decimal128.Num{}) {
				v = v.IncreaseScaleBy(-drop)
			}
		}
		rounded := false
		if drop > maxFixedPrecision {
			if v != (decimal128.Num{}) {
				count.rounded++
			}
			b.Append(decimal128.Num{})
			continue
		}
		if drop > 0 {
			r := v.ReduceScaleBy(drop, true)
			if r.IncreaseScaleBy(drop) != v {
				count.rounded++
				rounded = true
			}
			v = r
		}
		if !v.FitsInPrecision(prec) || (s.int64Limit && !v.BigInt().IsInt64()) {
			if rounded {
				count.roundedOverflow++
			}
			count.overflow++
			b.AppendNull()
			continue
		}
		b.Append(v)
	}
	return b.NewArray(), count.alterations(), nil
}

// fixedToText renders decimal128 values as text, for a size past 38 digits
// or for an existing destination column wider than decimal128.
func (s decimalStep) fixedToText(mem memory.Allocator, col *array.Decimal128, budget *batchBudget) (arrow.Array, []Alteration, error) {
	b := array.NewStringBuilder(mem)
	defer b.Release()
	n := col.Len()
	b.Reserve(n)
	var count decimalCount
	var d decimalText
	var text []byte
	for i := range n {
		if col.IsNull(i) {
			b.AppendNull()
			continue
		}
		text = arrowtext.AppendDecimal(text[:0], col.Value(i), s.from)
		if err := d.parse(string(text)); err != nil {
			return nil, nil, err
		}
		_, rounded, overflow := s.fitDecimal(&d)
		count.record(rounded, overflow)
		if overflow {
			b.AppendNull()
			continue
		}
		if err := budget.reserveDecimal(&d, len(text)); err != nil {
			return nil, nil, err
		}
		text = d.appendText(text[:0])
		b.BinaryBuilder.Append(text)
	}
	return b.NewArray(), count.alterations(), nil
}

// Check the signed coefficient after rounding, independent of Arrow storage.
func (s decimalStep) fitDecimal(d *decimalText) (coefficient decimal128.Num, rounded, overflow bool) {
	if s.prec <= 0 {
		return coefficient, false, false
	}
	rounded, overflow = d.fit(s.prec, s.scale)
	if !overflow && s.int256Limit {
		overflow = !d.fitsInt256(s.scale)
	}
	if !overflow && (!s.outText || s.int64Limit) {
		coefficient = d.num(s.scale)
		overflow = s.int64Limit && !coefficient.BigInt().IsInt64()
	}
	return coefficient, rounded, overflow
}

// specials nulls the special values of a text decimal that keeps its size.
func (s decimalStep) specials(mem memory.Allocator, col *array.String) (arrow.Array, []Alteration, error) {
	var count decimalCount
	var rows []int
	for i := range col.Len() {
		if col.IsNull(i) {
			continue
		}
		switch special(col.Value(i)) {
		case RuleDecimalNaN:
			if s.nan {
				count.nan++
				rows = append(rows, i)
			}
		case RuleDecimalInfinity:
			if s.inf {
				count.inf++
				rows = append(rows, i)
			}
		}
	}
	return withNulls(mem, col, rows), count.alterations(), nil
}

// resizeText fits text decimals to the landed size, as decimal128 when that
// holds it and as text otherwise.
func (s decimalStep) resizeText(mem memory.Allocator, col *array.String, budget *batchBudget) (arrow.Array, []Alteration, error) {
	var (
		fixed *array.Decimal128Builder
		text  *array.StringBuilder
		out   array.Builder
	)
	if s.outText {
		text = array.NewStringBuilder(mem)
		out = text
	} else {
		fixed = array.NewDecimal128Builder(mem, &arrow.Decimal128Type{Precision: int32(s.prec), Scale: int32(s.scale)}) //nolint:gosec // both are at most 38
		out = fixed
	}
	defer out.Release()
	n := col.Len()
	out.Reserve(n)

	var count decimalCount
	var d decimalText
	var rendered []byte
	for i := range n {
		if col.IsNull(i) {
			out.AppendNull()
			continue
		}
		value := col.Value(i)
		switch special(value) {
		case RuleDecimalNaN:
			if !s.nan {
				text.Append("NaN")
				continue
			}
			count.nan++
			out.AppendNull()
			continue
		case RuleDecimalInfinity:
			if !s.inf {
				if value[0] == '-' {
					text.Append("-Infinity")
				} else {
					text.Append("Infinity")
				}
				continue
			}
			count.inf++
			out.AppendNull()
			continue
		}
		if err := d.parse(value); err != nil {
			count.invalid++
			out.AppendNull()
			continue
		}
		coefficient, rounded, overflow := s.fitDecimal(&d)
		count.record(rounded, overflow)
		if overflow {
			out.AppendNull()
			continue
		}
		switch {
		case fixed != nil:
			fixed.Append(coefficient)
		case rounded || (s.plain && (!s.exponent || !strings.ContainsAny(value, "eE"))):
			if err := budget.reserveDecimal(&d, len(value)); err != nil {
				return nil, nil, err
			}
			rendered = d.appendText(rendered[:0])
			text.BinaryBuilder.Append(rendered)
		default:
			text.Append(value)
		}
	}
	return out.NewArray(), count.alterations(), nil
}

// special classifies the text of a decimal special value, returning its rule
// identity, or "" for a number.
func special(s string) string {
	if s == "" {
		return ""
	}
	if s[0] == '+' || s[0] == '-' {
		s = s[1:]
	}
	if len(s) < 3 || len(s) > 8 {
		return ""
	}
	switch {
	case strings.EqualFold(s, "nan"):
		return RuleDecimalNaN
	case strings.EqualFold(s, "inf"), strings.EqualFold(s, "infinity"):
		return RuleDecimalInfinity
	}
	return ""
}

// Bound additional plain-text bytes across all columns of one batch. Digits
// already present in the input do not consume the expansion allowance.
const maxDecimalExpansion = 16 << 20

func (b *batchBudget) reserveDecimal(d *decimalText, input int) error {
	n := len(d.significant())
	// Limit generated zeros only after rounding and overflow checks.
	const maxPadding = 100_000
	if d.scale-n > maxPadding || (n > 0 && d.scale < -maxPadding) {
		return fmt.Errorf("plain decimal requires more than %d padding digits", maxPadding)
	}
	size := max(1, n-d.scale)
	if d.scale > 0 {
		size += 1 + d.scale
	} else if n == 0 {
		size = 1
	}
	if d.neg {
		size++
	}
	growth := max(0, size-input)
	if growth > maxDecimalExpansion-b.decimalExpansion {
		return fmt.Errorf("decimal expansion exceeds %d bytes per batch", maxDecimalExpansion)
	}
	b.decimalExpansion += growth
	return nil
}

// Saturate exponents beyond any representable column while still checking
// every character. Leave room for the mantissa length and target scale.
func decimalExponent(s string) (int, bool) {
	negative := strings.HasPrefix(s, "-")
	if negative || strings.HasPrefix(s, "+") {
		s = s[1:]
	}
	exp := 0
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		if exp < math.MaxInt/100 {
			exp = exp*10 + int(s[i]-'0')
		}
	}
	if negative {
		exp = -exp
	}
	return exp, s != ""
}

// decimalText is a decimal parsed from text: digits × 10^-scale. Its buffer
// is reused from one value to the next.
type decimalText struct {
	neg    bool
	digits []byte
	scale  int
}

// Only coefficients with exactly 77 digits need comparison after fitting.
// Compare the implicit trailing zeros without expanding exponent notation.
func (d *decimalText) fitsInt256(scale int) bool {
	limit := "57896044618658097711785492504343953926634992332820282019728792003956564819967"
	if d.neg {
		limit = "57896044618658097711785492504343953926634992332820282019728792003956564819968"
	}
	digits := d.significant()
	width := len(digits) + scale - d.scale
	if width != len(limit) || len(digits) == 0 {
		return len(digits) == 0 || width < len(limit)
	}
	return string(digits) <= limit[:len(digits)]
}

// parse reads a sign, digits with an optional fraction, and an optional
// exponent.
func (d *decimalText) parse(s string) error {
	d.neg, d.digits, d.scale = false, d.digits[:0], 0
	i := 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		d.neg = s[i] == '-'
		i++
	}
	point := false
	for ; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			d.digits = append(d.digits, c)
			if point {
				d.scale++
			}
		case c == '.' && !point:
			point = true
		case (c == 'e' || c == 'E') && len(d.digits) > 0:
			exp, ok := decimalExponent(s[i+1:])
			if !ok {
				return fmt.Errorf("invalid decimal exponent")
			}
			d.scale -= exp
			i = len(s)
		default:
			return fmt.Errorf("invalid decimal digit")
		}
	}
	if len(d.digits) == 0 {
		return fmt.Errorf("missing decimal digits")
	}
	return nil
}

// fit rounds d to scale fraction digits, half away from zero, and reports
// whether nonzero digits were lost and whether its whole digits exceed what
// prec leaves for them.
func (d *decimalText) fit(prec, scale int) (rounded, overflow bool) {
	if drop := d.scale - scale; drop > 0 {
		keep := max(len(d.digits)-drop, 0)
		dropped := d.digits[keep:]
		for _, c := range dropped {
			if c != '0' {
				rounded = true
				break
			}
		}
		// With more dropped places than digits, the first dropped place is
		// a zero the text does not spell.
		up := drop <= len(d.digits) && dropped[0] >= '5'
		d.digits = d.digits[:keep]
		if keep == 0 {
			d.digits = append(d.digits, '0')
		}
		if up {
			d.increment()
		}
		d.scale = scale
	}
	digits := len(d.significant())
	overflow = digits != 0 && digits-d.scale > prec-scale
	return rounded, overflow
}

// increment adds one to the digits, carrying into a new leading digit.
func (d *decimalText) increment() {
	for i := len(d.digits) - 1; i >= 0; i-- {
		if d.digits[i] != '9' {
			d.digits[i]++
			return
		}
		d.digits[i] = '0'
	}
	d.digits = append(d.digits, '0')
	copy(d.digits[1:], d.digits)
	d.digits[0] = '1'
}

// significant is the digits without leading zeros.
func (d *decimalText) significant() []byte {
	i := 0
	for i < len(d.digits) && d.digits[i] == '0' {
		i++
	}
	return d.digits[i:]
}

// num is d as a decimal128 at scale. The caller has checked that it fits 38
// digits there.
func (d *decimalText) num(scale int) decimal128.Num {
	digits := d.significant()
	if len(digits) == 0 {
		return decimal128.Num{}
	}
	// 19 digits always fit a uint64, so at most two chunks cover 38.
	const chunk = 19
	var n decimal128.Num
	for len(digits) > 0 {
		size := min(chunk, len(digits))
		v, _ := strconv.ParseUint(string(digits[:size]), 10, 64)
		n = n.Mul(decimal128.GetScaleMultiplier(size)).Add(decimal128.FromU64(v))
		digits = digits[size:]
	}
	if pad := scale - d.scale; pad > 0 {
		n = n.Mul(decimal128.GetScaleMultiplier(pad))
	}
	if d.neg {
		n = n.Negate()
	}
	return n
}

// appendText renders d in plain notation, with every fraction digit it has.
func (d *decimalText) appendText(dst []byte) []byte {
	if d.neg {
		dst = append(dst, '-')
	}
	digits := d.significant()
	if d.scale <= 0 {
		if len(digits) == 0 {
			return append(dst, '0')
		}
		dst = append(dst, digits...)
		for range -d.scale {
			dst = append(dst, '0')
		}
		return dst
	}
	whole := len(digits) - d.scale
	if whole <= 0 {
		dst = append(dst, '0')
	} else {
		dst = append(dst, digits[:whole]...)
		digits = digits[whole:]
	}
	dst = append(dst, '.')
	for range -whole {
		dst = append(dst, '0')
	}
	return append(dst, digits...)
}

// Explicit and default shapes must fit as declared. Only inferred shapes
// may be narrowed to meet destination bounds.
func (d Decimal) checkedSize(prec, scale int) (int, int, error) {
	extended := scale < 0 || scale > prec
	exceeds := d.MaxPrecision > 0 && (prec > d.MaxPrecision || scale > d.MaxScale || scale < -d.MaxScale)
	if (extended && !d.AnyScale && !d.ExtendedScale) || exceeds {
		return 0, 0, fmt.Errorf("unsupported destination decimal(%d,%d)", prec, scale)
	}
	return prec, scale, nil
}

func (d Decimal) size(f rowmodel.Field) (int, int, error) {
	prec, scale := max(f.Precision, 0), f.Scale
	if prec > 0 && !d.AnyScale {
		if scale < 0 {
			prec, scale = prec-scale, 0
		}
		prec = max(prec, scale)
	}
	switch {
	case d.FixedPrecision > 0:
		return d.checkedSize(d.FixedPrecision, d.FixedScale)
	case prec == 0 && (d.Unbounded || d.Text):
	case prec > maxFixedPrecision && d.Text:
	case prec == 0:
		if d.DefaultPrecision <= 0 {
			return 0, 0, fmt.Errorf("the destination holds no unbounded decimal and declares no default precision")
		}
		return d.checkedSize(d.DefaultPrecision, d.DefaultScale)
	case prec > 0 && d.MaxPrecision > 0:
		// Whole digits outrank fraction digits: the scale gives way first.
		whole := prec - scale
		scale = max(-d.MaxScale, min(scale, d.MaxScale, max(0, d.MaxPrecision-whole)))
		prec = max(1, min(d.MaxPrecision, whole+scale))
	}

	return prec, scale, nil
}
