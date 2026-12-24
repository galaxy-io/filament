package manifest

import (
	"fmt"
	"strings"
	"testing"
)

func TestFixedDecimalRoundingDeclaration(t *testing.T) {
	const base = `version: 1
name: rounding
display_name: Rounding
description: Decimal rounding fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection: {base_url: https://example.com}
resources:
  - name: rows
    path: /rows
    fields:
      value: %s
`
	for _, tc := range []struct {
		declaration string
		valid       bool
	}{
		{`{type: decimal, precision: 38, scale: 9, rounding: half_even}`, true},
		{`{type: decimal, precision: 38, scale: 9, rounding: half_up}`, false},
		{`{type: decimal, rounding: half_even}`, false},
		{`{type: string, rounding: half_even}`, false},
	} {
		m, err := Parse([]byte(fmt.Sprintf(base, tc.declaration)))
		if (err == nil) != tc.valid {
			t.Fatalf("declaration=%s, err=%v, valid=%t", tc.declaration, err, tc.valid)
		}
		if tc.valid && m.Resources[0].Fields[0].Rounding != "half_even" {
			t.Fatalf("rounding policy was lost: %#v", m.Resources[0].Fields[0])
		}
	}
}

func TestOAuthClientAuthentication(t *testing.T) {
	const base = `
version: 1
name: oauth-test
display_name: OAuth Test
description: OAuth client authentication fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection:
  base_url: https://example.com
  auth:
    oauth2:
      token_url: https://example.com/token
      client_id: config.client_id
      client_secret: config.client_secret
      grant_type: refresh_token
      refresh_token: config.refresh_token
      %s
resources:
  - name: items
    path: /items
`
	for _, style := range []string{"", "client_secret_post", "client_secret_basic", "guess"} {
		t.Run(style, func(t *testing.T) {
			field := ""
			if style != "" {
				field = "client_auth: " + style
			}
			m, err := Parse([]byte(fmt.Sprintf(base, field)))
			if style == "guess" {
				if err == nil {
					t.Fatal("unsupported client authentication accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if m.Connection.Auth.Params["client_auth"] != style {
				t.Fatal("client authentication method lost during normalization")
			}
		})
	}
}

func TestEmptyResponseValidation(t *testing.T) {
	const base = `
version: 1
name: empty
display_name: Empty
description: Empty response fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection:
  base_url: https://example.com
resources:
  - name: items
    path: /items
    response:
      empty: %s
  - name: other
    path: /other
`
	for _, tc := range []struct {
		rule  string
		valid bool
	}{
		{`{status: 404, body_path: errors, body_equals: [No results]}`, true},
		{`{status: 404}`, false},
		{`{status: 404, status_only: true}`, true},
		{`{status: 403, status_only: true}`, false},
		{`{status: 404, status_only: true, body_path: errors}`, false},
		{`{status: 404, status_only: true, body_equals: [No results]}`, false},
		{`{status: 404, status_only: true, body_path: errors, body_equals: [No results]}`, false},
		{`{body_path: errors, body_equals: [No results]}`, false},
		{`{status: 404, body_path: "", body_equals: [No results]}`, false},
		{`{status: 404, body_path: errors, body_equals: []}`, false},
		{`{status: 404, body_path: errors, body_equals: [""]}`, false},
		{`{status: 404, body_path: errors, body_equals: No results}`, false},
		{`{status: 404, body_path: errors, body_equals: [123]}`, false},
		{`{status: 200, body_path: errors, body_equals: [No results]}`, false},
		{`{status: 500, body_path: errors, body_equals: [No results]}`, false},
		{`{status: 404, body_path: errors, body_equals: [No results], typo: true}`, false},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			m, err := Parse([]byte(strings.Replace(base, "%s", tc.rule, 1)))
			if (err == nil) != tc.valid {
				t.Fatalf("error=%v, valid=%v", err, tc.valid)
			}
			if err == nil && (m.Resources[0].Response.Empty == nil || m.Resources[1].Response.Empty != nil) {
				t.Fatal("empty response rule was lost or inherited by another resource")
			}
		})
	}
	defaults := "defaults:\n  response:\n    empty: {status: 404, body_path: errors, body_equals: [No results]}\n"
	data := strings.Replace(base, "resources:", defaults+"resources:", 1)
	data = strings.Replace(data, "%s", "{status: 404, body_path: errors, body_equals: [No results]}", 1)
	if _, err := Parse([]byte(data)); err == nil || !strings.Contains(err.Error(), "individual resources") {
		t.Fatalf("empty rule in defaults: %v", err)
	}
}

