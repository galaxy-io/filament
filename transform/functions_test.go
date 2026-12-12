package transform

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/galaxy-io/filament/rowmodel"
)

func functionNames(specs []FunctionSpec) []string {
	names := make([]string, len(specs))
	for i, spec := range specs {
		names[i] = spec.Name
	}
	return names
}

func TestFunctionsForOrderableTypes(t *testing.T) {
	for _, typ := range []rowmodel.LogicalType{rowmodel.LogicalDecimal, rowmodel.LogicalTime} {
		names := functionNames(FunctionsFor(typ))
		for _, name := range []string{"gt", "gte", "lt", "lte"} {
			if !slices.Contains(names, name) {
				t.Errorf("FunctionsFor(%s) does not contain %q", typ, name)
			}
		}
	}

	for _, name := range []string{"gt", "gte", "lt", "lte"} {
		if slices.Contains(functionNames(FunctionsFor(rowmodel.LogicalString)), name) {
			t.Errorf("FunctionsFor(string) contains %q", name)
		}
	}
}

func TestFunctionsForEveryTypeIncludeEquality(t *testing.T) {
	all := []rowmodel.LogicalType{
		rowmodel.LogicalBool,
		rowmodel.LogicalInt16,
		rowmodel.LogicalInt32,
		rowmodel.LogicalInt64,
		rowmodel.LogicalFloat32,
		rowmodel.LogicalFloat64,
		rowmodel.LogicalDecimal,
		rowmodel.LogicalString,
		rowmodel.LogicalBytes,
		rowmodel.LogicalDate,
		rowmodel.LogicalTime,
		rowmodel.LogicalTimestamp,
		rowmodel.LogicalTimestampTZ,
		rowmodel.LogicalJSON,
		rowmodel.LogicalUUID,
		rowmodel.LogicalArray,
	}
	for _, typ := range all {
		names := functionNames(FunctionsFor(typ))
		for _, name := range []string{"eq", "neq"} {
			if !slices.Contains(names, name) {
				t.Errorf("FunctionsFor(%s) does not contain %q", typ, name)
			}
		}
	}
}

func TestCompileOrderableDecimalAndTimeComparisons(t *testing.T) {
	for _, typ := range []rowmodel.LogicalType{rowmodel.LogicalDecimal, rowmodel.LogicalTime} {
		t.Run(string(typ), func(t *testing.T) {
			definition := &Definition{
				Version: 1,
				Resources: map[string]Resource{
					"items": {Steps: []Step{{Compute: map[string]Expr{
						"ordered": {
							Fn: "gt",
							Args: []Expr{
								{Col: "left"},
								{Col: "right"},
							},
						},
					}}}},
				},
			}
			schema := rowmodel.Schema{
				Resource: "items",
				Fields: []rowmodel.Field{
					{Name: "left", Logical: typ},
					{Name: "right", Logical: typ},
				},
			}

			plan, err := Compile(definition, schema)
			if err != nil {
				t.Fatalf("Compile comparison over %s: %v", typ, err)
			}
			got := plan.Schema().Fields[2].Logical
			if got != rowmodel.LogicalBool {
				t.Fatalf("comparison result type = %s, want bool", got)
			}
		})
	}
}

func TestCompileRejectsStringOrdering(t *testing.T) {
	definition := &Definition{
		Version: 1,
		Resources: map[string]Resource{
			"items": {Steps: []Step{{Compute: map[string]Expr{
				"ordered": {
					Fn: "gt",
					Args: []Expr{
						{Col: "left"},
						{Col: "right"},
					},
				},
			}}}},
		},
	}
	schema := rowmodel.Schema{
		Resource: "items",
		Fields: []rowmodel.Field{
			{Name: "left", Logical: rowmodel.LogicalString},
			{Name: "right", Logical: rowmodel.LogicalString},
		},
	}

	if _, err := Compile(definition, schema); err == nil {
		t.Fatal("Compile string ordering succeeded, want an unsupported-type error")
	}
}

func TestFunctionCatalogCarriesBuilderMetadata(t *testing.T) {
	operators := map[string]string{
		"eq": "=", "neq": "≠", "gt": ">", "gte": "≥", "lt": "<", "lte": "≤",
		"add": "+", "sub": "−", "mul": "×", "div": "÷",
	}
	conditionOperators := map[string]bool{
		"eq": true, "neq": true, "gt": true, "gte": true, "lt": true, "lte": true,
		"regex_match": true, "is_null": true,
	}
	conditionJoins := map[string]string{"and": "and", "or": "or"}
	variadicLabels := map[string]string{
		"concat": "Add part", "coalesce": "Add value",
		"md5": "Add column", "sha1": "Add column", "sha256": "Add column", "sha512": "Add column",
	}
	for _, spec := range Functions() {
		if spec.DisplayName == "" {
			t.Errorf("function %q has no display name", spec.Name)
		}
		// A picker row holds about 16 characters; an operator shows its symbol beside the name.
		if len([]rune(spec.DisplayName)) > 16 && spec.OperatorSymbol == "" {
			t.Errorf("function %q display name %q is longer than 16 characters", spec.Name, spec.DisplayName)
		}
		if want, ok := operators[spec.Name]; ok {
			if spec.OperatorSymbol != want {
				t.Errorf("function %q operator symbol = %q, want %q", spec.Name, spec.OperatorSymbol, want)
			}
		} else if spec.OperatorSymbol != "" {
			t.Errorf("non-operator function %q has operator symbol %q", spec.Name, spec.OperatorSymbol)
		}
		for _, arg := range spec.Args {
			if arg.DisplayName == "" {
				t.Errorf("function %q argument %q has no display name", spec.Name, arg.Name)
			}
		}
		if spec.ConditionOperator && spec.Returns != rowmodel.LogicalBool {
			t.Errorf("condition operator %q returns %s, want bool", spec.Name, spec.Returns)
		}
		if spec.ConditionOperator != conditionOperators[spec.Name] {
			t.Errorf("function %q condition operator = %t, want %t", spec.Name, spec.ConditionOperator, conditionOperators[spec.Name])
		}
		if spec.ConditionJoin != "" && spec.ConditionJoin != "and" && spec.ConditionJoin != "or" {
			t.Errorf("condition join %q has unsupported mode %q", spec.Name, spec.ConditionJoin)
		}
		if spec.ConditionJoin != conditionJoins[spec.Name] {
			t.Errorf("function %q condition join = %q, want %q", spec.Name, spec.ConditionJoin, conditionJoins[spec.Name])
		}
		if spec.VariadicAddLabel != "" && !spec.Args[len(spec.Args)-1].Variadic {
			t.Errorf("non-variadic function %q has variadic add label %q", spec.Name, spec.VariadicAddLabel)
		}
		if spec.VariadicAddLabel != variadicLabels[spec.Name] {
			t.Errorf("function %q variadic add label = %q, want %q", spec.Name, spec.VariadicAddLabel, variadicLabels[spec.Name])
		}
	}
}

