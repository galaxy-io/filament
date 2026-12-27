package clickhouse

import (
	"context"
	"errors"
	"fmt"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	chproto "github.com/ClickHouse/clickhouse-go/v2/lib/proto"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/internal/sinkstate"
)

var _ filament.ResourceIsolatingSink = (*Sink)(nil)

// IsolatesResources reports whether this session contains a failed resource.
// Every Apply is its own INSERT into a table owned by one resource: a
// run-scoped stage for replace, the live table for append and upsert. Nothing
// is shared across resources until Commit promotes each stage on its own.
func (s *Sink) IsolatesResources() bool { return s.isolate }

// Begin admits the single write and, under isolation, opens the lifecycle
// that tracks failed resources.
func (s *Sink) Begin(ctx context.Context) error {
	if err := s.SingleWrite.Begin(ctx); err != nil {
		return err
	}
	if s.isolate {
		return s.lifecycle.MarkBegun()
	}
	return nil
}

// AbortResource discards what a failed resource can still lose, exactly as a
// whole-run Abort would for it: a replace stage is dropped so Commit never
// promotes it. Append and upsert inserts were durable on Apply and stay.
func (s *Sink) AbortResource(ctx context.Context, resource string) error {
	if !s.isolate || s.conn == nil {
		return sinkstate.ErrState
	}
	_ = s.lifecycle.FailResource(resource, sinkstate.ErrState)
	tbl := s.tables[resource]
	if tbl == nil {
		_, known := s.policies[resource]
		_, fallback := s.policies[""]
		if !known && !fallback {
			// A name this session never saw may be a resource the engine
			// knows under another label, so its stage cannot be located.
			return fmt.Errorf("clickhouse sink: abort unknown resource %q", resource)
		}
		return nil // no schema ensured, so nothing was staged
	}
	if tbl.stage == "" {
		return nil
	}
	if err := s.conn.Exec(ctx, "DROP TABLE IF EXISTS "+tbl.writeTo); err != nil {
		return fmt.Errorf("clickhouse sink: drop stage for %q: %w", tbl.name, err)
	}
	return nil
}

func (s *Sink) skipCommit(resource string) bool {
	return s.isolate && s.lifecycle.ResourceFailure(resource) != nil
}

// tableScopedCodes are ClickHouse exception codes that concern only the
// table an INSERT targets: a missing table or column, a value the column
// rejects, a violated constraint, or a missing grant on that table.
var tableScopedCodes = map[int32]bool{
	6:   true, // CANNOT_PARSE_TEXT
	10:  true, // NOT_FOUND_COLUMN_IN_BLOCK
	16:  true, // NO_SUCH_COLUMN_IN_TABLE
	20:  true, // NUMBER_OF_COLUMNS_DOESNT_MATCH
	27:  true, // CANNOT_PARSE_INPUT_ASSERTION_FAILED
	38:  true, // CANNOT_PARSE_DATE
	41:  true, // CANNOT_PARSE_DATETIME
	47:  true, // UNKNOWN_IDENTIFIER
	53:  true, // TYPE_MISMATCH
	60:  true, // UNKNOWN_TABLE
	69:  true, // ARGUMENT_OUT_OF_BOUND
	70:  true, // CANNOT_CONVERT_TYPE
	72:  true, // CANNOT_PARSE_NUMBER
	321: true, // VALUE_IS_OUT_OF_RANGE_OF_DATA_TYPE
	349: true, // CANNOT_INSERT_NULL_IN_ORDINARY_COLUMN
	469: true, // VIOLATED_CONSTRAINT
	497: true, // ACCESS_DENIED
}

// tableScopedWrite reports whether a failed write concerns only its table: a
// server exception with a table-scoped code, or a value the driver could not
// encode into one column of the batch. Connection, authentication, memory,
// quota and every unrecognized failure end the session.
func tableScopedWrite(err error) bool {
	var exception *ch.Exception
	if errors.As(err, &exception) {
		return tableScopedCodes[exception.Code]
	}
	var block *chproto.BlockError
	return errors.As(err, &block) && block.Op == "AppendRow"
}

// settleApply records a failed Apply. Under isolation a table-scoped failure
// blocks that resource only and is returned as a *filament.ResourceError;
// every other failure poisons the session.
func (s *Sink) settleApply(resource string, err error) error {
	if err == nil {
		return nil
	}
	var scoped *filament.ResourceError
	if errors.As(err, &scoped) || tableScopedWrite(err) {
		return s.lifecycle.FailResource(resource, err)
	}
	s.lifecycle.Fail(err)
	return err
}
