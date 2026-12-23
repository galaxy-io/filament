package embedding_test

import (
	"strings"
	"testing"

	"github.com/galaxy-io/filament/connectors/internal/embedding"
)

func TestConfigValidate(t *testing.T) {
	valid := []embedding.Config{
		{PrimaryKey: "id"},
		{PrimaryKey: "id", VectorField: "embedding"},
		{PrimaryKey: "id", TextFields: []string{"title", "body"}},
		{PrimaryKey: "id", VectorField: "embedding", TextFields: []string{"id", "title"}},
	}
	for _, cfg := range valid {
		if err := cfg.Validate(); err != nil {
			t.Errorf("Validate(%+v) = %v, want nil", cfg, err)
		}
	}

	invalid := []struct {
		name string
		cfg  embedding.Config
		want string
	}{
		{"missing primary key", embedding.Config{PrimaryKey: " "}, "primary key is required"},
		{"vector field is primary key", embedding.Config{PrimaryKey: "id", VectorField: "id"}, "cannot be the primary key"},
		{"blank text field", embedding.Config{PrimaryKey: "id", TextFields: []string{"title", ""}}, "cannot be blank"},
		{
			"text field is vector field",
			embedding.Config{PrimaryKey: "id", VectorField: "embedding", TextFields: []string{"title", "embedding"}},
			`text field "embedding" cannot be the vector field`,
		},
		{
			"duplicate text field",
			embedding.Config{PrimaryKey: "id", TextFields: []string{"title", "body", "title"}},
			`text field "title" is listed more than once`,
		},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tc.want)
			}
		})
	}
}
