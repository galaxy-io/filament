package incremental

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/galaxy-io/filament/connectors/http/manifest"
)

func prefixSpec() manifest.IncrementalSpec {
	return manifest.IncrementalSpec{
		CursorField: "lastUpdated",
		StartParam:  "_lastUpdated",
		InjectInto:  "query",
		Comparator:  "time",
		ValuePrefix: "ge",
	}
}

// FHIR search prefixes the _lastUpdated comparator onto the value itself
// (`_lastUpdated=ge<ts>`); a bare timestamp carries `eq` semantics and would
// silently return the wrong result set. The prefix applies to the injected
// request value only — the checkpoint and all comparisons keep the raw value.
func TestTrackerValuePrefixOnQueryInjection(t *testing.T) {
	tr, err := New(prefixSpec(), "patients", "2026-09-01T00:00:00Z")
	if err != nil {
		t.Fatalf("new tracker: %v", err)
	}

	if got := tr.Scope()["_lastUpdated"]; got != "ge2026-09-01T00:00:00Z" {
		t.Fatalf("scope = %q, want the ge-prefixed watermark", got)
	}

	req := httptest.NewRequest("GET", "https://hapi.fhir.org/baseR4/Patient", nil)
	if _, err := tr.Apply(req); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := req.URL.Query().Get("_lastUpdated"); got != "ge2026-09-01T00:00:00Z" {
		t.Fatalf("query _lastUpdated = %q, want ge-prefixed", got)
	}

	if got := tr.Current(); got != "2026-09-01T00:00:00Z" {
		t.Fatalf("checkpoint = %q, want the raw watermark", got)
	}
}

// A missing or null cursor fails the incremental run. This is the runtime
// failure that lets the validator allow nullable cursor fields: full reads
// tolerate the null, incremental runs do not.
func TestTrackerObserveCheckedRejectsMissingCursor(t *testing.T) {
	tr, err := New(prefixSpec(), "patients", "2026-09-01T00:00:00Z")
	if err != nil {
		t.Fatalf("new tracker: %v", err)
	}
	for _, record := range []map[string]any{
		{},
		{"lastUpdated": nil},
		{"lastUpdated": ""},
	} {
		if _, err := tr.ObserveChecked(record); err == nil || !strings.Contains(err.Error(), "cursor field") {
			t.Fatalf("ObserveChecked(%v) = %v, want a cursor field error", record, err)
		}
	}
}

// The running watermark advances on raw values; injection stays prefixed.
func TestTrackerValuePrefixFollowsWatermark(t *testing.T) {
	tr, err := New(prefixSpec(), "patients", "2026-09-01T00:00:00Z")
	if err != nil {
		t.Fatalf("new tracker: %v", err)
	}
	if _, err := tr.ObserveChecked(map[string]any{"lastUpdated": "2026-09-02T12:00:00Z"}); err != nil {
		t.Fatalf("observe: %v", err)
	}
	if got := tr.Current(); got != "2026-09-02T12:00:00Z" {
		t.Fatalf("checkpoint = %q, want the raw advanced watermark", got)
	}
	// The request lower bound stays fixed for the extraction, so the
	// injected value keeps the original start, prefixed.
	if got := tr.Scope()["_lastUpdated"]; got != "ge2026-09-01T00:00:00Z" {
		t.Fatalf("scope = %q, want the ge-prefixed start", got)
	}
}

func TestTrackerValuePrefixOnBodyAndHeader(t *testing.T) {
	spec := prefixSpec()

	spec.InjectInto = "body"
	tr, err := New(spec, "patients", "2026-09-01T00:00:00Z")
	if err != nil {
		t.Fatalf("new tracker: %v", err)
	}
	req := httptest.NewRequest("POST", "https://example.com/x", nil)
	overrides, err := tr.Apply(req)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got, _ := overrides["_lastUpdated"].(string); got != "ge2026-09-01T00:00:00Z" {
		t.Fatalf("body override = %q, want ge-prefixed", got)
	}

	spec.InjectInto = "header"
	tr, err = New(spec, "patients", "2026-09-01T00:00:00Z")
	if err != nil {
		t.Fatalf("new tracker: %v", err)
	}
	if _, err := tr.Apply(req); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := req.Header.Get("_lastUpdated"); got != "ge2026-09-01T00:00:00Z" {
		t.Fatalf("header _lastUpdated = %q, want ge-prefixed", got)
	}
}

