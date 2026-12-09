//go:build integration

package cdcsuite

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/table"
	_ "modernc.org/sqlite" // database/sql driver for the local Iceberg catalog

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	icebergsink "github.com/galaxy-io/filament/connectors/iceberg/sink"
)

// store is a destination that outlives the sink sessions that write it, as a
// table outlives the workers that load it.
type store interface {
	// open starts a sink session over tables of the given schemas.
	open(ctx context.Context, schemas map[string]filament.RecordSchema) (filament.Sink, error)
	begin(ctx context.Context) error
	commit(ctx context.Context) error
	// close ends the session and drops an epoch that did not commit.
	close(ctx context.Context) error
	// rows reads a committed table as id to value. A key held twice is an
	// error.
	rows(ctx context.Context, table string) (map[string]string, error)
	// retains says a baseline cannot empty the store's tables.
	retains() bool
}

// destinations are the stores every scenario runs against.
var destinations = []struct {
	name string
	open func(t *testing.T) store
}{
	{"emptied", func(*testing.T) store { return newMemory(false) }},
	{"retained", func(*testing.T) store { return newMemory(true) }},
	{"iceberg-mor", func(t *testing.T) store { return newIceberg(t, table.WriteModeMergeOnRead) }},
	{"iceberg-cow", func(t *testing.T) store { return newIceberg(t, table.WriteModeCopyOnWrite) }},
}

// columns finds a suite table's id and value columns.
func columns(schema *arrow.Schema) (id, value int, err error) {
	ids, values := schema.FieldIndices("id"), schema.FieldIndices("value")
	if len(ids) != 1 || len(values) != 1 {
		return 0, 0, fmt.Errorf("columns %v, want one id and one value", schema)
	}
	return ids[0], values[0], nil
}

// memory holds keyed tables and commits them by epoch. It lands baselines as
// the Iceberg sink does, and flags a row marked as a new key that it already
// holds, which an appending sink would duplicate.
type memory struct {
	filament.Sink
	keep      bool
	committed memoryState
	staged    memoryState
	emptied   map[string]bool
	truncates int
}

type memoryState struct {
	tables     map[string]map[string]string
	landings   map[string]bool
	duplicates []string
}

func (s memoryState) clone() memoryState {
	c := memoryState{tables: map[string]map[string]string{}, landings: maps.Clone(s.landings), duplicates: append([]string(nil), s.duplicates...)}
	for name, rows := range s.tables {
		c.tables[name] = maps.Clone(rows)
	}
	return c
}

func newMemory(keep bool) *memory {
	return &memory{keep: keep, committed: memoryState{tables: map[string]map[string]string{}, landings: map[string]bool{}}}
}

// merging hides the store's Truncate, as a sink that cannot empty a table.
type merging struct {
	filament.Sink
	dst *memory
}

func (merging) Spec() filament.SinkSpec { return filament.SinkSpec{} }

func (m merging) Apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	return m.dst.Apply(ctx, b, opts)
}

func (*memory) Spec() filament.SinkSpec { return filament.SinkSpec{} }

func (m *memory) open(context.Context, map[string]filament.RecordSchema) (filament.Sink, error) {
	if m.keep {
		return merging{dst: m}, nil
	}
	return m, nil
}

func (m *memory) begin(context.Context) error {
	m.staged, m.emptied = m.committed.clone(), map[string]bool{}
	return nil
}

func (m *memory) commit(context.Context) error {
	m.committed = m.staged
	m.truncates += len(m.emptied)
	return nil
}

func (m *memory) close(context.Context) error { return nil }
func (m *memory) retains() bool               { return m.keep }

func (m *memory) rows(_ context.Context, table string) (map[string]string, error) {
	if len(m.committed.duplicates) > 0 {
		return nil, fmt.Errorf("known new keys already held: %v", m.committed.duplicates)
	}
	return m.committed.tables[table], nil
}

func (m *memory) Truncate(_ context.Context, resource string) error {
	m.staged.tables[resource] = map[string]string{}
	m.emptied[resource] = true
	return nil
}