func TestPendingResponsePollingDefaultsCanBeOverridden(t *testing.T) {
	m, err := Parse([]byte(`
version: 1
name: async
display_name: Async
description: Asynchronous response test.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection:
  base_url: https://example.com
defaults:
  response:
    poll_pending: true
resources:
  - name: computed
    path: /computed
  - name: immediate
    path: /immediate
    response:
      poll_pending: false
`))
	if err != nil {
		t.Fatal(err)
	}
	if m.Resources[0].Response.PollPending == nil || !*m.Resources[0].Response.PollPending {
		t.Fatal("pending-response polling default was not inherited")
	}
	if m.Resources[1].Response.PollPending == nil || *m.Resources[1].Response.PollPending {
		t.Fatal("explicit false did not disable inherited polling")
	}
}

func TestParseCatalogMetadata(t *testing.T) {
	m, err := Parse([]byte(`
version: 1
name: example
display_name: Example API
description: Example connector used to verify manifest-owned catalog metadata.
dark_logo_url: https://cdn.example.com/example-dark.svg
light_logo_url: https://cdn.example.com/example-light.svg
api_version: "2024-01-01"
connection:
  base_url: https://example.com
resources:
  - name: records
    path: /records
`))
	if err != nil {
		t.Fatalf("parse manifest metadata: %v", err)
	}
	if m.APIVersion != "2024-01-01" ||
		m.DisplayName != "Example API" ||
		m.Description != "Example connector used to verify manifest-owned catalog metadata." ||
		m.DarkLogoURL != "https://cdn.example.com/example-dark.svg" ||
		m.LightLogoURL != "https://cdn.example.com/example-light.svg" {
		t.Fatalf("catalog metadata = %#v", m)
	}
}

func TestParseConciseSyntaxNormalizesToRuntimeModel(t *testing.T) {
	m, err := Parse([]byte(`
version: 1
name: concise
display_name: Concise
description: Test concise manifest.
dark_logo_url: https://cdn.example.com/concise-dark.svg
light_logo_url: https://cdn.example.com/concise-light.svg
config:
  token:
    type: secret
    required: true
    help: API token
defaults:
  method: GET
  headers:
    Accept: application/json
  query:
    limit: "100"
  response:
    records: $
    pagination:
      link: next
field_sets:
  timestamps:
    created_at: timestamptz
    updated_at: timestamptz?
connection:
  base_url: https://example.com
  auth:
    bearer: config.token
resources:
  - name: parents
    path: /parents
    records: $
    primary_key: [id]
    fields:
      id: int64
      updated_at: timestamptz?
      payload: { path: data, type: json, nullable: true }
    capture:
      id: id
  - name: children
    path: /parents/{parent_id}/children
    params:
      parent_id: parent.id
    for_each: parents
    records: $.data.items
    query:
      limit: "25"
    primary_key: [id]
    use_fields: [timestamps]
    exclude_fields: [created_at]
    fields:
      id: string
discovery:
  mode: static
`))
	if err != nil {
		t.Fatalf("parse concise manifest: %v", err)
	}
	if field := m.Config["token"]; field.Type != "secret" || !field.Required || field.Help != "API token" {
		t.Fatalf("config token = %#v", field)
	}
	if m.Connection.Auth.Type != "bearer" || m.Connection.Auth.Params["token"] != "{{ config.token }}" {
		t.Fatalf("concise auth = %#v", m.Connection.Auth)
	}
	parent := m.Resources[0]
	if parent.Method != "GET" || parent.Headers["Accept"] != "application/json" ||
		parent.Query["limit"] != "100" || parent.Response.Root != "array" ||
		parent.Pagination.Type != "link_header" {
		t.Fatalf("parent defaults not inherited: %#v", parent)
	}
	if parent.Fields[0].Name != "id" || parent.Fields[0].Path != "id" || parent.Fields[0].Type != "int64" {
		t.Fatalf("id shorthand = %#v", parent.Fields[0])
	}
	if !parent.Fields[1].Nullable || parent.Fields[1].Type != "timestamptz" {
		t.Fatalf("nullable shorthand = %#v", parent.Fields[1])
	}
	child := m.Resources[1]
	if child.Parent == nil || child.Parent.Resource != "parents" {
		t.Fatalf("for_each normalization = %#v", child.Parent)
	}
	if child.Path != "/parents/{{ parent.id }}/children" {
		t.Fatalf("typed path params = %q", child.Path)
	}
	if child.Response.Root != "object" || child.Response.RecordsPath != "data.items" {
		t.Fatalf("records path normalization = %#v", child.Response)
	}
	if child.Query["limit"] != "25" {
		t.Fatalf("resource query did not override default: %#v", child.Query)
	}
	if len(child.Fields) != 2 || child.Fields[0].Name != "updated_at" || child.Fields[1].Name != "id" {
		t.Fatalf("field set expansion = %#v", child.Fields)
	}
	if m.Discovery.Mode != "static" || len(m.Discovery.Resources) != 0 {
		t.Fatalf("static discovery = %#v", m.Discovery)
	}
}

