package source

import (
	"slices"
	"testing"
)

func TestStreamSelectionContract(t *testing.T) {
	cases := []struct {
		name      string
		resources []string
		defaults  []string
		want      []string
		wantErr   bool
	}{
		{
			name:      "explicit resources",
			resources: []string{"orders"},
			defaults:  []string{"customers"},
			want:      []string{"orders"},
		},
		{
			name:     "default resources",
			defaults: []string{"orders", "customers"},
			want:     []string{"customers", "orders"},
		},
		{
			name:      "stable ordering",
			resources: []string{"z", "a", "m"},
			want:      []string{"a", "m", "z"},
		},
		{
			name:    "no resources",
			wantErr: true,
		},
		{
			name:      "duplicate resources",
			resources: []string{"orders", "orders"},
			wantErr:   true,
		},
		{
			name:      "empty resource",
			resources: []string{""},
			wantErr:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := selectedStreams(tc.resources, tc.defaults)

			if tc.wantErr {
				if err == nil {
					t.Fatal("expected validation error")
				}
				return
			}

			if err != nil {
				t.Fatal(err)
			}

			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestStreamSelectionPreservesInput(t *testing.T) {
	input := []string{"z", "a", "m"}
	original := slices.Clone(input)

	got, err := selectedStreams(input, nil)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(input, original) {
		t.Fatal("selection mutated caller input")
	}

	if !slices.Equal(got, []string{"a", "m", "z"}) {
		t.Fatalf("unexpected result: %v", got)
	}
}

func TestStreamDomainContract(t *testing.T) {
	a := streamDomain("connection-a", "orders")
	b := streamDomain("connection-b", "orders")
	c := streamDomain("connection-a", "customers")

	if a == b {
		t.Fatal("different connections share identity")
	}

	if a == c {
		t.Fatal("different streams share identity")
	}

	if a != streamDomain("connection-a", "orders") {
		t.Fatal("stream identity is not deterministic")
	}
}
