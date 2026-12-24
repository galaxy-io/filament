package schema

import (
	"errors"
	"testing"

	"github.com/galaxy-io/filament/rowmodel"
)

func TestResolveNamed(t *testing.T) {
	for _, tc := range []struct {
		a, b    string
		logical rowmodel.LogicalType
		allow   bool
	}{
		{"numeric(7,2)", "numeric(9,4)", rowmodel.LogicalDecimal, true},
		{"decimal(30,2)", "decimal(50,2) unsigned", rowmodel.LogicalDecimal, false},
		{"decimal(30,2) unsigned", "decimal(50,2) unsigned", rowmodel.LogicalDecimal, true},
		{"decimal(7,2)", "decimal(8,4)", rowmodel.LogicalDecimal, false},
		{"numeric(7,2)", "numeric(9,1)", rowmodel.LogicalDecimal, false},
		{"varchar(30)", "varchar(50)", rowmodel.LogicalString, true},
		{"varchar(30)", "varchar(20)", rowmodel.LogicalString, false},
		{"varchar(30)", "text", rowmodel.LogicalString, false},
	} {
		before := rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{{Name: "v", Logical: tc.logical, Native: tc.a}}}
		after := before.Clone()
		after.Fields[0].Native = tc.b
		for _, policy := range []Policy{Strict, NullableAdd, SafeWiden} {
			_, err := ResolveNamed(before, after, policy)
			if (err == nil) != (tc.allow && policy == SafeWiden) {
				t.Fatalf("%s %s to %s: %v", policy, tc.a, tc.b, err)
			}
		}
		before.PrimaryKey = []string{"v"}
		after.PrimaryKey = []string{"v"}
		if _, err := ResolveNamed(before, after, SafeWiden); !errors.Is(err, ErrBlocked) {
			t.Fatal("key change allowed")
		}
	}
}