func TestParseListConfig(t *testing.T) {
	m, err := Parse([]byte(`
version: 1
name: list-config
display_name: List Config
description: Test list configuration manifest.
dark_logo_url: https://cdn.example.com/list-dark.svg
light_logo_url: https://cdn.example.com/list-light.svg
config:
  kinds:
    type: list
    default: [public, private]
    enum: [public, private, direct]
connection:
  base_url: https://example.com
resources:
  - name: records
    path: /records
    records: $
    primary_key: [id]
    fields:
      id: string
`))
	if err != nil {
		t.Fatalf("parse list config: %v", err)
	}
	field := m.Config["kinds"]
	if field.Type != "list" || len(field.Enum) != 3 {
		t.Fatalf("list config = %#v", field)
	}
}

func TestParseRejectsListConfigWithoutOptions(t *testing.T) {
	_, err := Parse([]byte(`
version: 1
name: list-config
display_name: List Config
description: Test invalid list configuration manifest.
dark_logo_url: https://cdn.example.com/list-dark.svg
light_logo_url: https://cdn.example.com/list-light.svg
config:
  kinds:
    type: list
connection:
  base_url: https://example.com
resources:
  - name: records
    path: /records
    records: $
    primary_key: [id]
    fields:
      id: string
`))
	if err == nil || !strings.Contains(err.Error(), "enum") {
		t.Fatalf("parse error = %v, want missing enum", err)
	}
}

func TestParseAcceptsNullableIncrementalCursor(t *testing.T) {
	// A nullable cursor is allowed: full reads accept null cursor values,
	// while an incremental run fails on a record whose cursor is missing
	// or null (ObserveChecked). The validator must not reject it at load.
	if _, err := Parse([]byte("version: 1\nname: test\ndisplay_name: Test\ndescription: Test nullable incremental cursor manifest.\ndark_logo_url: https://cdn.example.com/test-dark.svg\nlight_logo_url: https://cdn.example.com/test-light.svg\nconnection:\n  base_url: https://example.com\nresources:\n  - name: items\n    path: /items\n    fields:\n      updated_at: timestamptz?\n    incremental:\n      cursor_field: updated_at\n      start_param: since\n      inject_into: query\n      comparator: time\n")); err != nil {
		t.Fatalf("parse error = %v, want nil", err)
	}
}