// Without a prefix, behavior is exactly as before.
func TestTrackerNoValuePrefixIsUnchanged(t *testing.T) {
	spec := prefixSpec()
	spec.ValuePrefix = ""
	tr, err := New(spec, "patients", "2026-09-01T00:00:00Z")
	if err != nil {
		t.Fatalf("new tracker: %v", err)
	}
	if got := tr.Scope()["_lastUpdated"]; got != "2026-09-01T00:00:00Z" {
		t.Fatalf("scope = %q, want the raw watermark", got)
	}
	req := httptest.NewRequest("GET", "https://hapi.fhir.org/baseR4/Patient", nil)
	if _, err := tr.Apply(req); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := req.URL.Query().Get("_lastUpdated"); got != "2026-09-01T00:00:00Z" {
		t.Fatalf("query _lastUpdated = %q, want the raw watermark", got)
	}
}

// Jira JQL rejects RFC3339 but accepts an unquoted epoch-milliseconds
// number. value_date_format renders the watermark for the wire only; the
// checkpoint and comparisons keep the raw RFC3339 value.
func TestTrackerValueDateFormatEpochMillis(t *testing.T) {
	spec := manifest.IncrementalSpec{
		CursorField:     "updated",
		StartParam:      "jql",
		InjectInto:      "body",
		Comparator:      "time",
		ValueDateFormat: "epoch_millis",
		ValuePrefix:     "updated >= ",
		ValueSuffix:     " ORDER BY updated ASC",
	}
	tr, err := New(spec, "issues", "2024-11-06T12:00:00Z")
	if err != nil {
		t.Fatalf("new tracker: %v", err)
	}
	if got := tr.Scope()["jql"]; got != "updated >= 1730894400000 ORDER BY updated ASC" {
		t.Fatalf("scope = %q, want epoch-millis JQL", got)
	}
	req := httptest.NewRequest("POST", "https://example.atlassian.net/rest/api/3/search/jql", nil)
	overrides, err := tr.Apply(req)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got, _ := overrides["jql"].(string); got != "updated >= 1730894400000 ORDER BY updated ASC" {
		t.Fatalf("body override = %q, want epoch-millis JQL", got)
	}
	if _, err := tr.ObserveChecked(map[string]any{"updated": "2024-11-07T12:00:00Z"}); err != nil {
		t.Fatalf("observe: %v", err)
	}
	if got := tr.Current(); got != "2024-11-07T12:00:00Z" {
		t.Fatalf("checkpoint = %q, want the raw advanced watermark", got)
	}
}

// A Go layout reformats the wire value the same way, and the format is
// rejected without the time comparator.
func TestTrackerValueDateFormatLayoutAndComparatorGuard(t *testing.T) {
	spec := manifest.IncrementalSpec{
		CursorField:     "updated",
		StartParam:      "since",
		InjectInto:      "query",
		Comparator:      "time",
		ValueDateFormat: "2006-01-02 15:04",
	}
	tr, err := New(spec, "issues", "2024-11-06T12:34:56Z")
	if err != nil {
		t.Fatalf("new tracker: %v", err)
	}
	if got := tr.Scope()["since"]; got != "2024-11-06 12:34" {
		t.Fatalf("scope = %q, want layout-formatted watermark", got)
	}
	spec.Comparator = "lex"
	if _, err := New(spec, "issues", "2024-11-06T12:34:56Z"); err == nil {
		t.Fatal("new tracker with value_date_format and lex comparator: want error, got nil")
	}
}

// A layout with no Go reference-time element, such as YYYY-MM-DD, would
// render the same literal string for every watermark. New rejects it so a
// typo fails at setup instead of silently sending a literal to the API.
func TestTrackerValueDateFormatRejectsBadLayout(t *testing.T) {
	for _, format := range []string{"YYYY-MM-DD", "updated"} {
		spec := manifest.IncrementalSpec{
			CursorField:     "updated",
			StartParam:      "since",
			InjectInto:      "query",
			Comparator:      "time",
			ValueDateFormat: format,
		}
		if _, err := New(spec, "issues", "2024-11-06T12:34:56Z"); err == nil {
			t.Fatalf("new tracker with value_date_format %q: want error, got nil", format)
		}
	}
}

// An initial watermark that cannot be formatted with the configured wire
// format fails at setup instead of reaching the API as raw RFC3339.
func TestTrackerValueDateFormatRejectsUnformattableInitial(t *testing.T) {
	spec := manifest.IncrementalSpec{
		CursorField:     "updated",
		StartParam:      "since",
		InjectInto:      "query",
		Comparator:      "time",
		ValueDateFormat: "epoch_millis",
	}
	if _, err := New(spec, "issues", "not-a-time"); err == nil {
		t.Fatal("new tracker with unformattable initial watermark: want error, got nil")
	}
}

