// Package edgecorpus is the shared corpus of edge values every connector
// conversion path has to round-trip exactly, or fail loudly on. It exists
// because the same class of bug kept showing up one connector at a time:
// a value at the edge of its type (an infinity date, an integer past 2^53,
// a key containing a separator byte, an epoch in the wrong unit, a decimal
// past its declared scale) was silently turned into a different value
// instead of being converted exactly or rejected.
//
// The corpus is data, not code. Each case records the value, what a correct
// conversion does with it, and where the case came from. A case is either
// live, meaning a test in this repository already enforces it, or pending,
// meaning the expectation is recorded here but the fix that makes it true
// is still in flight; the pending note names the tracking issue or PR, and
// the case goes live when that lands. Connector tests range over the cases
// for their path and assert the live ones; the integration suites under
// tests/integration/connectors can drive the same cases against live
// connectors.
//
// A value that legitimately cannot convert in one connector is not a
// failure of the corpus: it belongs in Exceptions, with the reason, so the
// exception is a reviewed decision in one place instead of a silent
// per-connector surprise.
package edgecorpus

import "github.com/galaxy-io/filament/rowmodel"

// Expectation is what a correct conversion does with a case.
type Expectation int

const (
	// Exact means the value converts, and the result is the same value.
	Exact Expectation = iota
	// Loud means the value cannot be represented exactly, so the conversion
	// must fail with an error. Silently rounding, clamping, folding or
	// substituting a different value is the bug this corpus exists for.
	Loud
)

// Case is one edge value. Pending is empty for a live case; for a pending
// case it names the issue or PR that will make the expectation true, and
// consumer tests skip the case until then.
type Case struct {
	Name    string
	Expect  Expectation
	Pending string
	// From is where the case came from: the issue or PR that filed the
	// bug, so a reader can find the original failure.
	From string
}

// EpochCase is a timestamp as it arrives at a source: a JSON number or a
// quoted string, and the instant it names, in microseconds since the epoch.
type EpochCase struct {
	Case
	Raw    string // the raw JSON token, quotes included for strings
	Micros int64  // the instant Raw names, when Expect is Exact
}

// LiteralCase is a transform literal checked against a column type: the
// literal either widens to the column exactly, or compilation must reject
// it so the predicate is never evaluated against a different value.
type LiteralCase struct {
	Case
	Value     any // int64 or float64
	Target    rowmodel.LogicalType
	Precision int // decimal targets only
	Scale     int // decimal targets only
}

// DecimalCase is a decimal literal as text against a declared precision
// and scale, as a fixed-decimal source field parses it.
type DecimalCase struct {
	Case
	Text      string
	Precision int
	Scale     int
}

// KeyCase is one primary key as its column text forms, in key order. Two
// different keys in the same Keys list must never fold to one rendered
// key: a fold collision drops a row or swallows a delete.
type KeyCase struct {
	Case
	Parts []string
}

// Epochs are the timestamp cases. The seconds and milliseconds spellings
// of one instant must land on the same microsecond value, and an instant
// before the epoch must keep its sign.
var Epochs = []EpochCase{
	{Case: Case{Name: "epoch seconds", Expect: Exact}, Raw: "1700000000", Micros: 1700000000000000},
	{Case: Case{Name: "epoch milliseconds", Expect: Exact}, Raw: "1700000000000", Micros: 1700000000000000},
	{Case: Case{Name: "epoch fractional seconds", Expect: Exact}, Raw: "1700000000.5", Micros: 1700000000500000},
	{Case: Case{Name: "iso spelling of the same instant", Expect: Exact}, Raw: `"2023-11-14T22:13:20Z"`, Micros: 1700000000000000},
	{Case: Case{Name: "one second before the epoch", Expect: Exact}, Raw: "-1", Micros: -1000000},
	{Case: Case{Name: "not a timestamp", Expect: Loud}, Raw: `"not-a-timestamp"`},
	{
		// 946684800000 is 2000-01-01 in milliseconds. A magnitude guess
		// reads it as seconds, which is the year 31969.
		Case: Case{Name: "millisecond epoch before 2001", Expect: Exact, Pending: "#756", From: "#735"},
		Raw:  "946684800000", Micros: 946684800000000,
	},
	{
		// A microsecond epoch is past the millisecond threshold, so a
		// seconds/milliseconds guess reads it 1000x too large.
		Case: Case{Name: "microsecond epoch", Expect: Exact, Pending: "#756", From: "#735"},
		Raw:  "1700000000000000", Micros: 1700000000000000,
	},
}

