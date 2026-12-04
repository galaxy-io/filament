package transform

import (
	"testing"

	"github.com/galaxy-io/filament/internal/edgecorpus"
)

// TestEdgeCorpusLiterals runs the shared corpus literal cases through
// coercible: a literal that widens to the column type exactly is
// accepted, and one that would change value is refused, so check rejects
// the predicate instead of evaluating it against a different value.
// Pending cases are the ones an open PR makes true; they join this test
// when it lands.
func TestEdgeCorpusLiterals(t *testing.T) {
	for _, c := range edgecorpus.Literals {
		t.Run(c.Name, func(t *testing.T) {
			if c.Pending != "" {
				t.Skipf("pending %s", c.Pending)
			}
			to := valueType{logical: c.Target, precision: c.Precision, scale: c.Scale}
			got := coercible(c.Value, to)
			switch c.Expect {
			case edgecorpus.Exact:
				if !got {
					t.Fatalf("coercible(%v, %s) = false, want true", c.Value, c.Target)
				}
			case edgecorpus.Loud:
				if got {
					t.Fatalf("coercible(%v, %s) = true, want false so check rejects it", c.Value, c.Target)
				}
			}
		})
	}
}
