package sqlserver

import (
	"testing"

	"github.com/galaxy-io/filament/conform/conformtest"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestCodePagePrefix(t *testing.T) {
	for _, tc := range []struct {
		page       int
		value      string
		size, want int
	}{
		{1252, "ééé", 2, 4},
		{1252, "日", 20, -1},
		{1252, "A😀", 1, -1},
		{1252, "A😀", 2, -1},
		{1252, "ABC😀", 1, -1},
		{1252, "é", 0, 2},
		{932, "a日本", 3, 4},
		{932, "日本", 3, 3},
		{936, "中国", 4, 6},
	} {
		page := varcharCharset{codePages[tc.page]}
		if got := page.Prefix(tc.value, tc.size); got != tc.want {
			t.Errorf("%+v: got %d", tc, got)
		}
	}
}

// The profile describes what the sink's columns hold. It must not move any
// column the sink already creates, or existing tables would drift.
func TestTypeProfileKeepsEveryColumnType(t *testing.T) {
	conformtest.Declares(t, typeProfile)
	conformtest.KeepsColumnTypes(t, typeProfile, func(f rowmodel.Field) string {
		return columnType(f, false)
	})
}
