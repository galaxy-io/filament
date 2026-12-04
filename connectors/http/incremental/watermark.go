// Package incremental implements watermark-based incremental extraction.
//
// A Tracker observes records as they flow through the pipeline, tracks the
// maximum value of a declared cursor field (e.g. `updated_at`), and injects
// that value into the next run's initial request via query, body, or header.
// The last observed value is attached to emitted records so the engine can
// persist it in the resource checkpoint between runs.
//
// # Comparator
//
// Comparator selects ordering and is validated at construction:
//
//   - "lex" (default) — string comparison; correct for RFC3339 + zero-padded ids
//   - "numeric"       — float64 parse on both sides; errors on parse failure
//   - "time"          — timestamp parse on both sides; errors on parse failure.
//     Cursor values are normalized to RFC3339 before the tracker sees them,
//     so APIs that emit colon-less offsets (Jira) are accepted and the stored
//     checkpoint, the overlap window, and the wire format all see one form.
//
// Extraction uses ObserveChecked, so a missing or unparseable durable cursor
// fails the run rather than letting it succeed without checkpoint progress.
// Observe remains available as a best-effort compatibility helper.
//
// # Concurrency
//
// Observe is safe to call from any number of goroutines (fan-out across
// child resources). Internally Tracker uses a CAS loop in atomicwatermark, so
// the stored value is always the max regardless of arrival order.
//
// # Overlap window (time or numeric timestamp comparator)
//
// OverlapSeconds re-fetches a sliding window before the persisted cursor on
// Apply. Catches retroactive updates whose timestamps fall behind the last
// observed max. Worked example: cursor T at 12:00, OverlapSeconds=3600 →
// the next request asks for `updated_at >= 11:00`, so any record updated in
// [11:00, 12:00) that wasn't visible during the last run still surfaces.
// Choose OverlapSeconds ≥ max-expected clock skew between source and reader.
package incremental

import (
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/galaxy-io/filament/connectors/http/internal/atomicwatermark"
	"github.com/galaxy-io/filament/connectors/http/internal/paths"
	"github.com/galaxy-io/filament/connectors/http/internal/timestamps"
	"github.com/galaxy-io/filament/connectors/http/manifest"
	"github.com/galaxy-io/filament/connectors/http/obs"
)

// Tracker runs alongside a resource extraction. Safe for concurrent Observe.
type Tracker struct {
	spec     manifest.IncrementalSpec
	resource string
	// start is the immutable lower bound for this extraction. The running
	// watermark advances as records arrive, but changing the request filter
	// between pages can invalidate a server cursor and skip records.
	start string

	wm     *atomicwatermark.Watermark
	cmp    atomicwatermark.Comparator
	logger *slog.Logger
}

// Option customizes a Tracker at construction.
type Option func(*Tracker)

// WithLogger attaches a logger that records bad cursor values (failed parse)
// and other non-fatal anomalies. Defaults to slog.Default().
func WithLogger(l *slog.Logger) Option {
	return func(t *Tracker) { t.logger = obs.Logger(l) }
}

// New builds a Tracker. initialWatermark seeds from a stored checkpoint;
// falls back to spec.Initial when empty.
func New(spec manifest.IncrementalSpec, resource, initialWatermark string, opts ...Option) (*Tracker, error) {
	if spec.CursorField == "" {
		return nil, fmt.Errorf("incremental: cursor_field is required")
	}
	if spec.StartParam == "" {
		return nil, fmt.Errorf("incremental: start_param is required")
	}
	switch spec.InjectInto {
	case "query", "body", "header", "state":
	default:
		return nil, fmt.Errorf("incremental: inject_into must be query|body|header|state (got %q)", spec.InjectInto)
	}
	cmp, err := atomicwatermark.ForName(spec.Comparator)
	if err != nil {
		return nil, fmt.Errorf("incremental: %w", err)
	}
	if spec.OverlapSeconds < 0 {
		return nil, fmt.Errorf("incremental: overlap_seconds must be non-negative")
	}
	if spec.OverlapSeconds > 0 && spec.Comparator != "time" && spec.Comparator != "numeric" {
		return nil, fmt.Errorf("incremental: overlap_seconds requires comparator: time or numeric")
	}
	if spec.ValueDateFormat != "" && spec.Comparator != "time" {
		return nil, fmt.Errorf("incremental: value_date_format requires comparator: time")
	}
	if err := manifest.ValidateValueDateFormat(spec.ValueDateFormat); err != nil {
		return nil, fmt.Errorf("incremental: %w", err)
	}
	start := initialWatermark
	if start == "" {
		start = spec.Initial
	}
	// Normalize a time-comparator start to RFC3339 before anything else
	// sees it, so a checkpoint written before this fix (or an initial in a
	// colon-less spelling) does not fail the overlap and wire-format paths
	// that parse strict RFC3339. A bad start fails at setup.
	if spec.Comparator == "time" && start != "" {
		normalized, err := NormalizeCursorTime(start, spec.CursorEpochUnit)
		if err != nil {
			return nil, fmt.Errorf("incremental: initial watermark %q is not a timestamp: %w", start, err)
		}
		start = normalized
	}
	// Fail at setup when the initial watermark cannot be formatted with
	// the configured wire format, instead of logging a warning per
	// request and sending the raw RFC3339 value to an API that rejects it.
	if spec.ValueDateFormat != "" && start != "" {
		if _, err := formatWatermark(start, spec.ValueDateFormat); err != nil {
			return nil, fmt.Errorf("incremental: initial watermark %q cannot be formatted with value_date_format %q: %w", start, spec.ValueDateFormat, err)
		}
	}
	wm, err := atomicwatermark.New(cmp, start)
	if err != nil {
		return nil, fmt.Errorf("incremental: %w", err)
	}
	t := &Tracker{
		spec:     spec,
		resource: resource,
		start:    start,
		wm:       wm,
		cmp:      cmp,
	}
	for _, opt := range opts {
		opt(t)
	}
	// Apply default after opts so an explicit WithLogger(nil) still lands on
	// slog.Default() rather than nil-panicking on the first Warn call.
	t.logger = obs.Logger(t.logger)
	return t, nil
}

