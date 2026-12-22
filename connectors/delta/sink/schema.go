package delta

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/connectors/delta/internal/deltalog"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/version"
)

func newTxnID() string { return uuid.NewString() }

func engineInfo() string { return "Filament/" + version.Version }

// EnsureSchema creates the resource's table if absent, or adds the columns it
// lacks. Evolution is add-only: type and nullability changes and dropped
// columns are never applied. Every column the sink adds is nullable.
func (s *Sink) EnsureSchema(ctx context.Context, resource string, schema rowmodel.Schema) error {
	s.mu.Lock()
	st, logStore, t := s.store, s.logStore, s.tables[resource]
	s.mu.Unlock()
	if st == nil {
		return errorf("EnsureSchema called before Open")
	}
	if err := checkSegment(resource); err != nil {
		return errorf("resource %q: %w", resource, err)
	}
	columns, err := newColumns(schema)
	if err != nil {
		return errorf("%s: %w", resource, err)
	}
	if t == nil {
		t = &table{log: deltalog.NewTable(logStore, s.tableRoot(resource))}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.mode = s.writeModeFor(resource)
	t.primaryKey = slices.Clone(schema.PrimaryKey)
	if t.snap == nil {
		if t.snap, err = t.log.Load(ctx); err != nil {
			return errorf("%s: read table: %w", resource, err)
		}
		// The session reads the table here, once. A later call and a retry
		// keep that reading, so a replace still fails on commits another
		// writer made since, and only this sink's commits move it.
		t.seen = t.snap.Version
	}
	for attempt := 0; ; attempt++ {
		if _, err := t.log.Update(ctx, t.snap); err != nil {
			return errorf("%s: read table: %w", resource, err)
		}
		read := t.snap.Version
		// A commit is read back on the next pass, and a lost race is tried
		// again against the winner's table.
		committed, err := prepareTable(ctx, t, schema, columns)
		if err == nil && committed && t.seen == read {
			t.seen = read + 1
		}
		if err == nil && !committed {
			break
		}
		if err != nil && !errors.Is(err, deltalog.ErrConflict) {
			return errorf("%s: %w", resource, err)
		}
		if attempt == commitRetries {
			if err != nil {
				return errorf("%s: %w", resource, cmp.Or(err, errors.New("the table kept changing")))
			}
			// The last try committed. Read it back instead of failing a
			// table that now holds the columns.
			if _, err := t.log.Update(ctx, t.snap); err != nil {
				return errorf("%s: read table: %w", resource, err)
			}
			break
		}
	}
	s.mu.Lock()
	s.tables[resource] = t
	s.mu.Unlock()
	return nil
}

// newColumns is the column each schema field gets in a new table, checking
// that a table without column mapping can hold its name.
func newColumns(schema rowmodel.Schema) ([]deltalog.SchemaField, error) {
	if len(schema.Fields) == 0 {
		return nil, fmt.Errorf("the schema has no columns")
	}
	seen := make(map[string]string, len(schema.Fields))
	out := make([]deltalog.SchemaField, len(schema.Fields))
	for i, f := range schema.Fields {
		if err := deltalog.CheckColumnName(f.Name); err != nil {
			return nil, err
		}
		key := strings.ToLower(f.Name)
		if other, dup := seen[key]; dup {
			return nil, fmt.Errorf("columns %q and %q differ only in case, and Delta column names ignore case", other, f.Name)
		}
		seen[key] = f.Name
		out[i] = deltalog.Column(f.Name, deltaType(f))
	}
	return out, nil
}

// prepareTable makes the table hold schema: it creates the table, or adds
// the columns it lacks, in one commit. It reports whether it committed.
func prepareTable(ctx context.Context, t *table, schema rowmodel.Schema, columns []deltalog.SchemaField) (bool, error) {
	txnID := newTxnID()
	if !t.snap.Exists() {
		return true, t.log.Commit(ctx, 0, createActions(columns, txnID))
	}
	if err := t.snap.CheckWritable(t.mode == writeReplace); err != nil {
		return false, err
	}
	var missing []deltalog.SchemaField
	for i, f := range schema.Fields {
		col, ok := t.snap.Schema.Field(f.Name)
		if !ok {
			missing = append(missing, columns[i])
			continue
		}
		want, err := columnType(col)
		if err != nil {
			return false, err
		}
		if !canCast(arrowbatch.Type(f), want) {
			name, _ := col.Primitive()
			return false, fmt.Errorf("column %q is %s in the table, and the source's %s values cannot be written to it", col.Name, name, f.Logical)
		}
	}
	if len(missing) == 0 {
		return false, nil
	}
	meta := t.snap.Metadata
	meta.SchemaString = deltalog.NewSchema(append(slices.Clone(t.snap.Schema.Fields), missing...)...).String()
	if meta.PartitionColumns == nil {
		meta.PartitionColumns = []string{}
	}
	if meta.Configuration == nil {
		meta.Configuration = map[string]string{}
	}
	if meta.Format.Options == nil {
		meta.Format.Options = map[string]string{}
	}
	names := make([]string, len(missing))
	for i, f := range missing {
		names[i] = f.Name
	}
	actions := []deltalog.Action{
		{CommitInfo: &deltalog.CommitInfo{
			Timestamp:           time.Now().UnixMilli(),
			Operation:           "ADD COLUMNS",
			OperationParameters: map[string]string{"columns": strings.Join(names, ", ")},
			EngineInfo:          engineInfo(),
			TxnID:               txnID,
		}},
		{MetaData: &meta},
	}
	return true, t.log.Commit(ctx, t.snap.Version+1, actions)
}

// createActions is version 0 of a new table.
func createActions(columns []deltalog.SchemaField, txnID string) []deltalog.Action {
	now := time.Now().UnixMilli()
	protocol := deltalog.NewProtocol()
	return []deltalog.Action{
		{CommitInfo: &deltalog.CommitInfo{
			Timestamp:           now,
			Operation:           "CREATE TABLE",
			OperationParameters: map[string]string{"partitionBy": "[]", "properties": "{}"},
			EngineInfo:          engineInfo(),
			TxnID:               txnID,
		}},
		{Protocol: &protocol},
		{MetaData: &deltalog.Metadata{
			ID:               uuid.NewString(),
			Format:           deltalog.Format{Provider: "parquet", Options: map[string]string{}},
			SchemaString:     deltalog.NewSchema(columns...).String(),
			PartitionColumns: []string{},
			Configuration:    map[string]string{},
			CreatedTime:      &now,
		}},
	}
}
