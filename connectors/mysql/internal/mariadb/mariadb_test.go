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
}