// Observe inspects one record's cursor field and advances the watermark. It is
// the compatibility, best-effort form; extraction uses ObserveChecked so bad
// durable cursor data fails the run instead of silently stalling progress.
func (t *Tracker) Observe(record map[string]any) bool {
	advanced, err := t.ObserveChecked(record)
	if err != nil {
		t.logger.Warn("incremental: cursor value rejected",
			"resource", t.resource, "field", t.spec.CursorField, "error", err)
		return false
	}
	return advanced
}

// ObserveChecked advances the watermark or returns a cursor lookup/type error.
// A durable incremental run must not report success when its configured cursor
// is missing or unorderable on a returned record.
func (t *Tracker) ObserveChecked(record map[string]any) (bool, error) {
	cursorPath := t.spec.CursorPath
	if cursorPath == "" {
		cursorPath = t.spec.CursorField
	}
	v, _, err := paths.AsString(record, cursorPath)
	if err != nil {
		return false, fmt.Errorf("cursor field %q: %w", t.spec.CursorField, err)
	}
	if v == "" {
		return false, fmt.Errorf("cursor field %q is empty", t.spec.CursorField)
	}
	// Normalize a time cursor to RFC3339 before the tracker sees it, so
	// the stored checkpoint, the overlap window, and the wire format all
	// see one form. Without this, an API spelling like Jira's colon-less
	// offset fails the comparator and the first incremental run dies on
	// its first record.
	if t.spec.Comparator == "time" {
		normalized, err := NormalizeCursorTime(v, t.spec.CursorEpochUnit)
		if err != nil {
			return false, fmt.Errorf("cursor field %q value %q is not a timestamp: %w", t.spec.CursorField, v, err)
		}
		v = normalized
	}
	advanced, err := t.wm.Observe(v)
	if err != nil {
		return false, fmt.Errorf("cursor field %q value %q rejected by %s comparator: %w", t.spec.CursorField, v, t.wm.ComparatorName(), err)
	}
	return advanced, nil
}

// Current returns the running watermark (max observed or initial).
func (t *Tracker) Current() string { return t.wm.Current() }

// Start returns the extraction's effective lower bound: the seeded watermark
// minus overlap. Empty when the run has no starting point.
func (t *Tracker) Start() string { return t.effective() }

// Below reports whether v sorts before Start under the tracker's comparator.
// An empty Start admits every value.
func (t *Tracker) Below(v string) (bool, error) {
	start := t.effective()
	if start == "" {
		return false, nil
	}
	if t.spec.Comparator == "time" {
		normalized, err := NormalizeCursorTime(v, t.spec.CursorEpochUnit)
		if err != nil {
			return false, fmt.Errorf("cursor value %q is not a timestamp: %w", v, err)
		}
		v = normalized
	}
	return t.cmp.Less(v, start)
}

// Scope returns a {start_param: effective_start} pair suitable for merging
// into a template scope's State map. The lower bound is fixed for the entire
// extraction so paginated requests all scan the same result set. The value
// carries the configured value prefix, matching what Apply injects.
func (t *Tracker) Scope() map[string]string {
	v := t.injectedValue()
	if v == "" {
		return nil
	}
	return map[string]string{t.spec.StartParam: v}
}

