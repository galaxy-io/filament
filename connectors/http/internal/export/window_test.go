package export

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/http/manifest"
	"github.com/galaxy-io/filament/connectors/http/template"
)

// windowResource mirrors the Amplitude events shape: a direct artifact whose
// download URL is the extraction window itself.
func windowResource(direct bool) manifest.Resource {
	return manifest.Resource{
		Name: "events",
		Mode: "export",
		Fields: []manifest.FieldSpec{
			{Name: "server_upload_time", Path: "server_upload_time", Type: "timestamp"},
		},
		Incremental: &manifest.IncrementalSpec{
			CursorField:     "server_upload_time",
			StartParam:      "start",
			EndParam:        "end",
			InjectInto:      "state",
			Comparator:      "time",
			Initial:         "-90d",
			EndLagSeconds:   10800,
			MaxRangeSeconds: 31536000,
			ValueDateFormat: "20060102T15",
		},
		Export: &manifest.ExportSpec{
			Direct: direct,
			Wait:   manifest.ExportWait{Type: "download", TimeoutSeconds: 30},
			Result: manifest.ExportResult{
				URL:          "/api/2/export?start={{ state.start }}&end={{ state.end }}",
				AllowedHosts: []string{"amplitude.com"},
				Format:       "ndjson",
				Archive:      "zip",
				Files:        "*/*.gz",
				Compression:  "gzip",
			},
		},
	}
}

