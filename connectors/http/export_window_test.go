package httpapi

import (
	"archive/zip"
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/http/internal/export"
)

// windowedZIPFixture rewrites the export fixture into a top-level direct
// incremental download. The tracker's window renders into the download URL
// and the artifact is a ZIP whose members are gzip NDJSON streams nested one
// directory deep.
func windowedZIPFixture(s string) string {
	s = s[:strings.Index(s, "    export:")] + `    export:
      direct: true
      wait: {type: download, interval_seconds: 1, timeout_seconds: 30}
      result:
        url: '/download?start={{ state.start }}&end={{ state.end }}'
        auth: connection
        archive: zip
        files: '*/*.gz'
        compression: gzip
        format: ndjson
        max_download_bytes: 1048576
        max_uncompressed_bytes: 10485760
    incremental:
      cursor_field: updated_at
      comparator: time
      start_param: start
      end_param: end
      inject_into: state
      value_date_format: "20060102T15"
      end_lag_seconds: 10800
      initial: "2026-01-01T00:00:00Z"
`
	return strings.Replace(s, "id: string", "id: string\n      updated_at: timestamptz", 1)
}

// windowedFixture applies windowedZIPFixture plus exact replacements.
func windowedFixture(t *testing.T, replaces ...[2]string) func(string) string {
	t.Helper()
	return func(s string) string {
		s = windowedZIPFixture(s)
		for _, pair := range replaces {
			if !strings.Contains(s, pair[0]) {
				t.Fatalf("fixture replacement %q not found", pair[0])
			}
			s = strings.Replace(s, pair[0], pair[1], 1)
		}
		return s
	}
}

