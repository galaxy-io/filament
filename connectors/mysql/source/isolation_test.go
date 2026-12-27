package mysql

import (
	"context"
	"errors"
	"fmt"
	"testing"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
)

type plainInlet struct{ arrowbatch.Inlet }

type reportingInlet struct {
	arrowbatch.Inlet
	failed map[string]error
}

func (r *reportingInlet) FailResource(resource string, err error) {
	if r.failed == nil {
		r.failed = map[string]error{}
	}
	r.failed[resource] = err
}

func TestTableScoped(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"select denied", &mysqldriver.MySQLError{Number: 1142}, true},
		{"column denied", fmt.Errorf("keyset: %w", &mysqldriver.MySQLError{Number: 1143}), true},
		{"no such table", &mysqldriver.MySQLError{Number: 1146}, true},
		{"unknown column", &mysqldriver.MySQLError{Number: 1054}, true},
		{"invalid json", &mysqldriver.MySQLError{Number: 3141}, true},
		{"decode", &tableError{errors.New("column x: bad")}, true},
		{"db denied", &mysqldriver.MySQLError{Number: 1044}, false},
		{"deadlock", &mysqldriver.MySQLError{Number: 1213}, false},
		{"lock wait", &mysqldriver.MySQLError{Number: 1205}, false},
		{"gone away", mysqldriver.ErrInvalidConn, false},
		{"plain", errors.New("boom"), false},
	} {
		if got := tableScoped(tc.err); got != tc.want {
			t.Errorf("%s: tableScoped = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestContain(t *testing.T) {
	ctx := context.Background()
	denied := &mysqldriver.MySQLError{Number: 1142}

	if err := contain(ctx, plainInlet{}, "a", denied); !errors.Is(err, denied) {
		t.Fatalf("strict: contain = %v, want the error", err)
	}

	r := &reportingInlet{}
	if err := contain(ctx, r, "a", denied); err != nil || r.failed["a"] == nil {
		t.Fatalf("isolating: contain = %v, failed = %v", err, r.failed)
	}
	quarantined := &filament.ResourceError{Resource: "b", Err: filament.ErrResourceQuarantined}
	if err := contain(ctx, r, "b", fmt.Errorf("keyset: %w", quarantined)); err != nil || r.failed["b"] != nil {
		t.Fatalf("quarantined: contain = %v, failed = %v", err, r.failed)
	}
	fatal := mysqldriver.ErrInvalidConn
	if err := contain(ctx, r, "c", fatal); !errors.Is(err, fatal) || r.failed["c"] != nil {
		t.Fatalf("fatal: contain = %v, failed = %v", err, r.failed)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := contain(cancelled, r, "d", denied); err == nil || r.failed["d"] != nil {
		t.Fatalf("cancelled: contain = %v, failed = %v", err, r.failed)
	}
}
