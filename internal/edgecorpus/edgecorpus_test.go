package edgecorpus

import "testing"

// TestCorpusIsConsistent keeps the corpus itself honest: case names are
// unique across every family (an exception names a case, so a duplicate
// name would be ambiguous), pending cases name what they are waiting on,
// and every exception names a case that exists.
func TestCorpusIsConsistent(t *testing.T) {
	seen := map[string]string{}
	add := func(family string, c Case) {
		t.Helper()
		if c.Name == "" {
			t.Errorf("%s: a case has no name", family)
			return
		}
		if prev, dup := seen[c.Name]; dup {
			t.Errorf("case name %q appears in both %s and %s", c.Name, prev, family)
		}
		seen[c.Name] = family
		if c.Pending == "" && c.Expect != Exact && c.Expect != Loud {
			t.Errorf("%s case %q: unknown expectation %d", family, c.Name, c.Expect)
		}
	}
	for _, c := range Epochs {
		add("epochs", c.Case)
		if c.Raw == "" {
			t.Errorf("epoch case %q: no raw value", c.Name)
		}
	}
	for _, c := range Literals {
		add("literals", c.Case)
		if c.Target == "" {
			t.Errorf("literal case %q: no target type", c.Name)
		}
	}
	for _, c := range Decimals {
		add("decimals", c.Case)
		if c.Precision <= 0 || c.Scale < 0 || c.Scale > c.Precision {
			t.Errorf("decimal case %q: bad precision/scale %d/%d", c.Name, c.Precision, c.Scale)
		}
	}
	for _, c := range Keys {
		add("keys", c.Case)
		if len(c.Parts) == 0 {
			t.Errorf("key case %q: no parts", c.Name)
		}
	}
	for _, e := range Exceptions {
		if _, ok := seen[e.Case]; !ok {
			t.Errorf("exception for %q (%s) names no corpus case", e.Case, e.Connector)
		}
		if e.Reason == "" {
			t.Errorf("exception for %q (%s) has no reason", e.Case, e.Connector)
		}
	}
}

// TestKeyCasesAreDistinctPairs pins the point of the key family: every
// case in Keys is a different key, so a fold that renders two of them the
// same has collided two different rows.
func TestKeyCasesAreDistinctPairs(t *testing.T) {
	for i, a := range Keys {
		for _, b := range Keys[i+1:] {
			same := len(a.Parts) == len(b.Parts)
			for j := range a.Parts {
				if !same {
					break
				}
				same = a.Parts[j] == b.Parts[j]
			}
			if same {
				t.Errorf("key cases %q and %q are the same key", a.Name, b.Name)
			}
		}
	}
}