// Literals are the transform literal cases: integer literals at the exact
// edge of the integer and decimal types they are checked against.
var Literals = []LiteralCase{
	{Case: Case{Name: "int16 max", Expect: Exact}, Value: int64(32767), Target: rowmodel.LogicalInt16},
	{Case: Case{Name: "int16 max plus one", Expect: Loud}, Value: int64(32768), Target: rowmodel.LogicalInt16},
	{Case: Case{Name: "int16 min", Expect: Exact}, Value: int64(-32768), Target: rowmodel.LogicalInt16},
	{Case: Case{Name: "int16 min minus one", Expect: Loud}, Value: int64(-32769), Target: rowmodel.LogicalInt16},
	{Case: Case{Name: "int32 max", Expect: Exact}, Value: int64(2147483647), Target: rowmodel.LogicalInt32},
	{Case: Case{Name: "int32 max plus one", Expect: Loud}, Value: int64(2147483648), Target: rowmodel.LogicalInt32},
	{Case: Case{Name: "int32 min", Expect: Exact}, Value: int64(-2147483648), Target: rowmodel.LogicalInt32},
	{Case: Case{Name: "int32 min minus one", Expect: Loud}, Value: int64(-2147483649), Target: rowmodel.LogicalInt32},
	{Case: Case{Name: "decimal fits exactly", Expect: Exact}, Value: float64(123.45), Target: rowmodel.LogicalDecimal, Precision: 5, Scale: 2},
	{Case: Case{Name: "decimal past precision", Expect: Loud}, Value: float64(1234.56), Target: rowmodel.LogicalDecimal, Precision: 5, Scale: 2},
	{Case: Case{Name: "decimal past scale", Expect: Loud}, Value: float64(1.005), Target: rowmodel.LogicalDecimal, Precision: 5, Scale: 2},
	{Case: Case{Name: "integer decimal at precision", Expect: Exact}, Value: int64(99999), Target: rowmodel.LogicalDecimal, Precision: 5, Scale: 0},
	{Case: Case{Name: "integer decimal past precision", Expect: Loud}, Value: int64(100000), Target: rowmodel.LogicalDecimal, Precision: 5, Scale: 0},
	{
		// 2^53 is the last integer a float64 names exactly; 2^53+1
		// rounds to it, so an equality on 2^53+1 silently matches the
		// 2^53 row.
		Case:  Case{Name: "2^53 into float64", Expect: Exact, Pending: "#844", From: "#840"},
		Value: int64(1 << 53), Target: rowmodel.LogicalFloat64,
	},
	{
		Case:  Case{Name: "2^53 plus one into float64", Expect: Loud, Pending: "#844", From: "#840"},
		Value: int64(1<<53 + 1), Target: rowmodel.LogicalFloat64,
	},
	{
		Case:  Case{Name: "2^24 plus one into float32", Expect: Loud, Pending: "#844", From: "#840"},
		Value: int64(1<<24 + 1), Target: rowmodel.LogicalFloat32,
	},
	{
		// 1e40 overflows float32 to +Inf, so an equality on it
		// silently matches the +Inf row.
		Case:  Case{Name: "float literal past float32", Expect: Loud, Pending: "#844", From: "#841"},
		Value: float64(1e40), Target: rowmodel.LogicalFloat32,
	},
}

// Decimals are the fixed-decimal text cases: a decimal that does not fit
// its declared precision and scale must be rejected, never rounded into
// the column.
var Decimals = []DecimalCase{
	{Case: Case{Name: "fits declared precision and scale", Expect: Exact}, Text: "123.45", Precision: 5, Scale: 2},
	{Case: Case{Name: "past declared precision", Expect: Loud}, Text: "12345.6", Precision: 5, Scale: 2},
	{Case: Case{Name: "past declared scale", Expect: Loud}, Text: "1.005", Precision: 5, Scale: 2},
	{Case: Case{Name: "zero", Expect: Exact}, Text: "0", Precision: 5, Scale: 2},
	{Case: Case{Name: "negative at the edge", Expect: Exact}, Text: "-999.99", Precision: 5, Scale: 2},
}

// Keys are the composite-key cases. The first two entries are the pair
// from #817: joined with a bare separator byte they render as the same
// key, so the second row was silently dropped.
var Keys = []KeyCase{
	{Case: Case{Name: "separator inside the first column", Pending: "#833", From: "#817"}, Parts: []string{"a\x1f", "b"}},
	{Case: Case{Name: "separator leading the second column", Pending: "#833", From: "#817"}, Parts: []string{"a", "\x1fb"}},
	{Case: Case{Name: "empty first column", Pending: "#833", From: "#817"}, Parts: []string{"", "b"}},
	{Case: Case{Name: "empty second column", Pending: "#833", From: "#817"}, Parts: []string{"a", ""}},
	{Case: Case{Name: "single column", Pending: "#833", From: "#817"}, Parts: []string{"a\x1fb"}},
}

// Exception records a value a named connector legitimately cannot
// convert, and why. Exceptions are the reviewed alternative to a silent
// per-connector surprise: the value stays in the corpus, the exception
// list says who cannot take it and why.
type Exception struct {
	Connector string
	Case      string // the corpus case name
	Reason    string
}

// Exceptions is empty today: no connector has a reviewed exception yet.
var Exceptions = []Exception{}