func TestCompileRejectsNegativeRegexExtractGroup(t *testing.T) {
	definition := &Definition{
		Version: 1,
		Resources: map[string]Resource{
			"items": {Steps: []Step{{Compute: map[string]Expr{
				"match": {
					Fn: "regex_extract",
					Args: []Expr{
						{Col: "value"},
						{Lit: "(.*)"},
						{Lit: int64(-1)},
					},
				},
			}}}},
		},
	}
	schema := rowmodel.Schema{
		Resource: "items",
		Fields:   []rowmodel.Field{{Name: "value", Logical: rowmodel.LogicalString}},
	}

	if _, err := Compile(definition, schema); err == nil {
		t.Fatal("Compile regex_extract with negative group succeeded, want an error")
	}
}

func TestCompileChecksRegexReplaceGroups(t *testing.T) {
	const (
		date  = `(\d{4})-(\d{2})-(\d{2})`
		named = `(?P<year>\d{4})-(?P<month>\d{2})`
	)
	tests := []struct {
		pattern, with string
		wantErr       string
	}{
		{pattern: date, with: "$3/$2/$1"},
		{pattern: date, with: "${3}_${2}_${1}"},
		{pattern: date, with: "$0 costs $$5"},
		{pattern: date, with: "$ and ${ and ${1 stay text"},
		{pattern: named, with: "$month/$year"},
		{pattern: named, with: "${month}_${year} $1"},
		{pattern: date, with: "$3_$2_$1", wantErr: `regex_replace replacement refers to $3_, a group named "3_" the pattern does not have; write ${3}_ for group 3 followed by "_"`},
		{pattern: date, with: "$1st", wantErr: `write ${1}st for group 1 followed by "st"`},
		{pattern: date, with: "$4", wantErr: "regex_replace pattern has 3 groups, replacement refers to $4"},
		{pattern: date, with: "${4}", wantErr: "regex_replace pattern has 3 groups, replacement refers to ${4}"},
		{pattern: date, with: "$4_", wantErr: `regex_replace replacement refers to $4_, a group named "4_" the pattern does not have; the pattern has 3 groups`},
		{pattern: date, with: "$01", wantErr: `regex_replace replacement refers to $01, a group named "01" the pattern does not have; write ${1} for group 1`},
		{pattern: named, with: "$day", wantErr: `regex_replace replacement refers to $day, a group named "day" the pattern does not have; write ${1} or ${name} to end a group before a letter, digit or _`},
		{pattern: named, with: "$year_$month", wantErr: `write ${year}_ for group year followed by "_"`},
		{pattern: `(b)(?P<1x>a)`, with: "$1x_suffix", wantErr: `write ${1x}_suffix for group 1x followed by "_suffix"`},
		{pattern: `(?P<4x>a)`, with: "$4x_suffix", wantErr: `write ${4x}_suffix for group 4x followed by "_suffix"`},
		{pattern: `(?P<4>a)`, with: "$4_suffix", wantErr: `a group named "4_suffix" the pattern does not have; the pattern has 1 groups`},
		{pattern: `(?P<1>a)`, with: "$1_suffix", wantErr: `write ${1}_suffix for group 1 followed by "_suffix"`},
	}
	for _, tt := range tests {
		t.Run(tt.with, func(t *testing.T) {
			definition := &Definition{
				Version: 1,
				Resources: map[string]Resource{
					"items": {Steps: []Step{{Compute: map[string]Expr{
						"out": {Fn: "regex_replace", Args: []Expr{{Col: "value"}, {Lit: tt.pattern}, {Lit: tt.with}}},
					}}}},
				},
			}
			schema := rowmodel.Schema{
				Resource: "items",
				Fields:   []rowmodel.Field{{Name: "value", Logical: rowmodel.LogicalString}},
			}

			_, err := Compile(definition, schema)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Compile(%q) = %v, want success", tt.with, err)
				}
				return
			}
			var errs *Errors
			if !errors.As(err, &errs) || len(errs.Issues) != 1 {
				t.Fatalf("Compile(%q) = %v, want one issue", tt.with, err)
			}
			issue := errs.Issues[0]
			if !strings.HasSuffix(issue.Path, ".regex_replace[2]") {
				t.Errorf("issue path = %q, want the with argument", issue.Path)
			}
			if !strings.Contains(issue.Message, tt.wantErr) {
				t.Errorf("issue message = %q, want it to contain %q", issue.Message, tt.wantErr)
			}
		})
	}
}
