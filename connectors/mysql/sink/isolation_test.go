package mysql

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/internal/sinkstate"
)

func TestTableScopedWrite(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"check", &mysqldriver.MySQLError{Number: 3819}, true},
		{"denied", &mysqldriver.MySQLError{Number: 1142}, true},
		{"warning", &loadWarning{level: "warning", code: 1366}, true},
		{"skipped", &rowsSkipped{"1 of 2 rows landed"}, true},
		{"other warning", &loadWarning{level: "warning", code: 1105}, false},
		{"deadlock", &mysqldriver.MySQLError{Number: 1213}, false},
		{"local infile off", &mysqldriver.MySQLError{Number: 3948}, false},
		{"conn", mysqldriver.ErrInvalidConn, false},
	} {
		for _, f := range []flavor{flavorMySQL, flavorMariaDB} {
			if got := f.tableScopedWrite(tc.err); got != tc.want {
				t.Errorf("%s %s: tableScopedWrite = %v, want %v", f.name(), tc.name, got, tc.want)
			}
		}
	}
	// The number of a violated CHECK is MariaDB's alone.
	for _, err := range []error{&mysqldriver.MySQLError{Number: 4025}, &loadWarning{level: "warning", code: 4025}} {
		if !flavorMariaDB.tableScopedWrite(err) || flavorMySQL.tableScopedWrite(err) {
			t.Errorf("%v: want table-scoped for mariadb only", err)
		}
	}
}

// isolatingSink returns a begun sink over a driver that fails every statement
// naming "broken".
func isolatingSink(t *testing.T, isolate bool) (*Sink, *cleanupDriver) {
	t.Helper()
	d := &cleanupDriver{calls: map[string]int{}}
	db := sql.OpenDB(d)
	t.Cleanup(func() { _ = db.Close() })
	s := New()
	s.db = db
	s.isolate = isolate
	s.policies = map[string]filament.WritePolicy{"": filament.IngestionFullReplace.WritePolicy()}
	s.tables = map[string]*table{"broken": {qualified: "broken"}, "healthy": {qualified: "healthy"}}
	if isolate {
		s.lifecycle.Open()
	}
	if err := s.Begin(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s, d
}

func TestApplyIsolatesTableScopedFailure(t *testing.T) {
	s, _ := isolatingSink(t, true)
	err := s.settleApply("broken", &mysqldriver.MySQLError{Number: 3819, Message: "check"})
	var scoped *filament.ResourceError
	if !errors.As(err, &scoped) || scoped.Resource != "broken" {
		t.Fatalf("settleApply = %v, want a ResourceError for broken", err)
	}
	if err := s.lifecycle.CheckApplyResource("broken"); err == nil {
		t.Fatal("broken still admits writes")
	}
	if err := s.lifecycle.CheckApplyResource("healthy"); err != nil {
		t.Fatalf("healthy blocked: %v", err)
	}
	// A later batch of the failed table is rejected before it touches the table.
	_, err = s.Apply(context.Background(), &arrowbatch.Batch{Resource: "broken"}, filament.ApplyOptions{})
	if !errors.As(err, &scoped) {
		t.Fatalf("Apply after failure = %v, want a ResourceError", err)
	}
	if err := s.Commit(context.Background()); err != nil {
		t.Fatalf("Commit = %v, want the session to commit the rest", err)
	}
}

func TestApplySessionFailureStillPoisons(t *testing.T) {
	s, _ := isolatingSink(t, true)
	if err := s.settleApply("broken", mysqldriver.ErrInvalidConn); !errors.Is(err, mysqldriver.ErrInvalidConn) {
		t.Fatalf("settleApply = %v", err)
	}
	if err := s.lifecycle.CheckApplyResource("healthy"); err == nil {
		t.Fatal("session failure left other tables writable")
	}
	if err := s.Commit(context.Background()); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("Commit = %v, want the session failure", err)
	}
}

func TestStrictSinkDoesNotIsolate(t *testing.T) {
	s, d := isolatingSink(t, false)
	if s.IsolatesResources() {
		t.Fatal("strict sink isolates")
	}
	if err := s.AbortResource(context.Background(), "healthy"); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("AbortResource = %v, want ErrState", err)
	}
	if len(d.calls) != 0 {
		t.Fatalf("strict AbortResource ran %v", d.calls)
	}
	if err := s.Commit(context.Background()); err != nil {
		t.Fatalf("strict Commit = %v", err)
	}
}

func TestAbortResourceMirrorsAbort(t *testing.T) {
	s, d := isolatingSink(t, true)
	s.policies = map[string]filament.WritePolicy{
		"":         filament.IngestionFullReplace.WritePolicy(),
		"appended": filament.IngestionFullAppend.WritePolicy(),
		"upserted": filament.IngestionFullUpsert.WritePolicy(),
	}
	s.tables["appended"] = &table{qualified: "appended", resumable: true}
	s.tables["upserted"] = &table{qualified: "upserted", resumable: true}
	s.tables["resumable"] = &table{qualified: "resumable", resumable: true}
	ctx := context.Background()
	for _, r := range []string{"healthy", "appended", "upserted", "resumable", "unknown"} {
		if err := s.AbortResource(ctx, r); err != nil {
			t.Fatalf("AbortResource(%s) = %v", r, err)
		}
	}
	if d.calls["TRUNCATE healthy"] != 1 || len(d.calls) != 1 {
		t.Fatalf("calls = %v, want only the replacement table truncated", d.calls)
	}
	if err := s.AbortResource(ctx, "broken"); err == nil {
		t.Fatal("failed truncate reported success")
	}
}