// A full refresh of a direct artifact renders the frozen window into the
// download URL. The template is the request: a missing state key fails it
// after the run has already started.
func TestFullRefreshDirectExportRendersWindow(t *testing.T) {
	res := windowResource(true)
	tracker, err := exportTracker(res, false, "", 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if tracker == nil {
		t.Fatal("direct full refresh built no window tracker")
	}
	location, err := template.Render(res.Export.Result.URL, (&Runtime{}).scopeFor(nil, tracker))
	if err != nil {
		t.Fatalf("render download URL: %v", err)
	}
	if strings.Contains(location, "{{") {
		t.Fatalf("unrendered state in %q", location)
	}
	// value_date_format "20060102T15" pins both bounds to hour precision.
	if !regexp.MustCompile(`start=20\d{6}T\d{2}`).MatchString(location) {
		t.Fatalf("start bound missing or not hour-precise in %q", location)
	}
	if !regexp.MustCompile(`end=20\d{6}T\d{2}`).MatchString(location) {
		t.Fatalf("end bound missing or not hour-precise in %q", location)
	}
}

// A full read of a job-creating export builds no tracker: its start request
// must keep the bounds it was validated with.
func TestFullRefreshJobExportBuildsNoTracker(t *testing.T) {
	tracker, err := exportTracker(windowResource(false), false, "", 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if tracker != nil {
		t.Fatal("non-direct full refresh built a window tracker")
	}
}

// The incremental run of the same job-creating export still tracks its
// committed watermark: the gate covers only the full-refresh path.
func TestIncrementalJobExportKeepsTracker(t *testing.T) {
	tracker, err := exportTracker(windowResource(false), true, "2026-01-01T00:00:00Z", 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if tracker == nil {
		t.Fatal("incremental run built no tracker")
	}
}

// emptyWindowFixture builds an incremental run whose seed sits after the
// frozen end bound, so the window has nothing left to read.
func emptyWindowFixture(t *testing.T, direct bool) (*Runtime, manifest.Resource, *countingControl, *coordinatorSink, string) {
	t.Helper()
	res := windowResource(direct)
	if !direct {
		res.Export.Start = manifest.ExportStart{ExportRequest: manifest.ExportRequest{Method: "POST", Path: "/exports"}}
		res.Export.Wait = manifest.ExportWait{Type: "job", TimeoutSeconds: 30, Request: &manifest.ExportRequest{Method: "GET", Path: "/status"}}
	}
	control := &countingControl{}
	c := &Runtime{Control: control, Incremental: true}
	state := c.emptyExportRun(res, true)
	if err := c.initializeExportParents(res, &state, []map[string]string{{}}); err != nil {
		t.Fatal(err)
	}
	key := state.Selected[0]
	entry := state.Parents[key]
	entry.Job.Seed = "2099-01-01T00:00:00Z"
	state.Parents[key] = entry
	sink := &coordinatorSink{}
	var err error
	c.ResumeToken, err = state.token()
	if err != nil {
		t.Fatal(err)
	}
	return c, res, control, sink, key
}

func finalPhase(t *testing.T, sink *coordinatorSink, key string) string {
	t.Helper()
	if len(sink.tokens) == 0 {
		t.Fatal("run published no checkpoint")
	}
	var final RunState
	if err := json.Unmarshal([]byte(sink.tokens[len(sink.tokens)-1]), &final); err != nil {
		t.Fatal(err)
	}
	return final.Parents[key].Job.Phase
}

// An empty window may short-circuit only a direct artifact. A job-creating
// export publishes its creation intent instead, so the checkpoint keeps the
// captures its state machine requires.
func TestEmptyWindowStillCreatesJobForJobExport(t *testing.T) {
	c, res, control, sink, key := emptyWindowFixture(t, false)
	err := c.Run(t.Context(), res, sink, nil)
	if err == nil || !strings.Contains(err.Error(), "reconcil") {
		t.Fatalf("creation intent not published: %v", err)
	}
	if control.starts != 1 {
		t.Fatalf("start requests = %d, want 1", control.starts)
	}
	if phase := finalPhase(t, sink, key); phase != "creating" {
		t.Fatalf("job phase = %q, want creating", phase)
	}
}

// A direct artifact keeps the shortcut: there is no upstream job to create.
func TestEmptyWindowCompletesDirectExportWithoutRequest(t *testing.T) {
	c, res, control, sink, key := emptyWindowFixture(t, true)
	if err := c.Run(t.Context(), res, sink, nil); err != nil {
		t.Fatal(err)
	}
	if control.starts != 0 {
		t.Fatalf("start requests = %d, want 0", control.starts)
	}
	if phase := finalPhase(t, sink, key); phase != "done" {
		t.Fatalf("job phase = %q, want done", phase)
	}
}

// The Export API answers 404 when the requested range holds no export files.
// Only a direct artifact may read that as empty: every other status keeps
// failing, and a job-creating export keeps the 404 too, so a missing
// upstream job never looks like a successful start.
func TestExportDownloadStatusHandling(t *testing.T) {
	for _, tc := range []struct {
		name   string
		direct bool
		status int
		want   string
	}{
		{"direct empty range", true, http.StatusNotFound, "no files"},
		{"job export empty range", false, http.StatusNotFound, "HTTP 404"},
		{"unauthorized", true, http.StatusUnauthorized, "HTTP 401"},
		{"forbidden", true, http.StatusForbidden, "HTTP 403"},
		{"rate limited", true, http.StatusTooManyRequests, "HTTP 429"},
		{"server error", true, http.StatusInternalServerError, "HTTP 500"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(api.Close)
			res := windowResource(tc.direct)
			res.Export.Result.URL = api.URL + "/api/2/export"
			res.Export.Result.AllowedHosts = []string{"127.0.0.1"}
			c := &Runtime{Transport: api.Client().Transport}
			_, err := c.downloadExport(t.Context(), res, res.Export.Result.URL, c.scopeFor(nil, nil), c.jobProgress(res.Name, false))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("download error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

// A direct read treats the empty range as an empty window: the run completes
// with no records, the availability lifecycle matches a successful download,
// and the checkpoint keeps the planned seed for the reread.
func TestDirectExportEmptyRangeCompletes(t *testing.T) {
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(api.Close)
	var reports []filament.SourceProgressKind
	c := &Runtime{Transport: api.Client().Transport, Incremental: true, Observe: func(p filament.SourceProgress) { reports = append(reports, p.Kind) }}
	res := windowResource(true)
	res.Export.Result.URL = api.URL + "/api/2/export?start={{ state.start }}&end={{ state.end }}"
	res.Export.Result.AllowedHosts = []string{"127.0.0.1"}
	state := c.emptyExportRun(res, true)
	if err := c.initializeExportParents(res, &state, []map[string]string{{}}); err != nil {
		t.Fatal(err)
	}
	key := state.Selected[0]
	sink := &snapshotSink{}
	var err error
	c.ResumeToken, err = state.token()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Run(t.Context(), res, sink, nil); err != nil {
		t.Fatalf("empty range failed the run: %v", err)
	}
	want := []filament.SourceProgressKind{filament.SourceProgressExportJobPolled, filament.SourceProgressExportJobReady}
	if len(reports) != len(want) {
		t.Fatalf("progress events = %v, want %v", reports, want)
	}
	for i := range want {
		if reports[i] != want[i] {
			t.Fatalf("progress events = %v, want %v", reports, want)
		}
	}
	if sink.rows != 0 {
		t.Fatalf("emitted rows = %d, want 0", sink.rows)
	}
	var final RunState
	if err := json.Unmarshal([]byte(sink.tokens[len(sink.tokens)-1]), &final); err != nil {
		t.Fatal(err)
	}
	job := final.Parents[key].Job
	if job.Phase != "done" {
		t.Fatalf("job phase = %q, want done", job.Phase)
	}
	if job.Candidate != state.Parents[key].Job.Seed {
		t.Fatalf("candidate = %q, want the planned seed %q", job.Candidate, state.Parents[key].Job.Seed)
	}
}

// An empty read must not move the watermark past data that arrives later.
// The next run re-reads the same window, overlap included, emits the late
// event, and still does not commit past the seed it inherited.
func TestEmptyRangeRereadsLateDataInOverlapHour(t *testing.T) {
	var hits int
	var starts []string
	var lateRow string
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		starts = append(starts, r.URL.Query().Get("start"))
		if hits == 1 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(zipArchive(t, [2]string{"2026-06-15/00.ndjson.gz", gzipNDJSON(t, lateRow)}))
	}))
	t.Cleanup(api.Close)
	c := &Runtime{Transport: api.Client().Transport, Incremental: true}
	res := windowResource(true)
	res.Incremental.OverlapSeconds = 3600
	res.Export.Result.URL = api.URL + "/api/2/export?start={{ state.start }}&end={{ state.end }}"
	res.Export.Result.AllowedHosts = []string{"127.0.0.1"}
	state := c.emptyExportRun(res, true)
	if err := c.initializeExportParents(res, &state, []map[string]string{{}}); err != nil {
		t.Fatal(err)
	}
	key := state.Selected[0]
	sink := &snapshotSink{}
	var err error
	c.ResumeToken, err = state.token()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Run(t.Context(), res, sink, nil); err != nil {
		t.Fatalf("empty range failed the run: %v", err)
	}
	var first RunState
	if err := json.Unmarshal([]byte(sink.tokens[len(sink.tokens)-1]), &first); err != nil {
		t.Fatal(err)
	}
	initial, err := time.Parse(time.RFC3339, first.Parents[key].Job.Candidate)
	if err != nil {
		t.Fatalf("candidate is not a watermark: %v", err)
	}
	// The late event lands inside the overlap hour before the seed.
	lateRow = `{"server_upload_time":"` + initial.Add(-30*time.Minute).UTC().Format(time.RFC3339) + `"}`
	// Chain the checkpoint the way the next run does.
	cp, err := Checkpoint(res.Name, first)
	if err != nil {
		t.Fatal(err)
	}
	planned, err := c.PlanIncremental(res, cp)
	if err != nil {
		t.Fatal(err)
	}
	next, err := c.PlanState(res, planned, true)
	if err != nil {
		t.Fatal(err)
	}
	c.ResumeToken, err = next.token()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Run(t.Context(), res, sink, nil); err != nil {
		t.Fatalf("reread failed: %v", err)
	}
	if hits != 2 {
		t.Fatalf("download requests = %d, want 2", hits)
	}
	// Both windows start at the seed minus the overlap hour.
	wantStart := initial.Add(-time.Hour).UTC().Format("20060102T15")
	if starts[0] != wantStart || starts[1] != wantStart {
		t.Fatalf("window starts = %v, want %q twice", starts, wantStart)
	}
	if sink.rows != 1 {
		t.Fatalf("emitted rows = %d, want 1", sink.rows)
	}
	var final RunState
	if err := json.Unmarshal([]byte(sink.tokens[len(sink.tokens)-1]), &final); err != nil {
		t.Fatal(err)
	}
	if got := final.Parents[key].Job.Candidate; got != initial.UTC().Format(time.RFC3339) {
		t.Fatalf("candidate = %q, want the inherited seed %q untouched", got, initial.UTC().Format(time.RFC3339))
	}
}

// The plan freezes the end bound into the job so a resume re-plans the window
// it started with instead of deriving a fresh one from the clock.
func TestResumeReplansFromPersistedEnd(t *testing.T) {
	res := windowResource(true)
	c := &Runtime{Incremental: true}
	state := c.emptyExportRun(res, true)
	if err := c.initializeExportParents(res, &state, []map[string]string{{}}); err != nil {
		t.Fatal(err)
	}
	key := state.Selected[0]
	planned := state.Parents[key].Job.End
	if planned == "" {
		t.Fatal("plan did not persist the end bound")
	}
	if _, err := time.Parse(time.RFC3339, planned); err != nil {
		t.Fatalf("persisted end %q is not RFC3339: %v", planned, err)
	}
	// Re-plan from persisted job state: a bound frozen at the last second of
	// a UTC hour survives a real clock that sits in a different hour.
	frozen := "2026-06-15T09:59:59Z"
	tracker, err := exportTracker(res, true, state.Parents[key].Job.Seed, state.Parents[key].Job.Overlap, frozen, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := tracker.End(); got != frozen {
		t.Errorf("re-planned end = %q, want the persisted %q", got, frozen)
	}
	if got, want := tracker.Scope()["end"], "20260615T09"; got != want {
		t.Errorf("wire end = %q, want %q", got, want)
	}
}

// A resume passes the persisted end bound back into the tracker: the download
// request keeps the window the plan started with even though the clock has
// rolled past the hour the bound was frozen in.
func TestResumeRequestsPersistedEndWindow(t *testing.T) {
	var requestedEnd string
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestedEnd = r.URL.Query().Get("end")
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(api.Close)
	c := &Runtime{Transport: api.Client().Transport, Incremental: true}
	res := windowResource(true)
	res.Export.Result.URL = api.URL + "/api/2/export?start={{ state.start }}&end={{ state.end }}"
	res.Export.Result.AllowedHosts = []string{"127.0.0.1"}
	state := c.emptyExportRun(res, true)
	if err := c.initializeExportParents(res, &state, []map[string]string{{}}); err != nil {
		t.Fatal(err)
	}
	key := state.Selected[0]
	entry := state.Parents[key]
	entry.Job.Seed = "2026-06-01T00:00:00Z"
	entry.Job.End = "2026-06-15T09:59:59Z"
	state.Parents[key] = entry
	sink := &snapshotSink{}
	var err error
	c.ResumeToken, err = state.token()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Run(t.Context(), res, sink, nil); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if requestedEnd != "20260615T09" {
		t.Fatalf("requested end = %q, want the persisted window %q", requestedEnd, "20260615T09")
	}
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

// A full refresh freezes its window when the plan is built. The resume runs a
// day later and on either side of an hour boundary: it must re-request the
// window it planned, keep the end bound it persisted, and still report no
// watermark, because a window-only read observes nothing to seed from.
func TestFullRefreshResumeKeepsPlannedWindow(t *testing.T) {
	for _, tc := range []struct {
		name  string
		clock time.Time
	}{
		{"last second of the hour", time.Date(2026, 6, 15, 13, 59, 59, 0, time.UTC)},
		{"first seconds after the hour", time.Date(2026, 6, 15, 14, 0, 1, 0, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var starts, ends []string
			hits := 0
			api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				starts = append(starts, r.URL.Query().Get("start"))
				ends = append(ends, r.URL.Query().Get("end"))
				if hits == 1 {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			t.Cleanup(api.Close)

			clock := tc.clock
			restore := now
			now = func() time.Time { return clock }
			t.Cleanup(func() { now = restore })

			res := windowResource(true)
			res.Export.Result.URL = api.URL + "/api/2/export?start={{ state.start }}&end={{ state.end }}"
			res.Export.Result.AllowedHosts = []string{"127.0.0.1"}
			c := &Runtime{Transport: api.Client().Transport}
			state := c.emptyExportRun(res, false)
			if err := c.initializeExportParents(res, &state, []map[string]string{{}}); err != nil {
				t.Fatal(err)
			}
			key := state.Selected[0]
			planned := state.Parents[key].Job
			if planned.Start == "" {
				t.Errorf("plan did not persist the window start")
			}
			if planned.Seed != "" {
				t.Errorf("full refresh seeded a watermark %q, want none", planned.Seed)
			}
			sink := &snapshotSink{}
			var err error
			c.ResumeToken, err = state.token()
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Run(t.Context(), res, sink, nil); err == nil {
				t.Fatal("first attempt succeeded, want a failure to resume from")
			}

			// The resume happens a day later: only the persisted bounds may
			// survive the clock move.
			clock = clock.Add(24 * time.Hour)
			var first RunState
			if err := json.Unmarshal([]byte(sink.tokens[len(sink.tokens)-1]), &first); err != nil {
				t.Fatal(err)
			}
			c.ResumeToken, err = first.token()
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Run(t.Context(), res, sink, nil); err != nil {
				t.Fatalf("resume failed: %v", err)
			}
			if len(starts) != 2 || len(ends) != 2 {
				t.Fatalf("download requests = %d starts and %d ends, want 2 each", len(starts), len(ends))
			}
			if starts[1] != starts[0] {
				t.Errorf("resumed start = %q, want the planned %q", starts[1], starts[0])
			}
			if got, want := ends[1], wireEnd(t, first.Parents[key].Job.End); got != want {
				t.Errorf("resumed end = %q, want the persisted %q", got, want)
			}
			var final RunState
			if err := json.Unmarshal([]byte(sink.tokens[len(sink.tokens)-1]), &final); err != nil {
				t.Fatal(err)
			}
			if seed := final.Parents[key].Job.Seed; seed != "" {
				t.Errorf("seed = %q, want no watermark on a window-only read", seed)
			}
		})
	}
}

// The first incremental plan resolves the relative initial against the clock
// and stores the resolved watermark, never the literal the manifest declares.
func TestIncrementalFirstRunSeedIsResolved(t *testing.T) {
	clock := time.Date(2026, 6, 15, 13, 59, 59, 0, time.UTC)
	restore := now
	now = func() time.Time { return clock }
	t.Cleanup(func() { now = restore })

	res := windowResource(true)
	c := &Runtime{}
	state := c.emptyExportRun(res, true)
	if err := c.initializeExportParents(res, &state, []map[string]string{{}}); err != nil {
		t.Fatal(err)
	}
	seed := state.Parents[state.Selected[0]].Job.Seed
	want := clock.Add(-90 * 24 * time.Hour).UTC().Format(time.RFC3339Nano)
	if seed != want {
		t.Fatalf("seed = %q, want the resolved initial %q", seed, want)
	}
}