// A Jira-style cursor with a colon-less offset is normalized to RFC3339
// before the tracker sees it, so the first incremental run does not fail
// on its first record. The stored checkpoint, the overlap window, and the
// epoch-millis wire format all see the normalized form.
func TestTrackerNormalizesColonLessOffsetCursor(t *testing.T) {
	spec := manifest.IncrementalSpec{
		CursorField:     "updated",
		StartParam:      "jql",
		InjectInto:      "body",
		Comparator:      "time",
		OverlapSeconds:  300,
		ValueDateFormat: "epoch_millis",
		ValuePrefix:     "updated >= ",
		ValueSuffix:     " ORDER BY updated ASC",
	}
	tr, err := New(spec, "issues", "2026-11-15T01:09:44.630+0000")
	if err != nil {
		t.Fatalf("new tracker: %v", err)
	}
	// The colon-less initial is normalized at setup.
	if got := tr.Current(); got != "2026-11-15T01:09:44.63Z" {
		t.Fatalf("checkpoint = %q, want normalized RFC3339", got)
	}
	// The overlap window and the epoch-millis wire format work off the
	// normalized start: 01:09:44.63 minus 300 seconds, with the overlap
	// path rendering whole seconds as it always has.
	if got := tr.Scope()["jql"]; got != "updated >= 1794704684000 ORDER BY updated ASC" {
		t.Fatalf("scope = %q, want epoch-millis JQL for the normalized start minus overlap", got)
	}
	if _, err := tr.ObserveChecked(map[string]any{"updated": "2026-11-15T02:00:00.000+0000"}); err != nil {
		t.Fatalf("observe colon-less offset: %v", err)
	}
	if got := tr.Current(); got != "2026-11-15T02:00:00Z" {
		t.Fatalf("checkpoint = %q, want normalized RFC3339", got)
	}
	// A raw cursor below the effective start (initial minus the 300s
	// overlap) is still caught by Below.
	below, err := tr.Below("2026-11-15T01:04:43.000+0000")
	if err != nil {
		t.Fatalf("below: %v", err)
	}
	if !below {
		t.Errorf("Below = false, want true for a raw cursor before the start")
	}
}

// A checkpoint written before normalization, holding a colon-less offset,
// still loads: New normalizes the initial watermark at setup.
func TestTrackerNormalizesColonLessInitial(t *testing.T) {
	spec := manifest.IncrementalSpec{
		CursorField: "updated",
		StartParam:  "jql",
		InjectInto:  "body",
		Comparator:  "time",
	}
	tr, err := New(spec, "issues", "2024-11-06T12:00:00.000+0000")
	if err != nil {
		t.Fatalf("new tracker with colon-less initial: %v", err)
	}
	if got := tr.Current(); got != "2024-11-06T12:00:00Z" {
		t.Fatalf("checkpoint = %q, want normalized RFC3339", got)
	}
}

func TestStructuredWatermarkBody(t *testing.T) {
	spec := manifest.IncrementalSpec{
		CursorField: "changed", Comparator: "time", InjectInto: "body", StartParam: "filters", OverlapSeconds: 60,
		BodyValue: []any{map[string]any{"gte": map[string]any{"audit.changed": "{{ state.value }}"}}},
	}
	for _, seed := range []string{"", "2026-01-02T00:01:00Z"} {
		tracker, err := New(spec, "items", seed)
		if err != nil {
			t.Fatal(err)
		}
		for page := 0; page < 2; page++ {
			overrides, err := tracker.Apply(nil)
			if err != nil {
				t.Fatal(err)
			}
			if seed == "" {
				if len(overrides) != 0 {
					t.Fatalf("unexpected first-run filter: %v", overrides)
				}
			} else if value := overrides["filters"].([]any)[0].(map[string]any)["gte"].(map[string]any)["audit.changed"]; value != "2026-01-02T00:00:00Z" {
				t.Fatalf("filter = %v", value)
			}
			if _, err := tracker.ObserveChecked(map[string]any{"changed": "2026-01-03T00:00:00Z"}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestEpochCursor(t *testing.T) {
	spec := prefixSpec()
	spec.CursorUnit = "milliseconds"
	spec.Initial = "1000"
	spec.ValueDateFormat = "epoch_millis"
	tr, err := New(spec, "events", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := tr.Scope()["_lastUpdated"]; got != "ge1000" {
		t.Fatal(got)
	}
	if _, err := tr.ObserveChecked(map[string]any{"lastUpdated": float64(946684800000)}); err != nil {
		t.Fatal(err)
	}
	if got := tr.Current(); got != "2000-01-01T00:00:00Z" {
		t.Fatal(got)
	}
	resumed, err := New(spec, "events", tr.Current())
	if err != nil || resumed.Current() != tr.Current() {
		t.Fatal("resume", err)
	}
}