func (m *memory) Apply(_ context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	receipt := filament.WriteReceipt{URI: "test://cdcsuite", Rows: b.NumRows(), Bytes: b.Bytes(), WriteCRC: b.IntegrityCRC()}
	if opts.KnownNewKeys && m.committed.landings[opts.Landing] && !m.emptied[b.Resource] {
		return receipt, nil
	}
	if opts.KnownNewKeys && !m.emptied[b.Resource] {
		m.staged.landings[opts.Landing] = true
	}
	rows := m.staged.tables[b.Resource]
	if rows == nil {
		rows = map[string]string{}
		m.staged.tables[b.Resource] = rows
	}
	idCol, valueCol, err := columns(b.Rows().Schema())
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	for i := range int(b.NumRows()) {
		id := b.Rows().Column(idCol).ValueStr(i)
		if _, held := rows[id]; held && opts.KnownNewKeys {
			m.staged.duplicates = append(m.staged.duplicates, id)
		}
		if ops := b.Operations(); ops.Len() > 0 && ops.At(i) == filament.OpDelete {
			delete(rows, id)
			continue
		}
		rows[id] = b.Rows().Column(valueCol).ValueStr(i)
	}
	return receipt, nil
}

// icebergStore is the real Iceberg sink over a local SQLite catalog and a file
// warehouse.
type icebergStore struct {
	config        map[string]any
	uri, location string
	sink          *icebergsink.Sink
}

func newIceberg(t *testing.T, mode string) *icebergStore {
	t.Helper()
	dir := t.TempDir()
	s := &icebergStore{
		uri:      "file:" + filepath.Join(dir, "catalog.db") + "?_pragma=busy_timeout(10000)",
		location: "file://" + filepath.Join(dir, "warehouse"),
	}
	s.config = map[string]any{
		"namespace": "test", "update_mode": mode,
		"catalog": map[string]any{
			"provider": "generic", "type": "sql", "uri": s.uri, "warehouse": s.location,
			"properties": map[string]any{"sql.driver": "sqlite", "sql.dialect": "sqlite", "init_catalog_tables": "true"},
		},
	}
	return s
}

func (s *icebergStore) open(ctx context.Context, schemas map[string]filament.RecordSchema) (filament.Sink, error) {
	policies := map[string]filament.WritePolicy{}
	var resources []string
	for resource, schema := range schemas {
		policy := filament.WritePolicyForIngestion(filament.IngestionCDCMerge)
		policy.Resource, policy.Keys = resource, schema.PrimaryKey
		policies[resource] = policy
		resources = append(resources, resource)
	}
	s.sink = icebergsink.New()
	if err := s.sink.Open(ctx, filament.RunSpec{
		Run: "cdcsuite", StartedAt: time.Now(), Resources: resources, WritePolicies: policies,
		Sink: filament.Ref{Connector: "iceberg", Config: s.config},
	}); err != nil {
		return nil, errors.Join(err, s.sink.Close(ctx))
	}
	for resource, schema := range schemas {
		if err := s.sink.EnsureSchema(ctx, resource, schema); err != nil {
			return nil, errors.Join(err, s.sink.Close(ctx))
		}
	}
	return s.sink, nil
}

func (s *icebergStore) begin(ctx context.Context) error  { return s.sink.Begin(ctx) }
func (s *icebergStore) commit(ctx context.Context) error { return s.sink.Commit(ctx) }
func (s *icebergStore) close(ctx context.Context) error  { return s.sink.Close(ctx) }
func (s *icebergStore) retains() bool                    { return false }

func (s *icebergStore) rows(ctx context.Context, resource string) (_ map[string]string, result error) {
	cat, err := catalog.Load(ctx, "iceberg", iceberg.Properties{
		"type": "sql", "uri": s.uri, "warehouse": s.location, "sql.driver": "sqlite", "sql.dialect": "sqlite",
	})
	if err != nil {
		return nil, err
	}
	if c, ok := cat.(interface{ Close() error }); ok {
		defer func() { result = errors.Join(result, c.Close()) }()
	}
	tbl, err := cat.LoadTable(ctx, table.Identifier{"test", resource})
	if err != nil {
		return nil, err
	}
	schema, records, err := tbl.Scan().ToArrowRecords(ctx)
	if err != nil {
		return nil, err
	}
	idCol, valueCol, err := columns(schema)
	if err != nil {
		return nil, err
	}
	got := map[string]string{}
	var duplicates []string
	for rec, err := range records {
		if err != nil {
			return nil, err
		}
		for i := range int(rec.NumRows()) {
			id := rec.Column(idCol).ValueStr(i)
			if _, held := got[id]; held {
				duplicates = append(duplicates, id)
			}
			got[id] = rec.Column(valueCol).ValueStr(i)
		}
		rec.Release()
	}
	if len(duplicates) > 0 {
		return nil, fmt.Errorf("%d keys held twice: %v", len(duplicates), duplicates[:min(20, len(duplicates))])
	}
	return got, nil
}
