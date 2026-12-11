package transform

import (
	"reflect"
	"testing"
)

// Format writes a document Parse reads back into the same definition.
func TestFormatRoundTrips(t *testing.T) {
	doc := `{"version":1,"resources":{"orders":{"steps":[
		{"rename":{"first_name":"given_name"}},
		{"drop":["internal_notes","legacy_id"]},
		{"compute":{"name_clean":{"trim":{"upper":{"col":"name"}}}}},
		{"compute":{"resource":{"replace":[{"col":"resource"},"a","b"]}}},
		{"compute":{"status":"archived","count":14,"ratio":0.5,"whole":2.0,"large":1e21,"active":true},"where":{"and":[{"not":{"is_null":{"col":"deleted_at"}}},{"eq":[{"col":"plan"},"free"]}]}},
		{"alchemy":{"function":"fn_1","version":3}},
		{"alchemy":{"function":"fn_2","version":1,"reshapes":true}}
	]}}}`
	want, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("parse input: %v", err)
	}
	if steps := want.Resources["orders"].Steps; steps[5].Alchemy.Reshapes || !steps[6].Alchemy.Reshapes {
		t.Fatal("reshapes was not read from the step that sets it")
	}
	formatted, err := Format(want)
	if err != nil {
		t.Fatalf("format: %v", err)
	}
	got, err := Parse(formatted)
	if err != nil {
		t.Fatalf("parse formatted: %v\n%s", err, formatted)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip changed the definition\nformatted:\n%s", formatted)
	}
}

// A string that reads like another scalar stays a string.
func TestFormatQuotesAmbiguousStrings(t *testing.T) {
	doc := `{"version":1,"resources":{"r":{"steps":[{"compute":{"a":"14","b":"true","c":"null"}}]}}}`
	want, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("parse input: %v", err)
	}
	formatted, err := Format(want)
	if err != nil {
		t.Fatalf("format: %v", err)
	}
	got, err := Parse(formatted)
	if err != nil {
		t.Fatalf("parse formatted: %v\n%s", err, formatted)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip changed the definition\nformatted:\n%s", formatted)
	}
}
