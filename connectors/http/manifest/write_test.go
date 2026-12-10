package manifest

import (
	"fmt"
	"strings"
	"testing"
)

func validWritesManifest(writesBlock string) string {
	return fmt.Sprintf(`version: 1
name: fixture
display_name: Fixture
description: Write fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection: {base_url: https://example.com}
field_sets:
  person:
    email: string
    first_name: string?
resources:
  - name: people
    path: /people
    use_fields: [person]
    primary_key: [email]
    writes:
%s
`, writesBlock)
}

func TestResourceWritesValid(t *testing.T) {
	const writes = `      use_fields: [person]
      primary_key: [email]
      upsert:
        method: PUT
        path: /people/upsert
        query:
          matching_attribute: email
        body:
          encoding: json
          template:
            email: "{{row.email}}"
            first_name: "{{row.first_name}}"`

	m, err := Parse([]byte(validWritesManifest(writes)))
	if err != nil {
		t.Fatalf("expected valid manifest, got: %v", err)
	}
	w := m.Resources[0].Writes
	if w == nil {
		t.Fatal("expected writes to be parsed")
	}
	if _, ok := w.Ops["upsert"]; !ok {
		t.Fatalf("expected an upsert op, got: %#v", w.Ops)
	}
}

func TestResourceWritesRejectsUnknownOp(t *testing.T) {
	const writes = `      use_fields: [person]
      primary_key: [email]
      archive:
        method: POST
        path: /people/archive`

	if _, err := Parse([]byte(validWritesManifest(writes))); err == nil {
		t.Fatal("expected an unknown write operation to be rejected")
	}
}

func TestResourceWritesRejectsGetMethod(t *testing.T) {
	const writes = `      use_fields: [person]
      primary_key: [email]
      upsert:
        method: GET
        path: /people`

	if _, err := Parse([]byte(validWritesManifest(writes))); err == nil {
		t.Fatal("expected a GET write operation to be rejected")
	}
}

func TestResourceWritesRejectsUnknownPrimaryKey(t *testing.T) {
	const writes = `      use_fields: [person]
      primary_key: [does_not_exist]
      upsert:
        method: PUT
        path: /people`

	if _, err := Parse([]byte(validWritesManifest(writes))); err == nil {
		t.Fatal("expected an unknown primary_key field to be rejected")
	}
}

func TestResourceWritesRejectsMissingPrimaryKey(t *testing.T) {
	const writes = `      use_fields: [person]
      upsert:
        method: PUT
        path: /people`

	if _, err := Parse([]byte(validWritesManifest(writes))); err == nil {
		t.Fatal("expected a missing primary_key to be rejected")
	}
}

func TestResourceWritesRejectsUnknownRowReference(t *testing.T) {
	const writes = `      use_fields: [person]
      primary_key: [email]
      upsert:
        method: PUT
        path: /people
        body:
          encoding: json
          template:
            nickname: "{{row.does_not_exist}}"`

	if _, err := Parse([]byte(validWritesManifest(writes))); err == nil {
		t.Fatal("expected an unknown {{row.x}} reference to be rejected")
	}
}

func TestResourceWritesRejectsEmptyWritesBlock(t *testing.T) {
	const writes = `      use_fields: [person]
      primary_key: [email]`

	if _, err := Parse([]byte(validWritesManifest(writes))); err == nil {
		t.Fatal("expected a writes block with no operations to be rejected")
	}
}

func TestResourceWithoutWritesIsUnaffected(t *testing.T) {
	const base = `version: 1
name: fixture
display_name: Fixture
description: Read-only fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection: {base_url: https://example.com}
resources:
  - name: people
    path: /people
    primary_key: [id]
    fields:
      id: string
`
	m, err := Parse([]byte(base))
	if err != nil {
		t.Fatalf("expected valid manifest, got: %v", err)
	}
	if m.Resources[0].Writes != nil {
		t.Fatalf("expected no writes block, got: %#v", m.Resources[0].Writes)
	}
}

func TestResourceWritesRejectsUnknownRowReferenceInPath(t *testing.T) {
	const writes = `      use_fields: [person]
      primary_key: [email]
      update:
        method: PATCH
        path: /people/{{row.emial}}`

	_, err := Parse([]byte(validWritesManifest(writes)))
	if err == nil {
		t.Fatal("expected an unknown {{row.x}} reference in path to be rejected")
	}
	if !strings.Contains(err.Error(), "emial") {
		t.Fatalf("expected the error to name the bad field, got: %v", err)
	}
}

func TestResourceWritesRejectsUnknownRowReferenceInQuery(t *testing.T) {
	const writes = `      use_fields: [person]
      primary_key: [email]
      upsert:
        method: PUT
        path: /people/upsert
        query:
          matching_value: "{{row.emial}}"`

	_, err := Parse([]byte(validWritesManifest(writes)))
	if err == nil {
		t.Fatal("expected an unknown {{row.x}} reference in query to be rejected")
	}
	if !strings.Contains(err.Error(), "emial") {
		t.Fatalf("expected the error to name the bad field, got: %v", err)
	}
}

func TestResourceWritesRejectsUnknownRowReferenceInHeader(t *testing.T) {
	const writes = `      use_fields: [person]
      primary_key: [email]
      upsert:
        method: PUT
        path: /people/upsert
        headers:
          X-Person: "{{row.emial}}"`

	_, err := Parse([]byte(validWritesManifest(writes)))
	if err == nil {
		t.Fatal("expected an unknown {{row.x}} reference in a header to be rejected")
	}
	if !strings.Contains(err.Error(), "emial") {
		t.Fatalf("expected the error to name the bad field, got: %v", err)
	}
}

func TestResourceWritesRejectsUnknownRowReferenceWithFilter(t *testing.T) {
	const writes = `      use_fields: [person]
      primary_key: [email]
      upsert:
        method: PUT
        path: /people/upsert
        body:
          encoding: json
          template:
            nickname: '{{row.missing | default "x"}}'`

	_, err := Parse([]byte(validWritesManifest(writes)))
	if err == nil {
		t.Fatal("expected an unknown field behind a default filter to be rejected")
	}
	if !strings.Contains(err.Error(), "missing") {
		t.Fatalf("expected the error to name the bad field, got: %v", err)
	}
}

func TestResourceWritesFallsBackToResourceFields(t *testing.T) {
	const writes = `      primary_key: [email]
      upsert:
        method: PUT
        path: /people/upsert
        body:
          encoding: json
          template:
            email: "{{row.email}}"`

	if _, err := Parse([]byte(validWritesManifest(writes))); err != nil {
		t.Fatalf("expected writes to fall back to the resource fields, got: %v", err)
	}
}