// effective returns the extraction's fixed starting watermark minus overlap
// for time/numeric comparators.
func (t *Tracker) effective() string {
	v := t.start
	if v == "" || t.spec.OverlapSeconds == 0 {
		return v
	}
	if t.spec.Comparator == "numeric" {
		parsed, err := strconv.ParseFloat(v, 64)
		if err != nil {
			t.logger.Warn("incremental: cannot apply overlap to non-numeric watermark",
				"resource", t.resource, "value", v, "error", err)
			return v
		}
		return strconv.FormatFloat(parsed-float64(t.spec.OverlapSeconds), 'f', -1, 64)
	}
	if t.spec.Comparator != "time" {
		return v
	}
	parsed, err := time.Parse(time.RFC3339, v)
	if err != nil {
		// Only reached if the checkpoint stores a non-RFC3339 watermark
		// under a time comparator; Observe rejects such values going
		// forward, but a malformed checkpoint is logged rather than
		// erroring so extraction can still progress.
		t.logger.Warn("incremental: cannot apply overlap to non-RFC3339 watermark",
			"resource", t.resource, "value", v, "error", err)
		return v
	}
	effective := parsed.Add(-time.Duration(t.spec.OverlapSeconds) * time.Second)
	if t.spec.CommitOnComplete && effective.Before(time.Unix(0, 0)) {
		effective = time.Unix(0, 0)
	}
	return effective.Format(time.RFC3339)
}

// Apply injects the extraction's fixed starting watermark into a request. For
// body-injection, returns a body overrides map to be merged before encoding.
// Returns nil overrides for query/header strategies. The injected value
// carries the configured value prefix; the checkpoint keeps the raw value.
func (t *Tracker) Apply(req *http.Request) (map[string]any, error) {
	v := t.injectedValue()
	if v == "" {
		return nil, nil
	}
	switch t.spec.InjectInto {
	case "query":
		q := req.URL.Query()
		q.Set(t.spec.StartParam, v)
		req.URL.RawQuery = q.Encode()
	case "header":
		req.Header.Set(t.spec.StartParam, v)
	case "body":
		return map[string]any{t.spec.StartParam: v}, nil
	}
	return nil, nil
}

// injectedValue returns the watermark as it must appear on the wire: the
// effective start, reformatted when value_date_format is set, with the
// configured value prefix prepended. The checkpoint stores the raw value
// so ordering comparisons stay prefix- and format-free.
func (t *Tracker) injectedValue() string {
	v := t.effective()
	if v == "" {
		return ""
	}
	if t.spec.ValueDateFormat != "" {
		formatted, err := formatWatermark(v, t.spec.ValueDateFormat)
		if err != nil {
			t.logger.Warn("incremental: cannot format watermark",
				"resource", t.resource, "value", v, "format", t.spec.ValueDateFormat, "error", err)
		} else {
			v = formatted
		}
	}
	return t.spec.ValuePrefix + v + t.spec.ValueSuffix
}

// NormalizeCursorTime renders a time-comparator cursor value as RFC3339.
// A value that is a bare epoch number is read in the cursor field's
// declared epoch unit when it has one, so a timestamptz cursor field with
// unit: milliseconds advances on its milliseconds values instead of
// failing the timestamp parse. Without a declared unit the number is not
// a timestamp, as before. The record reducer shares this helper so a
// checkpoint seed and a record cursor value normalize the same way the
// tracker normalizes them.
func NormalizeCursorTime(v, unit string) (string, error) {
	if normalized, err := timestamps.Normalize(v); err == nil {
		return normalized, nil
	}
	if unit == "" {
		return timestamps.Normalize(v)
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		return timestamps.Normalize(v)
	}
	var micros float64
	switch unit {
	case "seconds":
		micros = f * 1_000_000
	case "milliseconds":
		micros = f * 1000
	case "microseconds":
		micros = f
	default:
		return timestamps.Normalize(v)
	}
	return time.UnixMicro(int64(math.Round(micros))).UTC().Format(time.RFC3339Nano), nil
}

// formatWatermark renders an RFC3339 watermark in the requested wire
// format. "epoch_millis" and "epoch_seconds" render Unix time; anything
// else is a Go time layout.
func formatWatermark(v, format string) (string, error) {
	parsed, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return "", err
	}
	switch format {
	case "epoch_millis":
		return strconv.FormatInt(parsed.UnixMilli(), 10), nil
	case "epoch_seconds":
		return strconv.FormatInt(parsed.Unix(), 10), nil
	default:
		return parsed.Format(format), nil
	}
}
