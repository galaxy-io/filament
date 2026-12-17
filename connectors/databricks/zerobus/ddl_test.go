package zerobus

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament/conform"
)

// newStatementServer serves the submit POST and subsequent poll GETs, returning
// the given sequence of states (one per HTTP call, last repeated if exhausted).
func newStatementServer(t *testing.T, states ...string) (*statementExecutor, *int) {
	t.Helper()
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state := states[len(states)-1]
		if calls < len(states) {
			state = states[calls]
		}
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"statement_id":"stmt-1","status":{"state":"` + state + `","error":{"message":"boom"}}}`))
	}))
	t.Cleanup(srv.Close)
	return &statementExecutor{workspaceURL: srv.URL, client: srv.Client()}, &calls
}

// TestExecutePollsUntilSucceeded checks Execute polls a PENDING/RUNNING
// statement until it reaches SUCCEEDED.
func TestExecutePollsUntilSucceeded(t *testing.T) {
	old := statementPollInterval
	statementPollInterval = time.Millisecond
	defer func() { statementPollInterval = old }()

	exec, calls := newStatementServer(t, "PENDING", "RUNNING", "SUCCEEDED")
	if err := exec.Execute(context.Background(), "wh-1", "CREATE TABLE t"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if *calls != 3 {
		t.Fatalf("expected 3 API calls (submit + 2 polls), got %d", *calls)
	}
}

// TestExecuteReturnsErrorOnFailedState checks a FAILED statement surfaces as an error.
func TestExecuteReturnsErrorOnFailedState(t *testing.T) {
	old := statementPollInterval
	statementPollInterval = time.Millisecond
	defer func() { statementPollInterval = old }()

	exec, _ := newStatementServer(t, "RUNNING", "FAILED")
	err := exec.Execute(context.Background(), "wh-1", "CREATE TABLE t")
	if err == nil {
		t.Fatal("expected error for FAILED statement")
	}
	if !strings.Contains(err.Error(), "FAILED") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error = %v, want FAILED state and message", err)
	}
}

// TestExecuteTimesOutWhileRunning checks a never-terminal statement is bounded by the context.
func TestExecuteTimesOutWhileRunning(t *testing.T) {
	old := statementPollInterval
	statementPollInterval = time.Millisecond
	defer func() { statementPollInterval = old }()

	exec, _ := newStatementServer(t, "RUNNING") // never terminal
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := exec.Execute(ctx, "wh-1", "CREATE TABLE t"); err == nil {
		t.Fatal("expected timeout error while statement stays RUNNING")
	}
}

// TestDecodeStatementNon2xxIsError checks a non-2xx response surfaces the HTTP
// status as an error, with the reason the API gives: a refused request carries
// it at the top level, a statement in status.error.
func TestDecodeStatementNon2xxIsError(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"top-level message", `{"error_code":403,"message":"Source IP address is blocked by an IP access list"}`, "statement execution HTTP 403: Source IP address is blocked by an IP access list"},
		{"statement error", `{"status":{"error":{"message":"denied"}}}`, "statement execution HTTP 403: denied"},
		{"empty body", ``, "statement execution HTTP 403"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			exec := &statementExecutor{workspaceURL: srv.URL, client: srv.Client()}
			if err := exec.Execute(context.Background(), "wh-1", "CREATE TABLE t"); err == nil || err.Error() != tc.want {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestCatalogColumnSizes(t *testing.T) {
	const body = `{"columns":[{"name":"id","type_name":"LONG","nullable":false},{"name":"cost","type_name":"DECIMAL","type_precision":12,"type_scale":3,"nullable":true},{"name":"note","type_name":"STRING"}],"table_constraints":[{"primary_key_constraint":{"child_columns":["id"]}}]}`
	var d conform.Destination
	if err := decodeTable(&http.Response{Body: io.NopCloser(strings.NewReader(body))}, &d); err != nil {
		t.Fatal(err)
	}
	if len(d.Fields) != 3 || !d.Fields[2].Nullable || !d.Fields[1].Nullable || len(d.PrimaryKey) != 1 || d.PrimaryKey[0] != "id" || d.Fields[0].Nullable || d.Fields[1].Scale != 3 || d.Fields[1].Precision != 12 {
		t.Fatalf("table: %+v", d)
	}
}
