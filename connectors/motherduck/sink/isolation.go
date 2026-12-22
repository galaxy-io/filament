package motherduck

import (
	"context"
	"errors"
	"fmt"
	"strings"

	duckdb "github.com/marcboeker/go-duckdb/v2"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/internal/sinkstate"
)

var _ filament.ResourceIsolatingSink = (*Sink)(nil)

// IsolatesResources reports whether this session contains a failed resource.
// Pooled connections are shared, but each Apply flushes its appender in its
// own autocommit, every appender belongs to one resource, and replace and
// upsert stage into a run-scoped table per resource that Commit promotes in
// its own transaction. A failed flush leaves its connection usable.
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
// whole-run Abort would for it: its appenders are closed on every connection
// and its replace or upsert stage is dropped, so Commit neither promotes nor
// merges it. Appended rows were durable on Apply and stay.
func (s *Sink) AbortResource(ctx context.Context, resource string) error {
	if !s.isolate || s.db == nil {
		return sinkstate.ErrState
	}
	_ = s.lifecycle.FailResource(resource, sinkstate.ErrState)
	var first error
	if err := s.closeAppendersFor(resource); err != nil {
		first = fmt.Errorf("%s sink: close appenders for %q: %w", s.Name(), resource, err)
	}
	s.tablesMu.RLock()
	tbl := s.tables[resource]
	s.tablesMu.RUnlock()
	if tbl == nil {
		_, known := s.policies[resource]
		_, fallback := s.policies[""]
		if !known && !fallback {
			// A name this session never saw may be a resource the engine
			// knows under another label, so its stage cannot be located.
			return errors.Join(first, fmt.Errorf("%s sink: abort unknown resource %q", s.Name(), resource))
		}
		return first // no schema ensured, so nothing was staged
	}
	if tbl.stage == "" {
		return first
	}
	conn, err := s.take(ctx)
	if err != nil {
		return errors.Join(first, err)
	}
	defer s.put(conn)
	if err := conn.exec(ctx, "DROP TABLE IF EXISTS "+tbl.writeTo); err != nil {
		return errors.Join(first, fmt.Errorf("%s sink: drop stage for %q: %w", s.Name(), tbl.name, err))
	}
	return first
}

// closeAppendersFor closes one resource's appenders on every connection.
// Lifecycle calls are serialized with Apply, so no connection is borrowed.
func (s *Sink) closeAppendersFor(resource string) error {
	var first error
	for _, conn := range s.connections {
		if appender := conn.appenders[resource]; appender != nil {
			if err := appender.Close(); err != nil && first == nil {
				first = err
			}
			delete(conn.appenders, resource)
		}
	}
	return first
}

func (s *Sink) skipCommit(resource string) bool {
	return s.isolate && s.lifecycle.ResourceFailure(resource) != nil
}

// missingColumnError reports a source column the destination table lacks.
type missingColumnError struct{ column string }

func (e *missingColumnError) Error() string {
	return fmt.Sprintf("column %q is missing from the destination", e.column)
}

// tableScopedTypes are DuckDB error types that concern only the table a
// write targets: a value the column rejects or a violated constraint.
var tableScopedTypes = map[duckdb.ErrorType]bool{
	duckdb.ErrorTypeConstraint:   true,
	duckdb.ErrorTypeConversion:   true,
	duckdb.ErrorTypeOutOfRange:   true,
	duckdb.ErrorTypeMismatchType: true,
	duckdb.ErrorTypeDecimal:      true,
}

// The driver flattens appender failures into text, so they are matched by
// the operation and then by what DuckDB reports. Only the forms listed here
// are table-scoped; any other text, including a reworded one, ends the session.
const (
	appendRowFailure = "could not append row: "
	flushFailure     = "could not flush appender: "
	createFailure    = "could not create appender: "
	appendRejected   = "Failed to append: "
)

var (
	// rowConversionPrefixes are the driver's own refusals of one value.
	rowConversionPrefixes = []string{"cast error: ", "conversion error: ", "invalid input: "}
	// tableScopedPrefixes are DuckDB error types a submitted chunk may carry.
	tableScopedPrefixes = []string{"Constraint Error: ", "Conversion Error: ", "Out of Range Error: ", "Mismatch Type Error: ", "Decimal Error: "}
	// rejectedRowPhrases are the constraint failures DuckDB reports, without a
	// type, when a flushed row violates its table.
	rejectedRowPhrases = []string{"NOT NULL constraint failed", "CHECK constraint failed", "violates primary key constraint", "violates unique constraint"}
)

// tableScopedWrite reports whether a failed write concerns only its table: a
// destination missing a column or the table itself, a value its column
// rejects, or a violated constraint. Connection, permission, transaction,
// IO, memory and every unrecognized failure end the session.
func tableScopedWrite(err error) bool {
	var missing *missingColumnError
	if errors.As(err, &missing) {
		return true
	}
	var duck *duckdb.Error
	if errors.As(err, &duck) {
		return tableScopedTypes[duck.Type]
	}
	msg := err.Error()
	if rest, ok := after(msg, appendRowFailure); ok {
		// AppendRow can submit a full chunk before the explicit flush.
		return hasAnyPrefix(rest, rowConversionPrefixes) || chunkRejected(rest)
	}
	if rest, ok := after(msg, flushFailure); ok {
		return chunkRejected(rest)
	}
	if rest, ok := after(msg, createFailure); ok {
		// The destination table was dropped after EnsureSchema created it.
		return strings.HasPrefix(rest, `Table "`) && strings.HasSuffix(rest, `" could not be found`)
	}
	return false
}

func chunkRejected(rest string) bool {
	if rejected, ok := strings.CutPrefix(rest, appendRejected); ok {
		return hasAnyPrefix(rejected, tableScopedPrefixes) || containsAny(rejected, rejectedRowPhrases)
	}
	return hasAnyPrefix(rest, tableScopedPrefixes)
}

func after(msg, marker string) (string, bool) {
	i := strings.Index(msg, marker)
	if i < 0 {
		return "", false
	}
	return msg[i+len(marker):], true
}

func containsAny(s string, phrases []string) bool {
	for _, phrase := range phrases {
		if strings.Contains(s, phrase) {
			return true
		}
	}
	return false
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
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
