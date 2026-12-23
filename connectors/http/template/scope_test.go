package template

import "testing"

func TestRowScopeRenders(t *testing.T) {
	scope := Scope{Row: map[string]string{"email": "saloni@example.com"}}

	out, err := Render("{{ row.email }}", scope)
	if err != nil {
		t.Fatalf("expected render to succeed, got: %v", err)
	}
	if out != "saloni@example.com" {
		t.Fatalf("expected rendered email, got: %q", out)
	}
}

func TestRowScopeMissingKeyUsesDefault(t *testing.T) {
	scope := Scope{Row: map[string]string{"email": "saloni@example.com"}}

	out, err := Render(`{{ row.nickname | default "unknown" }}`, scope)
	if err != nil {
		t.Fatalf("expected render to succeed, got: %v", err)
	}
	if out != "unknown" {
		t.Fatalf("expected default value, got: %q", out)
	}
}

func TestRowScopeMissingKeyWithoutDefaultErrors(t *testing.T) {
	scope := Scope{Row: map[string]string{"email": "saloni@example.com"}}

	if _, err := Render("{{ row.nickname }}", scope); err == nil {
		t.Fatal("expected an error for a missing row key with no default")
	}
}

func TestRowScopeNotInGlobalAllowedScopes(t *testing.T) {
	// row is scoped narrowly to write contexts (like job), not every
	// template position — same treatment as the export package's job scope.
	for _, s := range AllowedScopes {
		if s == "row" {
			t.Fatal("row should not be in the global AllowedScopes; it belongs in write-only scope lists")
		}
	}
}

func TestValidateAcceptsRowWhenAllowed(t *testing.T) {
	if err := Validate("{{ row.email }}", []string{"config", "env", "row"}); err != nil {
		t.Fatalf("expected row to validate when explicitly allowed, got: %v", err)
	}
}

func TestValidateRejectsRowWhenNotAllowed(t *testing.T) {
	if err := Validate("{{ row.email }}", AllowedScopes); err == nil {
		t.Fatal("expected row to be rejected outside an explicit write scope list")
	}
}
