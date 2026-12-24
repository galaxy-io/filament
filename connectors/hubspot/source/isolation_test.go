package hubspot

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"golang.org/x/time/rate"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// countingInlet counts rows per resource. quarantine names a resource whose
// writer rejects rows the way a quarantined resource's builder does.
type countingInlet struct {
	mu         sync.Mutex
	rows       map[string]int
	quarantine string
}

func (in *countingInlet) Builder(resource string, _ int, _ rowmodel.Schema) (arrowbatch.RowWriter, error) {
	return &countWriter{in: in, resource: resource}, nil
}

func (in *countingInlet) count(resource string) int {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.rows[resource]
}

// reportingInlet is a countingInlet under isolation.
type reportingInlet struct {
	*countingInlet
	failMu sync.Mutex
	failed map[string][]error
}

func (in *reportingInlet) FailResource(resource string, err error) {
	in.failMu.Lock()
	defer in.failMu.Unlock()
	if in.failed == nil {
		in.failed = map[string][]error{}
	}
	in.failed[resource] = append(in.failed[resource], err)
}

type countWriter struct {
	in       *countingInlet
	resource string
}

func (*countWriter) NullBecause(string)        {}
func (*countWriter) Null()                     {}
func (*countWriter) Bool(bool)                 {}
func (*countWriter) Int16(int16)               {}
func (*countWriter) Int32(int32)               {}
func (*countWriter) Int64(int64)               {}
func (*countWriter) Float32(float32)           {}
func (*countWriter) Float64(float64)           {}
func (*countWriter) Decimal(decimal128.Num)    {}
func (*countWriter) String(string)             {}
func (*countWriter) StringBytes([]byte)        {}
func (*countWriter) Bytes([]byte)              {}
func (*countWriter) Date(int32)                {}
func (*countWriter) Time(int64)                {}
func (*countWriter) Timestamp(int64)           {}
func (*countWriter) Flush() error              { return nil }
func (*countWriter) Drain(rowmodel.Meta) error { return nil }
func (*countWriter) Close() error              { return nil }

func (w *countWriter) EndRow(rowmodel.Meta) error {
	if w.resource == w.in.quarantine {
		return &filament.ResourceError{Resource: w.resource, Err: fmt.Errorf("%w: sink rejected the resource", filament.ErrResourceQuarantined)}
	}
	w.in.mu.Lock()
	defer w.in.mu.Unlock()
	if w.in.rows == nil {
		w.in.rows = map[string]int{}
	}
	w.in.rows[w.resource]++
	return nil
}

// failingFixture answers requests whose path contains match with status.
type failingFixture struct {
	*objectFixture
	match  string
	status int
}