// windowedZip builds a ZIP carrying the given (name, content) pairs.
func windowedZip(t *testing.T, files ...[2]string) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for _, file := range files {
		w, err := zw.Create(file[0])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(file[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// windowedGzipMember is one member of the artifact: a gzip stream of NDJSON.
func windowedGzipMember(t *testing.T, rows ...string) string {
	t.Helper()
	return string(gzipExport(t, strings.Join(rows, "\n")+"\n"))
}

// wireEnd renders a persisted end bound the way value_date_format sends it on
// the wire: the hour the bound was frozen in, never a fresh truncation.
func wireEnd(t *testing.T, end string) string {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, end)
	if err != nil {
		t.Fatalf("persisted end %q is not RFC3339: %v", end, err)
	}
	return parsed.Format("20060102T15")
}

// windowedState decodes the resource checkpoint into its export run state.
func windowedState(t *testing.T, src *Source, checkpoints map[string]filament.Checkpoint) export.RunState {
	t.Helper()
	cp, ok := checkpoints["items"]
	if !ok {
		t.Fatal("missing items checkpoint")
	}
	res, ok := src.manifestResource("items")
	if !ok {
		t.Fatal("missing items resource")
	}
	state, err := src.exportPlanState(res, cp, true)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func windowQuery(t *testing.T, raw string) url.Values {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

// windowedArchive is the fixture artifact: three events across two independent
// gzip members, with 2026-01-10T05:30:00Z the maximum cursor.
func windowedArchive(t *testing.T) []byte {
	t.Helper()
	return windowedZip(t,
		[2]string{"123/", ""},
		[2]string{"123/123_2026-01-10_00#1.json.gz", windowedGzipMember(t,
			`{"id":"a1","updated_at":"2026-01-10T01:00:00Z"}`,
			`{"id":"a2","updated_at":"2026-01-10T05:30:00Z"}`,
		)},
		[2]string{"123/123_2026-01-10_01#1.json.gz", windowedGzipMember(t,
			`{"id":"b1","updated_at":"2026-01-09T12:00:00Z"}`,
		)},
	)
}

// A direct incremental run downloads the window, decodes every gzip member,
// and advances the committed watermark to the maximum observed cursor. The
// next window starts at the checkpoint hour, re-reading the partial hour so
// no event near the boundary can be skipped.
func TestWindowedDirectExportReadsAndAdvances(t *testing.T) {
	archive := windowedArchive(t)
	var mu sync.Mutex
	var urls []string
	src, _ := exportSource(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		urls = append(urls, r.URL.String())
		mu.Unlock()
		if r.Method != http.MethodGet || r.URL.Path != "/download" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer secret-api-key" {
			t.Error("download missing connection auth")
		}
		if _, err := w.Write(archive); err != nil {
			t.Error(err)
		}
	}, windowedFixture(t))

	plan, err := src.PlanIncremental(t.Context(), []string{"items"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var first collectSink
	if err := src.ExtractFrom(t.Context(), &first, filament.ExtractOpts{Resources: []string{"items"}}, plan); err != nil {
		t.Fatal(err)
	}
	if len(first.records) != 3 {
		t.Fatalf("records = %d, want 3", len(first.records))
	}
	ids := map[string]bool{}
	for _, rec := range first.records {
		ids[rec.ID] = true
	}
	if !ids["a1"] || !ids["a2"] || !ids["b1"] {
		t.Fatalf("ids = %v", ids)
	}
	mu.Lock()
	seen := append([]string(nil), urls...)
	mu.Unlock()
	if len(seen) != 1 {
		t.Fatalf("requests = %d, want 1", len(seen))
	}
	query := windowQuery(t, seen[0])
	if got := query.Get("start"); got != "20260101T00" {
		t.Fatalf("start = %q, want 20260101T00", got)
	}

	// The done candidate becomes the committed watermark on the next plan.
	committed := exportAttempt(t, plan, &first)
	entry := windowedState(t, src, committed).Parents["$"]
	if entry.Job == nil || entry.Job.Phase != "done" || entry.Job.Candidate != "2026-01-10T05:30:00Z" || entry.Committed != "" {
		t.Fatalf("run state = %#v", entry)
	}
	// The request's end bound is that job's frozen window, hour for hour.
	if got, want := query.Get("end"), wireEnd(t, entry.Job.End); got != want {
		t.Fatalf("end = %q, want the persisted %q", got, want)
	}
	next, err := src.PlanIncremental(t.Context(), []string{"items"}, committed, nil)
	if err != nil {
		t.Fatal(err)
	}
	entry = windowedState(t, src, next).Parents["$"]
	if entry.Committed != "2026-01-10T05:30:00Z" || entry.Job != nil {
		t.Fatalf("committed state = %#v", entry)
	}

	var second collectSink
	if err := src.ExtractFrom(t.Context(), &second, filament.ExtractOpts{Resources: []string{"items"}}, next); err != nil {
		t.Fatal(err)
	}
	if len(second.records) != 3 {
		t.Fatalf("replayed records = %d, want 3", len(second.records))
	}
	mu.Lock()
	seen = append([]string(nil), urls...)
	mu.Unlock()
	if len(seen) != 2 {
		t.Fatalf("requests = %d, want 2", len(seen))
	}
	query = windowQuery(t, seen[1])
	if got := query.Get("start"); got != "20260110T05" {
		t.Fatalf("start = %q, want 20260110T05", got)
	}
	secondEntry := windowedState(t, src, exportAttempt(t, next, &second)).Parents["$"]
	if secondEntry.Job == nil {
		t.Fatal("second plan has no job")
	}
	if got, want := query.Get("end"), wireEnd(t, secondEntry.Job.End); got != want {
		t.Fatalf("end = %q, want the persisted %q", got, want)
	}
}

// A rejected artifact fails the run and never advances the watermark, whether
// the failure surfaces before or after partial rows decode. The next attempt
// re-reads from the same start bound.
func TestWindowedDirectExportRejectsBadArtifacts(t *testing.T) {
	full := windowedZip(t,
		[2]string{"123/123_2026-01-10_00#1.json.gz", windowedGzipMember(t, `{"id":"a1","updated_at":"2026-01-10T01:00:00Z"}`)},
	)
	for _, tc := range []struct {
		name string
		body []byte
		want string
	}{
		{"empty archive", windowedZip(t, [2]string{"123/", ""}, [2]string{"readme.txt", "none"}), "no matching files"},
		{"invalid ndjson", windowedZip(t, [2]string{"123/x.json.gz", windowedGzipMember(t, `{"id":"a1","updated_at":"2026-01-10T01:00:00Z"}`, "not json")}), "invalid NDJSON"},
		{"corrupt member", windowedZip(t,
			[2]string{"123/a.json.gz", windowedGzipMember(t, `{"id":"a1","updated_at":"2026-01-10T01:00:00Z"}`)},
			[2]string{"123/b.json.gz", corruptMember(t, windowedGzipMember(t, `{"id":"b1","updated_at":"2026-01-10T02:00:00Z"}`))},
		), "ZIP member"},
		{"truncated archive", full[:len(full)/2], "open ZIP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests int
			var mu sync.Mutex
			src, _ := exportSource(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests++
				mu.Unlock()
				if _, err := w.Write(tc.body); err != nil {
					t.Error(err)
				}
			}, windowedFixture(t))
			plan, err := src.PlanIncremental(t.Context(), []string{"items"}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			var sink collectSink
			err = src.ExtractFrom(t.Context(), &sink, filament.ExtractOpts{Resources: []string{"items"}}, plan)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			entry := windowedState(t, src, exportAttempt(t, plan, &sink)).Parents["$"]
			if entry.Job == nil || entry.Job.Phase != "waiting" || entry.Job.Seed != "2026-01-01T00:00:00Z" ||
				entry.Job.Candidate != "" || entry.Committed != "" {
				t.Fatalf("checkpoint advanced on a rejected artifact: %#v", entry)
			}
		})
	}
}

// corruptMember flips the gzip ISIZE trailer: the payload still decodes and
// the drain validates the checksum after the member's rows were emitted.
func corruptMember(t *testing.T, gzipMember string) string {
	t.Helper()
	body := []byte(gzipMember)
	body[len(body)-1] ^= 0xFF
	return string(body)
}

// A 404 on a direct export completes the run empty for both a mature and a
// recent window: no records, no advance beyond the seed, and the next
// generation re-requests the identical start bound.
func TestWindowedDirectExport404DoesNotAdvance(t *testing.T) {
	recent := time.Now().UTC().Add(-4 * time.Hour)
	for _, tc := range []struct{ name, initial string }{
		{"mature", `initial: "2026-01-01T00:00:00Z"`},
		{"recent", `initial: "` + recent.Format(time.RFC3339) + `"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var urls []string
			src, _ := exportSource(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				urls = append(urls, r.URL.String())
				mu.Unlock()
				w.WriteHeader(http.StatusNotFound)
			}, windowedFixture(t, [2]string{`initial: "2026-01-01T00:00:00Z"`, tc.initial}))

			plan, err := src.PlanIncremental(t.Context(), []string{"items"}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			var first collectSink
			if err := src.ExtractFrom(t.Context(), &first, filament.ExtractOpts{Resources: []string{"items"}}, plan); err != nil {
				t.Fatalf("empty range failed the run: %v", err)
			}
			if len(first.records) != 0 {
				t.Fatalf("records = %d, want 0", len(first.records))
			}
			attempt := exportAttempt(t, plan, &first)
			firstState := windowedState(t, src, attempt)
			entry := firstState.Parents["$"]
			if entry.Job == nil || entry.Job.Phase != "done" || entry.Job.Seed == "" ||
				entry.Job.Candidate != entry.Job.Seed || entry.Committed != "" {
				t.Fatalf("empty 404 advanced the watermark: %#v", entry)
			}

			// The done generation promotes its candidate: exactly the seed the
			// empty read started from, never the window end.
			next, err := src.PlanIncremental(t.Context(), []string{"items"}, attempt, nil)
			if err != nil {
				t.Fatal(err)
			}
			entry = windowedState(t, src, next).Parents["$"]
			if entry.Job != nil || entry.Committed != firstState.Parents["$"].Job.Seed {
				t.Fatalf("done generation not promoted from its seed: %#v", entry)
			}

			var second collectSink
			if err := src.ExtractFrom(t.Context(), &second, filament.ExtractOpts{Resources: []string{"items"}}, next); err != nil {
				t.Fatalf("second empty read failed: %v", err)
			}
			mu.Lock()
			seen := append([]string(nil), urls...)
			mu.Unlock()
			if len(seen) != 2 {
				t.Fatalf("requests = %d, want 2", len(seen))
			}
			firstQuery, retryQuery := windowQuery(t, seen[0]), windowQuery(t, seen[1])
			wantStart := "20260101T00"
			if tc.name == "recent" {
				wantStart = recent.Format("20060102T15")
			}
			if firstQuery.Get("start") != wantStart || retryQuery.Get("start") != wantStart {
				t.Fatalf("start bounds = %q and %q, want %q", firstQuery.Get("start"), retryQuery.Get("start"), wantStart)
			}
		})
	}
}

// Transient download statuses retry with the identical rendered range, so a
// retried window cannot shift under the run. Authorization failures never
// retry.
func TestWindowedDirectExportRetriesTransientStatuses(t *testing.T) {
	archive := windowedZip(t,
		[2]string{"123/123_2026-01-10_00#1.json.gz", windowedGzipMember(t, `{"id":"a1","updated_at":"2026-01-10T01:00:00Z"}`)},
	)
	for _, status := range []int{429, 500, 502, 503, 504} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var mu sync.Mutex
			var urls []string
			src, _ := exportSource(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				urls = append(urls, r.URL.String())
				flush := len(urls) == 1
				mu.Unlock()
				if flush {
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(status)
					return
				}
				if _, err := w.Write(archive); err != nil {
					t.Error(err)
				}
			}, windowedFixture(t))
			plan, err := src.PlanIncremental(t.Context(), []string{"items"}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			var sink collectSink
			if err := src.ExtractFrom(t.Context(), &sink, filament.ExtractOpts{Resources: []string{"items"}}, plan); err != nil {
				t.Fatal(err)
			}
			if len(sink.records) != 1 {
				t.Fatalf("records = %d, want 1", len(sink.records))
			}
			mu.Lock()
			seen := append([]string(nil), urls...)
			mu.Unlock()
			if len(seen) != 2 {
				t.Fatalf("requests = %d, want 2", len(seen))
			}
			if seen[0] != seen[1] {
				t.Fatalf("retry range shifted: %q then %q", seen[0], seen[1])
			}
			entry := windowedState(t, src, exportAttempt(t, plan, &sink)).Parents["$"]
			if entry.Job == nil || entry.Job.Phase != "done" || entry.Job.Candidate != "2026-01-10T01:00:00Z" {
				t.Fatalf("run state = %#v", entry)
			}
		})
	}
	for _, status := range []int{401, 403} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var requests int
			var mu sync.Mutex
			src, _ := exportSource(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests++
				mu.Unlock()
				w.WriteHeader(status)
			}, windowedFixture(t))
			plan, err := src.PlanIncremental(t.Context(), []string{"items"}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			var sink collectSink
			err = src.ExtractFrom(t.Context(), &sink, filament.ExtractOpts{Resources: []string{"items"}}, plan)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", status)) {
				t.Fatalf("err = %v, want HTTP %d", err, status)
			}
			mu.Lock()
			got := requests
			mu.Unlock()
			if got != 1 {
				t.Fatalf("requests = %d, want no retry", got)
			}
			entry := windowedState(t, src, exportAttempt(t, plan, &sink)).Parents["$"]
			if entry.Job == nil || entry.Job.Phase != "waiting" || entry.Committed != "" {
				t.Fatalf("checkpoint advanced on HTTP %d: %#v", status, entry)
			}
		})
	}
}

// A rate limit that outlives every retry fails the run with no advance.
func TestWindowedDirectExport429ExhaustionFails(t *testing.T) {
	var requests int
	var mu sync.Mutex
	src, _ := exportSource(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
	}, windowedFixture(t))
	plan, err := src.PlanIncremental(t.Context(), []string{"items"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var sink collectSink
	err = src.ExtractFrom(t.Context(), &sink, filament.ExtractOpts{Resources: []string{"items"}}, plan)
	if err == nil || !strings.Contains(err.Error(), "HTTP 429") {
		t.Fatalf("err = %v, want HTTP 429", err)
	}
	mu.Lock()
	got := requests
	mu.Unlock()
	if got != 10 {
		t.Fatalf("requests = %d, want 10 attempts", got)
	}
	entry := windowedState(t, src, exportAttempt(t, plan, &sink)).Parents["$"]
	if entry.Job == nil || entry.Job.Phase != "waiting" || entry.Committed != "" {
		t.Fatalf("checkpoint advanced after exhausted retries: %#v", entry)
	}
}

// An artifact past the download limit fails the run without a checkpoint.
func TestWindowedDirectExportDownloadLimitFails(t *testing.T) {
	archive := windowedArchive(t)
	if int64(len(archive)) <= 64 {
		t.Fatalf("fixture archive is only %d bytes", len(archive))
	}
	src, _ := exportSource(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := w.Write(archive); err != nil {
			t.Error(err)
		}
	}, windowedFixture(t, [2]string{"max_download_bytes: 1048576", "max_download_bytes: 64"}))
	plan, err := src.PlanIncremental(t.Context(), []string{"items"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var sink collectSink
	err = src.ExtractFrom(t.Context(), &sink, filament.ExtractOpts{Resources: []string{"items"}}, plan)
	if err == nil || !strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("err = %v, want byte limit error", err)
	}
	entry := windowedState(t, src, exportAttempt(t, plan, &sink)).Parents["$"]
	if entry.Job == nil || entry.Job.Phase != "waiting" || entry.Committed != "" {
		t.Fatalf("checkpoint advanced past the byte limit: %#v", entry)
	}
}

// A download that outlives the export deadline cancels and fails the run.
func TestWindowedDirectExportSlowDownloadTimesOut(t *testing.T) {
	archive := windowedArchive(t)
	src, _ := exportSource(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(3 * time.Second):
			if _, err := w.Write(archive); err != nil {
				t.Error(err)
			}
		}
	}, windowedFixture(t, [2]string{"timeout_seconds: 30", "timeout_seconds: 1"}))
	plan, err := src.PlanIncremental(t.Context(), []string{"items"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var sink collectSink
	err = src.ExtractFrom(t.Context(), &sink, filament.ExtractOpts{Resources: []string{"items"}}, plan)
	if err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("err = %v, want deadline error", err)
	}
	entry := windowedState(t, src, exportAttempt(t, plan, &sink)).Parents["$"]
	if entry.Job == nil || entry.Job.Phase != "waiting" || entry.Committed != "" {
		t.Fatalf("checkpoint advanced past the deadline: %#v", entry)
	}
}

// A start bound that already sorts after the frozen end bound skips the
// request entirely: there is no mature data left in the window. The skip
// repeats on later plans without an error or a watermark move.
func TestWindowedDirectExportEmptyWindowSkipsRequest(t *testing.T) {
	var requests int
	var mu sync.Mutex
	src, _ := exportSource(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
	}, windowedFixture(t, [2]string{`initial: "2026-01-01T00:00:00Z"`, `initial: "2099-01-01T00:00:00Z"`}))
	plan, err := src.PlanIncremental(t.Context(), []string{"items"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var first collectSink
	if err := src.ExtractFrom(t.Context(), &first, filament.ExtractOpts{Resources: []string{"items"}}, plan); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := requests
	mu.Unlock()
	if got != 0 {
		t.Fatalf("requests = %d, want 0", got)
	}
	if len(first.records) != 0 {
		t.Fatalf("records = %d, want 0", len(first.records))
	}
	entry := windowedState(t, src, exportAttempt(t, plan, &first)).Parents["$"]
	if entry.Job == nil || entry.Job.Phase != "done" || entry.Job.Candidate != "2099-01-01T00:00:00Z" || entry.Committed != "" {
		t.Fatalf("skip state = %#v", entry)
	}

	next, err := src.PlanIncremental(t.Context(), []string{"items"}, exportAttempt(t, plan, &first), nil)
	if err != nil {
		t.Fatal(err)
	}
	var second collectSink
	if err := src.ExtractFrom(t.Context(), &second, filament.ExtractOpts{Resources: []string{"items"}}, next); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got = requests
	mu.Unlock()
	if got != 0 {
		t.Fatalf("requests after plan = %d, want 0", got)
	}
}

// A frozen window wider than the cap fails before any request, naming the
// bounds, so a stuck checkpoint cannot keep re-requesting a range the API
// rejects.
func TestWindowedDirectExportMaxRangeFailsBeforeRequest(t *testing.T) {
	var requests int
	var mu sync.Mutex
	src, _ := exportSource(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
	}, windowedFixture(t,
		[2]string{`initial: "2026-01-01T00:00:00Z"`, `initial: "2020-01-01T00:00:00Z"`},
		[2]string{"end_lag_seconds: 10800\n", "end_lag_seconds: 10800\n      max_range_seconds: 31536000\n"},
	))
	plan, err := src.PlanIncremental(t.Context(), []string{"items"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var sink collectSink
	err = src.ExtractFrom(t.Context(), &sink, filament.ExtractOpts{Resources: []string{"items"}}, plan)
	if err == nil || !strings.Contains(err.Error(), "max_range_seconds") {
		t.Fatalf("err = %v, want max_range_seconds error", err)
	}
	mu.Lock()
	got := requests
	mu.Unlock()
	if got != 0 {
		t.Fatalf("requests = %d, want 0", got)
	}
	entry := windowedState(t, src, exportAttempt(t, plan, &sink)).Parents["$"]
	if entry.Job == nil || entry.Job.Phase != "planned" || entry.Committed != "" {
		t.Fatalf("state after oversized window = %#v", entry)
	}
}

// The documented cap is a 365-day period: a window a minute inside it reads,
// one an hour past it fails before any request. The end bound moves with the
// wall clock, so the accepted window sits a minute under the cap.
func TestWindowedDirectExportCapBoundaryWindow(t *testing.T) {
	const maxRange = 31536000 // 365 days, the API's documented maximum period
	base := time.Now().UTC()
	for _, tc := range []struct {
		name    string
		initial string
		wantErr string
	}{
		{"at cap", base.Add(-3*time.Hour - maxRange*time.Second + time.Minute).Format(time.RFC3339), ""},
		{"1h over cap", base.Add(-3*time.Hour - maxRange*time.Second - time.Hour).Format(time.RFC3339), "max_range_seconds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var requests int
			src, _ := exportSource(t, func(w http.ResponseWriter, _ *http.Request) {
				mu.Lock()
				requests++
				mu.Unlock()
				w.WriteHeader(http.StatusNotFound)
			}, windowedFixture(t,
				[2]string{`initial: "2026-01-01T00:00:00Z"`, `initial: "` + tc.initial + `"`},
				[2]string{"end_lag_seconds: 10800\n", "end_lag_seconds: 10800\n      max_range_seconds: 31536000\n"},
			))
			plan, err := src.PlanIncremental(t.Context(), []string{"items"}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			var sink collectSink
			err = src.ExtractFrom(t.Context(), &sink, filament.ExtractOpts{Resources: []string{"items"}}, plan)
			mu.Lock()
			got := requests
			mu.Unlock()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("window at the cap failed: %v", err)
				}
				if got != 1 {
					t.Fatalf("requests = %d, want 1", got)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if got != 0 {
				t.Fatalf("requests = %d, want 0 before the cap check", got)
			}
		})
	}
}

// A worker restart replays the failed run from its checkpoint. The retry
// re-requests the identical window: the same start bound, and the end
// frozen when the run was planned rather than recomputed from the restart
// clock. The run completes and the committed watermark advances only after
// the done candidate.
func TestWindowedDirectExportResumesAfterFailure(t *testing.T) {
	archive := windowedArchive(t)
	var mu sync.Mutex
	var urls []string
	var failed bool
	src, _ := exportSource(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		urls = append(urls, r.URL.String())
		first := !failed
		failed = true
		mu.Unlock()
		if first {
			// A corrupt artifact fails the run before any record lands,
			// leaving the job waiting for the replay.
			_, _ = w.Write([]byte("not an archive"))
			return
		}
		if _, err := w.Write(archive); err != nil {
			t.Error(err)
		}
	}, windowedFixture(t))

	plan, err := src.PlanIncremental(t.Context(), []string{"items"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var first collectSink
	if err := src.ExtractFrom(t.Context(), &first, filament.ExtractOpts{Resources: []string{"items"}}, plan); err == nil {
		t.Fatal("first attempt succeeded")
	}
	attempt := exportAttempt(t, plan, &first)
	entry := windowedState(t, src, attempt).Parents["$"]
	if entry.Job == nil || entry.Job.Phase != "waiting" || entry.Committed != "" {
		t.Fatalf("failed attempt state = %#v", entry)
	}

	// A restarted worker replays the same run: durable baseline plus the
	// attempt's run-local state.
	planned, err := src.PlanIncremental(t.Context(), []string{"items"}, plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := src.PlanIncrementalResume(t.Context(), planned, attempt)
	if err != nil {
		t.Fatal(err)
	}
	var second collectSink
	if err := src.ExtractFrom(t.Context(), &second, filament.ExtractOpts{Resources: []string{"items"}}, resumed); err != nil {
		t.Fatal(err)
	}
	if len(second.records) != 3 {
		t.Fatalf("replayed records = %d, want 3", len(second.records))
	}
	mu.Lock()
	seen := append([]string(nil), urls...)
	mu.Unlock()
	if len(seen) != 2 {
		t.Fatalf("requests = %d, want 2", len(seen))
	}
	firstQuery, retryQuery := windowQuery(t, seen[0]), windowQuery(t, seen[1])
	if firstQuery.Get("start") != retryQuery.Get("start") || firstQuery.Get("start") != "20260101T00" {
		t.Fatalf("start bounds = %q and %q, want 20260101T00", firstQuery.Get("start"), retryQuery.Get("start"))
	}
	if got, want := retryQuery.Get("end"), firstQuery.Get("end"); got != want {
		t.Fatalf("retry end = %q, want the first attempt's %q", got, want)
	}
	if got, want := firstQuery.Get("end"), wireEnd(t, entry.Job.End); got != want {
		t.Fatalf("first end = %q, want the persisted %q", got, want)
	}

	committed := exportAttempt(t, resumed, &second)
	next, err := src.PlanIncremental(t.Context(), []string{"items"}, committed, nil)
	if err != nil {
		t.Fatal(err)
	}
	entry = windowedState(t, src, next).Parents["$"]
	if entry.Committed != "2026-01-10T05:30:00Z" || entry.Job != nil {
		t.Fatalf("committed state = %#v", entry)
	}
}
