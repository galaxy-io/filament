package jsonencoder

import (
	"encoding/json"
	"testing"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/conform/conformtest"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestDecimalJSONSpelling(t *testing.T) {
	if !TypeProfile().Types[rowmodel.LogicalDecimal][0].(conform.Decimal).Exponent {
		t.Fatal("JSON must preserve exponent notation")
	}
	for value, want := range map[string]string{
		"1e-100000": "1e-100000", "+01.e2": "1e2", "-.5E-1": "-0.5E-1",
		"+Infinity": "\"+Infinity\"", "-NaN": "\"-NaN\"", "nan": "\"nan\"",
	} {
		if got := appendDecimalText(nil, value); !json.Valid(got) || string(got) != want {
			t.Errorf("%s encoded as %s, want %s", value, got, want)
		}
	}
}

// JSON text spells every type, so the profile checks values and never moves
// a column.
func TestTypeProfileKeepsEveryColumn(t *testing.T) {
	profile := TypeProfile()
	conformtest.Declares(t, profile)
	fields := conformtest.Fields()
	plan, err := conform.Compile(rowmodel.Schema{Resource: "t", Fields: fields}, conform.Profile{}, profile)
	if err != nil {
		t.Fatal(err)
	}
	for i, landed := range plan.Schema().Fields {
		if landed != fields[i] {
			t.Errorf("%s: lands as %+v", fields[i].Name, landed)
		}
	}
}