func (f *failingFixture) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if f.match != "" && strings.Contains(req.URL.Path, f.match) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(`{"category":"MISSING_SCOPES","correlationId":"c1"}`))
		return
	}
	if strings.Contains(req.URL.Path, "/crm/properties/") {
		// Every object in the run exposes its modification property.
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"name":"lastmodifieddate"},{"name":"hs_lastmodifieddate"},{"name":"custom_text"}]}`))
		return
	}
	f.objectFixture.ServeHTTP(w, req)
}

func fixtureSourceFor(t *testing.T, handler http.Handler) *Source {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	s := New()
	if err := s.Configure(t.Context(), filament.NewConfig(map[string]any{"api_key": "test"})); err != nil {
		t.Fatal(err)
	}
	s.client.baseURL = server.URL
	s.client.limiter = rate.NewLimiter(rate.Inf, 1)
	s.now = func() time.Time { return testTime }
	t.Cleanup(func() { _ = s.Teardown(context.Background()) })
	return s
}

var isolationResources = []string{"companies", "deals", "tickets"}

func extractIsolated(t *testing.T, match string, status int, sink arrowbatch.Inlet) error {
	t.Helper()
	f := &failingFixture{objectFixture: &objectFixture{t: t, count: 150, modified: "hs_lastmodifieddate"}, match: match, status: status}
	s := fixtureSourceFor(t, f)
	return s.Extract(t.Context(), sink, filament.ExtractOpts{Resources: isolationResources, Parallelism: 1})
}

func TestIsolationContainsForbiddenObject(t *testing.T) {
	for name, match := range map[string]string{
		"objects":    "/crm/objects/" + apiVersion + "/0-2",
		"properties": "/crm/properties/" + apiVersion + "/0-2",
	} {
		t.Run(name, func(t *testing.T) {
			sink := &reportingInlet{countingInlet: &countingInlet{}}
			if err := extractIsolated(t, match, http.StatusForbidden, sink); err != nil {
				t.Fatalf("extract under isolation: %v", err)
			}
			if sink.count("deals") != 150 || sink.count("tickets") != 150 {
				t.Fatalf("rows deals=%d tickets=%d, want 150 each", sink.count("deals"), sink.count("tickets"))
			}
			failed := sink.failed["companies"]
			if len(sink.failed) != 1 || len(failed) != 1 || !strings.Contains(failed[0].Error(), "HubSpot HTTP 403") {
				t.Fatalf("failed = %v, want companies once with HTTP 403", sink.failed)
			}
		})
	}
}

func TestIsolationUnauthorizedFailsTheRun(t *testing.T) {
	sink := &reportingInlet{countingInlet: &countingInlet{}}
	err := extractIsolated(t, "/crm/objects/"+apiVersion+"/0-2", http.StatusUnauthorized, sink)
	var api *apiError
	if !errors.As(err, &api) || api.Status != http.StatusUnauthorized {
		t.Fatalf("extract err = %v, want HTTP 401", err)
	}
	if len(sink.failed) != 0 {
		t.Fatalf("401 was reported as a resource failure: %v", sink.failed)
	}
}

func TestIsolationStrictModeFailsOnForbiddenObject(t *testing.T) {
	err := extractIsolated(t, "/crm/objects/"+apiVersion+"/0-2", http.StatusForbidden, &countingInlet{})
	if err == nil || !strings.Contains(err.Error(), "hubspot source: companies") || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("strict extract err = %v, want companies HTTP 403", err)
	}
	err = extractIsolated(t, "/crm/properties/"+apiVersion+"/0-2", http.StatusForbidden, &countingInlet{})
	if err == nil || !strings.Contains(err.Error(), "companies properties") {
		t.Fatalf("strict extract err = %v, want the properties failure", err)
	}
}

func TestIsolationQuarantinedObjectStopsQuietly(t *testing.T) {
	sink := &reportingInlet{countingInlet: &countingInlet{quarantine: "companies"}}
	if err := extractIsolated(t, "", 0, sink); err != nil {
		t.Fatalf("extract: %v", err)
	}
	if len(sink.failed) != 0 {
		t.Fatalf("a quarantined object was reported again: %v", sink.failed)
	}
	if sink.count("deals") != 150 || sink.count("tickets") != 150 {
		t.Fatalf("rows deals=%d tickets=%d, want 150 each", sink.count("deals"), sink.count("tickets"))
	}
}

func TestIsolationClassification(t *testing.T) {
	for _, tc := range []struct {
		err   error
		scope bool
	}{
		{&apiError{Status: 403}, true},
		{fmt.Errorf("enumerate records: %w", &apiError{Status: 404}), true},
		{&apiError{Status: 401}, false},
		{&apiError{Status: 429}, false},
		{&apiError{Status: 502}, false},
		{resourceScoped(errors.New("record has no id")), true},
		{errors.New("dial tcp: connection refused"), false},
		{context.Canceled, false},
	} {
		if got := isResourceScoped(tc.err); got != tc.scope {
			t.Errorf("isResourceScoped(%v) = %v, want %v", tc.err, got, tc.scope)
		}
	}
}