func TestParseRejectsInvalidIncrementalContracts(t *testing.T) {
	tests := []struct {
		name, field, pagination, incremental, want string
	}{
		{name: "unprojected cursor", field: "id: string", incremental: "cursor_field: updated_at\n      start_param: since\n      inject_into: query\n      comparator: time", want: "must be declared and projected"},
		{name: "incompatible comparator", field: "updated_at: json", incremental: "cursor_field: updated_at\n      start_param: since\n      inject_into: query\n      comparator: time", want: "is incompatible"},
		{name: "pagination collision", field: "updated_at: timestamptz", pagination: "pagination:\n      cursor:\n        response: next\n        request: query.since", incremental: "cursor_field: updated_at\n      start_param: since\n      inject_into: query\n      comparator: time", want: "conflicts with the pagination injection"},
		{name: "bad date layout", field: "updated_at: timestamptz", incremental: "cursor_field: updated_at\n      start_param: since\n      inject_into: query\n      comparator: time\n      value_date_format: YYYY-MM-DD", want: "renders the same value for every watermark"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte("version: 1\nname: test\ndisplay_name: Test\ndescription: Test invalid incremental manifest.\ndark_logo_url: https://cdn.example.com/test-dark.svg\nlight_logo_url: https://cdn.example.com/test-light.svg\nconnection:\n  base_url: https://example.com\nresources:\n  - name: items\n    path: /items\n    fields:\n      " + tt.field + "\n    " + tt.pagination + "\n    incremental:\n      " + tt.incremental + "\n"))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestValidateValueDateFormat(t *testing.T) {
	for _, format := range []string{"", "epoch_millis", "epoch_seconds", "2006-01-02", "2006-01-02 15:04", "15:04"} {
		if err := ValidateValueDateFormat(format); err != nil {
			t.Errorf("ValidateValueDateFormat(%q) = %v, want nil", format, err)
		}
	}
	for _, format := range []string{"YYYY-MM-DD", "updated", "MM/DD/YYYY"} {
		if err := ValidateValueDateFormat(format); err == nil {
			t.Errorf("ValidateValueDateFormat(%q) = nil, want error", format)
		}
	}
}

func TestParseRejectsInvalidCaptureOnlyAndSince(t *testing.T) {
	const head = "version: 1\nname: test\ndisplay_name: Test\ndescription: Test capture-only manifest.\ndark_logo_url: https://cdn.example.com/test-dark.svg\nlight_logo_url: https://cdn.example.com/test-light.svg\nconnection:\n  base_url: https://example.com\nresources:\n"
	const incremental = "    incremental:\n      cursor_field: ts\n      start_param: oldest\n      inject_into: query\n      comparator: numeric\n"
	tests := []struct{ name, body, want string }{
		{
			name: "capture_only without capture",
			body: "  - name: threads\n    path: /threads\n    capture_only: true\n",
			want: "requires a capture block",
		},
		{
			name: "capture_only with incremental",
			body: "  - name: threads\n    path: /threads\n    capture_only: true\n    capture:\n      ts: ts\n    fields:\n      ts: string\n" + incremental,
			want: "cannot be combined with incremental",
		},
		{
			name: "capture_only in discovery include",
			body: "  - name: threads\n    path: /threads\n    capture_only: true\n    capture:\n      ts: ts\ndiscovery:\n  mode: static\n  include: [threads]\n",
			want: "is capture_only",
		},
		{
			name: "since without incremental",
			body: "  - name: threads\n    path: /threads\n    capture:\n      latest_reply: latest_reply\n  - name: replies\n    path: /replies\n    for_each: threads\n    parent:\n      since: latest_reply\n",
			want: "requires an incremental block",
		},
		{
			name: "since not captured by parent",
			body: "  - name: threads\n    path: /threads\n    capture:\n      ts: ts\n  - name: replies\n    path: /replies\n    for_each: threads\n    parent:\n      since: latest_reply\n    fields:\n      ts: string\n" + incremental,
			want: "is not captured by parent",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(head + tt.body))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestParseForEachPairsWithParentSince(t *testing.T) {
	m, err := Parse([]byte("version: 1\nname: test\ndisplay_name: Test\ndescription: Test since manifest.\ndark_logo_url: https://cdn.example.com/test-dark.svg\nlight_logo_url: https://cdn.example.com/test-light.svg\nconnection:\n  base_url: https://example.com\nresources:\n  - name: threads\n    path: /threads\n    capture_only: true\n    capture:\n      latest_reply: latest_reply\n  - name: replies\n    path: /replies\n    for_each: threads\n    parent:\n      since: latest_reply\n    fields:\n      ts: string\n    incremental:\n      cursor_field: ts\n      start_param: oldest\n      inject_into: query\n      comparator: numeric\n"))
	if err != nil {
		t.Fatal(err)
	}
	replies := m.Resources[1]
	if replies.Parent == nil || replies.Parent.Resource != "threads" || replies.Parent.Since != "latest_reply" {
		t.Fatalf("parent = %#v, want for_each resource with since", replies.Parent)
	}
}

func TestParseConciseBasicAuth(t *testing.T) {
	m, err := Parse([]byte(`
version: 1
name: basic
display_name: Basic
description: Test basic authentication manifest.
dark_logo_url: https://cdn.example.com/basic-dark.svg
light_logo_url: https://cdn.example.com/basic-light.svg
config:
  email:
    type: string
    required: true
  api_token:
    type: secret
    required: true
connection:
  base_url: https://example.com
  auth:
    basic:
      username: config.email
      password: config.api_token
resources:
  - name: widgets
    path: /widgets
`))
	if err != nil {
		t.Fatalf("parse basic auth manifest: %v", err)
	}
	if m.Connection.Auth.Type != "basic" ||
		m.Connection.Auth.Params["user"] != "{{ config.email }}" ||
		m.Connection.Auth.Params["pass"] != "{{ config.api_token }}" {
		t.Fatalf("concise basic auth = %#v", m.Connection.Auth)
	}

	m, err = Parse([]byte(`
version: 1
name: basic-no-pass
display_name: Basic No Password
description: Test basic authentication without a password.
dark_logo_url: https://cdn.example.com/basic-dark.svg
light_logo_url: https://cdn.example.com/basic-light.svg
config:
  api_key:
    type: secret
    required: true
connection:
  base_url: https://example.com
  auth:
    basic:
      username: config.api_key
resources:
  - name: widgets
    path: /widgets
`))
	if err != nil {
		t.Fatalf("parse basic auth without password: %v", err)
	}
	if m.Connection.Auth.Params["user"] != "{{ config.api_key }}" || m.Connection.Auth.Params["pass"] != "" {
		t.Fatalf("basic auth without password = %#v", m.Connection.Auth)
	}
}

func TestParseConciseFieldRejectsUnknownType(t *testing.T) {
	_, err := Parse([]byte(`
version: 1
name: invalid
display_name: Invalid
description: Test invalid authentication manifest.
dark_logo_url: https://cdn.example.com/invalid-dark.svg
light_logo_url: https://cdn.example.com/invalid-light.svg
connection:
  base_url: https://example.com
resources:
  - name: widgets
    path: /widgets
    fields:
      id: imaginary?
`))
	if err == nil {
		t.Fatalf("error = %v, want shorthand type validation", err)
	}
}

// base_url is rendered once at Configure, so it carries auth's scope set:
// config/state/env resolve, parent/cursor never can. Regional APIs use this to
// pick a host from config instead of pinning one cloud per manifest.
func TestParseAcceptsTemplatedBaseURL(t *testing.T) {
	m, err := Parse([]byte(`
version: 1
name: regional
display_name: Regional
description: Test regional host manifest.
dark_logo_url: https://cdn.example.com/regional-dark.svg
light_logo_url: https://cdn.example.com/regional-light.svg
config:
  host:
    type: string
    default: https://us.example.com
connection:
  base_url: "{{ config.host }}"
resources:
  - name: widgets
    path: /widgets
`))
	if err != nil {
		t.Fatalf("parse templated base_url: %v", err)
	}
	if m.Connection.BaseURL != "{{ config.host }}" {
		t.Fatalf("base_url = %q, want the template preserved for render at Configure", m.Connection.BaseURL)
	}
}

func TestParseRejectsBaseURLWithUnresolvableScope(t *testing.T) {
	_, err := Parse([]byte(`
version: 1
name: regional
display_name: Regional
description: Test invalid regional host manifest.
dark_logo_url: https://cdn.example.com/regional-dark.svg
light_logo_url: https://cdn.example.com/regional-light.svg
connection:
  base_url: "{{ parent.host }}"
resources:
  - name: widgets
    path: /widgets
`))
	if err == nil {
		t.Fatal("base_url referencing parent parsed; that scope can never resolve at connection time")
	}
}

func TestParseRejectsFormerV3Manifest(t *testing.T) {
	_, err := Parse([]byte(`
version: 3
name: legacy
connection:
  base_url: https://example.com
resources:
  - name: widgets
    path: /widgets
`))
	if err == nil {
		t.Fatal("former v3 manifest parsed; v1 is the only supported contract")
	}
}

func TestRateLimitResponseValidation(t *testing.T) {
	for _, tc := range []struct {
		name, rule string
		valid      bool
	}{
		{"complete", `{status: 403, header: Budget, header_value: '0', body_path: error.detail, body_contains: exhausted, backoff_seconds: 90}`, true},
		{"missing status", `{header: Budget}`, false},
		{"header value without header", `{status: 403, header_value: '0'}`, false},
		{"body path without condition", `{status: 403, body_path: error.detail}`, false},
		{"body condition without path", `{status: 403, body_contains: exhausted}`, false},
		{"empty body condition", `{status: 403, body_path: error.detail, body_contains: ''}`, false},
		{"negative backoff", `{status: 403, backoff_seconds: -1}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(`
version: 1
name: test
display_name: Test
description: Rate limit configuration test.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection:
  base_url: https://example.com
  rate_limit:
    responses:
      - ` + tc.rule + `
resources:
  - name: items
    path: /items
`))
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v, error=%v", tc.valid, err)
			}
		})
	}
}

func TestStaticDiscoveryRejectsInvalidDefaults(t *testing.T) {
	for _, tc := range []struct{ name, discovery, want string }{
		{"unknown", "mode: static\n  default_resources: [missing]", "unknown resource"},
		{"hidden", "mode: static\n  default_resources: [hidden]", "capture_only"},
		{"excluded", "mode: static\n  include: [one]\n  default_resources: [two]", "not in discovery.include"},
		{"dynamic", "mode: dynamic\n  default_resources: []", "only supported in static mode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(`version: 1
name: test
display_name: Test
description: Static selection validation.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection:
  base_url: https://example.com
resources:
  - name: one
    path: /one
  - name: two
    path: /two
  - name: hidden
    path: /hidden
    capture_only: true
    capture: { id: id }
discovery:
  ` + tc.discovery))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error=%v, want %q", err, tc.want)
			}
		})
	}
}

func TestParseRequiresAPIVersionToMatchPinnedHeader(t *testing.T) {
	base := `
version: 1
name: example
display_name: Example
description: Example.
dark_logo_url: https://cdn.example.com/example-dark.svg
light_logo_url: https://cdn.example.com/example-light.svg
%s
connection:
  base_url: https://example.com
  headers:
    Stripe-Version: "2026-07-29.dahlia"
resources:
  - name: records
    path: /records
`
	for name, tc := range map[string]struct {
		decl    string
		wantErr string
	}{
		"missing":  {"", "api_version: is required when Stripe-Version is pinned"},
		"mismatch": {`api_version: "2025-01-01"`, `api_version: "2025-01-01" does not match Stripe-Version "2026-07-29.dahlia"`},
		"match":    {`api_version: "2026-07-29.dahlia"`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(fmt.Sprintf(base, tc.decl)))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("parse: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestOffsetNextDeclaration(t *testing.T) {
	const base = `version: 1
name: positions
display_name: Positions
description: Numeric pagination.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection: {base_url: https://example.com}
resources:
  - name: rows
    path: /rows
    fields: {id: string}
    response:
      records: $.data
      pagination:
        offset: {offset: query.start, limit: query.size, page_size: 10, next: meta.next%s}
`
	m, err := Parse([]byte(fmt.Sprintf(base, "")))
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Resources[0].Pagination.NextOffsetPath; got != "meta.next" {
		t.Fatalf("next path = %q", got)
	}
	if _, err := Parse([]byte(fmt.Sprintf(base, ", more: meta.more"))); err == nil {
		t.Fatal("accepted competing offset signals")
	}
	verified := strings.Replace(fmt.Sprintf(base, ", verify_boundary: true"), "    fields:", "    restart_on_resume: true\n    primary_key: [id]\n    fields:", 1)
	m, err = Parse([]byte(verified))
	if err != nil {
		t.Fatal(err)
	}
	if !m.Resources[0].Pagination.VerifyBoundary || !m.Resources[0].Response.StrictRecords {
		t.Fatal("expected verified offsets with strict records")
	}
	for _, change := range [][2]string{
		{"next: meta.next, ", ""},
		{"page_size: 10", "page_size: 1"},
		{"restart_on_resume: true", "restart_on_resume: false"},
		{"primary_key: [id]", "incremental: {cursor_field: id, comparator: lex, start_param: since, inject_into: query}\n    primary_key: [id]"},
	} {
		if _, err := Parse([]byte(strings.Replace(verified, change[0], change[1], 1))); err == nil || !strings.Contains(err.Error(), "verify_boundary") {
			t.Errorf("change %v: %v", change, err)
		}
	}
}

func TestIncrementalBodyValueDeclaration(t *testing.T) {
	const base = `version: 1
name: items
display_name: Items
description: Filtered items.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection: {base_url: https://example.com}
resources:
  - name: items
    path: /query
    method: POST
    body: {encoding: json, template: {object: items}}
    fields: {changed: timestamptz}
    incremental:
      cursor_field: changed
      comparator: time
      inject_into: %s
      start_param: filters
      body_value: [{gte: {changed: "%s"}}]
`
	for _, strategy := range []string{"next_url: meta.next", "link: next"} {
		doc := strings.Replace(fmt.Sprintf(base, "body", "{{ state.value }}"), "    incremental:", "    response:\n      records: $.data\n      pagination: {"+strategy+"}\n    incremental:", 1)
		if _, err := Parse([]byte(doc)); err == nil || !strings.Contains(err.Error(), "bypass watermark") {
			t.Errorf("strategy %s: %v", strategy, err)
		}
	}
	conflict := strings.Replace(fmt.Sprintf(base, "body", "{{ state.value }}"), "object: items", "filters: [active]", 1)
	if _, err := Parse([]byte(conflict)); err == nil {
		t.Fatal("accepted overwrite of existing filters")
	}
	for _, tc := range []struct {
		target, value string
		valid         bool
	}{
		{"body", "{{ state.value }}", true}, {"query", "{{ state.value }}", false}, {"body", "fixed", false}, {"body", "{{ state.unknown }}", false},
	} {
		if _, err := Parse([]byte(fmt.Sprintf(base, tc.target, tc.value))); (err == nil) != tc.valid {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestSessionAndLastPageDeclarations(t *testing.T) {
	const base = `version: 1
name: example
display_name: Example
description: Session example.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection:
  base_url: https://example.com
  auth:
    json_login:
      login_url: https://example.com/login
      body: {user: "{{ config.user }}"}
      refresh_url: https://example.com/refresh
resources:
  - name: items
    path: /items
    response:
      records: $.items
      pagination:
        page: {number: query.page, size: query.size, page_size: 10, last: meta.done}
`
	m, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	if m.Connection.Auth.Type != "json_login" || m.Resources[0].Pagination.LastPagePath != "meta.done" {
		t.Fatal("lost session or pagination settings")
	}
	for _, invalid := range []string{
		strings.Replace(base, "https://example.com/login", "http://example.com/login", 1),
		strings.Replace(base, "config.user", "parent.user", 1),
		strings.Replace(base, "last: meta.done", "last: meta.done, more: meta.more", 1),
		strings.Replace(base, "page: {number: query.page, size: query.size", "offset: {offset: query.offset, limit: query.size, next: meta.next", 1),
	} {
		if _, err := Parse([]byte(invalid)); err == nil {
			t.Fatal("accepted invalid session or pagination declaration")
		}
	}
}

func TestJSONLoginDeclarations(t *testing.T) {
	const base = `version: 1
name: example
display_name: Example
description: JSON session example.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection:
  base_url: https://example.com
  auth:
    json_login:
      login_url: https://example.com/login
      body: {credentials: {password: "{{ config.password }}"}}
      %s
resources:
  - name: items
    path: /items
`
	const endpoint = "refresh_url: https://example.com/refresh\n      "
	for _, tc := range []struct {
		settings string
		valid    bool
	}{
		{"", true},
		{endpoint + "refresh_method: POST\n      refresh_tokens: {refresh_token: key}\n      refresh_body: {rotate: true}\n      access_token_path: tokens.access\n      header_prefix: Token", true},
		{"login_method: GET", false},
		{"refresh_method: PUT", false},
		{endpoint + "refresh_body: {enabled: true}", false},
		{endpoint + "refresh_method: GET\n      refresh_body: {}", false},
		{endpoint + "refresh_tokens: {access_token: key}", false},
		{endpoint + "refresh_method: PUT\n      refresh_body: {id: '{{ parent.id }}'}", false},
		{"header_prefix: bad prefix", false},
		{"expires_in_path: ''", false},
	} {
		if _, err := Parse([]byte(fmt.Sprintf(base, tc.settings))); (err == nil) != tc.valid {
			t.Errorf("settings %q: valid=%v, err=%v", tc.settings, tc.valid, err)
		}
	}
}
