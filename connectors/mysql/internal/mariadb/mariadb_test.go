package mariadb

import "testing"

// The forms MariaDB prints under its default sql_mode, under ANSI_QUOTES and
// under sql_quote_show_create=OFF.
func TestIsJSONCheck(t *testing.T) {
	for clause, column := range map[string]string{
		"json_valid(`doc`)":  "doc",
		`json_valid("doc")`:  "doc",
		"json_valid(doc)":    "doc",
		"json_valid(`a``b`)": "a`b",
		"json_valid(2fa)":    "2fa",
		"json_valid(1e)":     "1e",
		"json_valid(café)":   "café",
		"json_valid(`1.5`)":  "1.5",
	} {
		if !isJSONCheck(clause, column) {
			t.Errorf("%s of column %q was not recognized", clause, column)
		}
	}
	for _, clause := range []string{
		"json_valid(`other`)",
		"json_valid(`doc`) and `doc` <> ''",
		"json_valid(`doc`) or 1",
		"`doc` <> ''",
	} {
		if isJSONCheck(clause, "doc") {
			t.Errorf("%s passed as the JSON check alone", clause)
		}
	}
	// Bare, these are constants, whatever a column is named.
	for clause, column := range map[string]string{
		"json_valid(1)":     "1",
		"json_valid(1e3)":   "1e3",
		"json_valid(1.5)":   "1.5",
		"json_valid(0x1F)":  "0x1F",
		"json_valid(NULL)":  "NULL",
		"json_valid(TRUE)":  "TRUE",
		"json_valid('[]')":  "'[]'",
		"json_valid(t.doc)": "t.doc",
	} {
		if isJSONCheck(clause, column) {
			t.Errorf("%s passed as the JSON check of column %q", clause, column)
		}
	}
	if !isJSONCheck("json_valid(`1`)", "1") {
		t.Error("the quoted check of a column named 1 was not recognized")
	}
}
