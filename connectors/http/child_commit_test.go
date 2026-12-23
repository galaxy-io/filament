package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/http/manifest"
)

const childCommitManifest = `
version: 1
name: reports
display_name: Reports
description: Fanned-out report fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection:
  base_url: https://example.com
resources:
  - name: accounts
    path: /accounts
    primary_key: [id]
    records: $
    pagination: none
    fields: {id: string}
    capture: {account: id}
  - name: daily
    path: /accounts/{{ parent.account }}/daily
    method: POST
    for_each: accounts
    primary_key: [account, day]
    body:
      encoding: json
      template: {start: "2026-01-01"}
    records: $
    pagination: none
    fields:
      account: {path: parent.account, type: string}
      day: string
    incremental:
      cursor_field: day
      start_param: start
      end_param: end
      inject_into: body
      comparator: time
      value_date_format: "2006-01-02"
      commit_on_complete: true
`

// lockedSink serializes the concurrent pushes a fan-out makes.
type lockedSink struct {
	mu sync.Mutex
	scanSink
}

func (s *lockedSink) Push(r record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scanSink.Push(r)
}

type failureLog struct{ names []string }

func (f *failureLog) FailResource(name string, _ error) { f.names = append(f.names, name) }

func TestChildWatermarkCommitsOnlyAfterEveryParent(t *testing.T) {
	for _, test := range []struct {
		name, slow         string
		isolated, full     bool
		limit, lookback    int
		wantErr            bool
		wantMark, wantBody string
	}{
		{name: "complete", wantMark: "2026-03-09T00:00:00Z", wantBody: "2026-03-01"},
		{name: "parent fails", slow: "400", wantErr: true},
		{name: "parent fails isolated", slow: "400", isolated: true},
		{name: "complete isolated", isolated: true, wantMark: "2026-03-09T00:00:00Z", wantBody: "2026-03-01"},
		{name: "limited", limit: 1},
		{name: "full refresh", full: true, wantBody: "2026-01-01"},
		{name: "lookback of part of a day", lookback: 90000, wantMark: "2026-03-09T00:00:00Z", wantBody: "2026-02-27"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var mu sync.Mutex
			starts := map[string]bool{}
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/accounts" {
					fmt.Fprint(w, `[{"id":"ahead"},{"id":"behind"}]`)
					return
				}
				var body struct{ Start, End string }
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.End == "" {
					t.Errorf("body=%+v err=%v", body, err)
				}
				mu.Lock()
				starts[body.Start] = true
				mu.Unlock()
				if strings.Contains(r.URL.Path, "ahead") {
					fmt.Fprintf(w, `[{"day":%q},{"day":"2026-03-09"}]`, body.Start)
					return
				}
				if test.slow != "" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				fmt.Fprint(w, `[{"day":"2026-03-04"}]`)
			}))
			defer api.Close()
			source := NewManifest([]byte(strings.Replace(childCommitManifest, "base_url: https://example.com", "base_url: "+api.URL, 1)))
			if err := source.Configure(t.Context(), filament.NewConfig(nil)); err != nil {
				t.Fatal(err)
			}
			defer source.Teardown(t.Context())
			opts := extractOptions{
				Resources:            []string{"daily"},
				Limit:                test.limit,
				ResumeWatermarks:     map[string]map[string]string{"daily": {"day": "2026-03-01"}},
				IncrementalResources: map[string]bool{"daily": !test.full},
			}
			if test.lookback > 0 {
				opts.IncrementalLookbacks = map[string]int{"daily": test.lookback}
			}
			failures := &failureLog{}
			if test.isolated {
				opts.Failures = failures
			}
			sink := &lockedSink{}
			err := source.connector.Extract(t.Context(), sink, opts)
			if (err != nil) != test.wantErr {
				t.Fatalf("err=%v", err)
			}
			if sink.mark != test.wantMark {
				t.Fatalf("mark=%q want=%q", sink.mark, test.wantMark)
			}
			if got := len(failures.names) > 0; got != (test.isolated && test.slow != "") {
				t.Fatalf("reported failures=%v", failures.names)
			}
			if test.wantBody != "" && (len(starts) != 1 || !starts[test.wantBody]) {
				t.Fatalf("starts=%v want=%s", starts, test.wantBody)
			}
			for _, rec := range sink.records {
				if !test.full && len(rec.Key) > 0 {
					t.Fatalf("row carried a checkpoint: %v", rec.Key)
				}
			}
		})
	}
}

func TestCommitOnCompleteRejectsEmitAs(t *testing.T) {
	raw := strings.Replace(childCommitManifest, "    for_each: accounts\n", "    for_each: accounts\n    emit_as: \"daily_{{ parent.account }}\"\n", 1)
	if _, err := manifest.Parse([]byte(raw)); err == nil || !strings.Contains(err.Error(), "without emit_as") {
		t.Fatalf("err=%v", err)
	}
}
