package httpapi

import (
	"encoding/json"
	"math/big"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/decimal128"

	"github.com/galaxy-io/filament/internal/edgecorpus"
	"github.com/galaxy-io/filament/rowmodel"
)

// corpusWriter captures the one value a parser writes.
type corpusWriter struct {
	timestamp int64
	decimal   decimal128.Num
	wrote     bool
}

func (w *corpusWriter) Null()              {}
func (w *corpusWriter) Bool(bool)          {}
func (w *corpusWriter) Int16(int16)        {}
func (w *corpusWriter) Int32(int32)        {}
func (w *corpusWriter) Int64(int64)        {}
func (w *corpusWriter) Float32(float32)    {}
func (w *corpusWriter) Float64(float64)    {}
func (w *corpusWriter) String(string)      {}
func (w *corpusWriter) StringBytes([]byte) {}
func (w *corpusWriter) Bytes([]byte)       {}
func (w *corpusWriter) Date(int32)         {}
func (w *corpusWriter) Time(int64)         {}
func (w *corpusWriter) Decimal(n decimal128.Num) {
	w.decimal = n
	w.wrote = true
}

func (w *corpusWriter) Timestamp(us int64) {
	w.timestamp = us
	w.wrote = true
}
func (w *corpusWriter) EndRow(rowmodel.Meta) error { return nil }
func (w *corpusWriter) Flush() error               { return nil }
func (w *corpusWriter) Drain(rowmodel.Meta) error  { return nil }
func (w *corpusWriter) Close() error               { return nil }

// TestEdgeCorpusEpochs runs the shared corpus epoch cases through
// parseTimestamp: each value lands on its instant exactly, or the parse
// fails loudly. Pending cases are the ones an open PR makes true; they
// join this test when it lands.
func TestEdgeCorpusEpochs(t *testing.T) {
	for _, c := range edgecorpus.Epochs {
		t.Run(c.Name, func(t *testing.T) {
			if c.Pending != "" {
				t.Skipf("pending %s", c.Pending)
			}
			w := &corpusWriter{}
			err := parseTimestamp(w, json.RawMessage(c.Raw))
			switch c.Expect {
			case edgecorpus.Exact:
				if err != nil {
					t.Fatalf("parseTimestamp(%s): %v", c.Raw, err)
				}
				if !w.wrote || w.timestamp != c.Micros {
					t.Fatalf("parseTimestamp(%s) = %d, want %d", c.Raw, w.timestamp, c.Micros)
				}
			case edgecorpus.Loud:
				if err == nil {
					t.Fatalf("parseTimestamp(%s) = %d, want an error", c.Raw, w.timestamp)
				}
			}
		})
	}
}

// TestEdgeCorpusDecimals runs the fixed-decimal corpus cases: a decimal
// that fits its declared precision and scale parses, and one that does
// not fit is rejected instead of rounded into the column.
func TestEdgeCorpusDecimals(t *testing.T) {
	for _, c := range edgecorpus.Decimals {
		t.Run(c.Name, func(t *testing.T) {
			if c.Pending != "" {
				t.Skipf("pending %s", c.Pending)
			}
			w := &corpusWriter{}
			parse := parseFixedDecimal(c.Precision, c.Scale, "")
			err := parse(w, json.RawMessage(quoteJSON(c.Text)))
			switch c.Expect {
			case edgecorpus.Exact:
				if err != nil {
					t.Fatalf("decimal %s into (%d,%d): %v", c.Text, c.Precision, c.Scale, err)
				}
				if !w.wrote {
					t.Fatalf("decimal %s into (%d,%d): nothing written", c.Text, c.Precision, c.Scale)
				}
				if want := expectedDecimal(c.Text, c.Scale, t); w.decimal != want {
					t.Fatalf("decimal %s into (%d,%d) = %v, want %v", c.Text, c.Precision, c.Scale, w.decimal, want)
				}
			case edgecorpus.Loud:
				if err == nil {
					t.Fatalf("decimal %s into (%d,%d) accepted, want an error", c.Text, c.Precision, c.Scale)
				}
			}
		})
	}
}

func quoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// expectedDecimal derives the coefficient of text at the given scale
// independently of the production parser: the text as an exact rational,
// scaled by 10^scale, must be a whole number, and that number is the
// decimal128 coefficient.
func expectedDecimal(text string, scale int, t *testing.T) decimal128.Num {
	t.Helper()
	r, ok := new(big.Rat).SetString(text)
	if !ok {
		t.Fatalf("expectedDecimal: cannot parse %q", text)
	}
	mul := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)
	coeff := new(big.Rat).Mul(r, new(big.Rat).SetInt(mul))
	if !coeff.IsInt() {
		t.Fatalf("expectedDecimal: %q at scale %d is not a whole coefficient", text, scale)
	}
	return decimal128.FromBigInt(coeff.Num())
}
