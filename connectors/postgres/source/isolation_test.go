package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type failedSavepoint struct {
	pgx.Tx
	failure error
}

func (s failedSavepoint) Begin(context.Context) (pgx.Tx, error) { return s, nil }
func (s failedSavepoint) Rollback(context.Context) error        { return s.failure }

func TestSavepointRecoveryFailureIsFatal(t *testing.T) {
	failure := errors.New("connection lost")
	err := withSavepoint(t.Context(), failedSavepoint{failure: failure}, true, func(querier) error { return &pgconn.PgError{Code: "42501"} })
	if !errors.Is(err, failure) || tableScoped(err) {
		t.Fatalf("rollback failure = %v", err)
	}
}

func TestDroppedSelectedColumnIsTableScoped(t *testing.T) {
	_, err := selectColumns("orders", []column{{name: "id"}}, []string{"id", "dropped"})
	if !tableScoped(err) {
		t.Fatalf("missing selection = %v", err)
	}
}
