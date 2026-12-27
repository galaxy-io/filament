package iceberg

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	iceberg "github.com/apache/iceberg-go"
	icecatalog "github.com/apache/iceberg-go/catalog"
	iceio "github.com/apache/iceberg-go/io"
	icetable "github.com/apache/iceberg-go/table"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/internal/sinkstate"
	"github.com/galaxy-io/filament/rowmodel"
)

// memCatalog is an in-memory Iceberg catalog over the local filesystem. Data
// and manifest files are real; only table metadata lives in memory. It counts
// commits per table so tests can prove a table never reached the catalog.
type memCatalog struct {
	icecatalog.Catalog // unimplemented methods panic

	mu      sync.Mutex
	root    string
	tables  map[string]icetable.Metadata
	commits map[string]int
}

var (
	memCatalogsMu sync.Mutex
	memCatalogs   = map[string]*memCatalog{}
)

func init() {
	icecatalog.Register("filamenttestmem", icecatalog.RegistrarFunc(func(_ context.Context, _ string, props iceberg.Properties) (icecatalog.Catalog, error) {
		memCatalogsMu.Lock()
		defer memCatalogsMu.Unlock()
		cat, ok := memCatalogs[props["uri"]]
		if !ok {
			return nil, fmt.Errorf("no test catalog %q", props["uri"])
		}
		return cat, nil
	}))
}

func newMemCatalog(t *testing.T) (*memCatalog, string) {
	t.Helper()
	cat := &memCatalog{root: t.TempDir(), tables: map[string]icetable.Metadata{}, commits: map[string]int{}}
	memCatalogsMu.Lock()
	memCatalogs[t.Name()] = cat
	memCatalogsMu.Unlock()
	t.Cleanup(func() { memCatalogsMu.Lock(); delete(memCatalogs, t.Name()); memCatalogsMu.Unlock() })
	return cat, t.Name()
}

func key(ident icetable.Identifier) string { return strings.Join(ident, ".") }

func (c *memCatalog) CatalogType() icecatalog.Type { return "filamenttestmem" }

func (c *memCatalog) CreateNamespace(context.Context, icetable.Identifier, iceberg.Properties) error {
	return nil
}

func (c *memCatalog) CreateTable(ctx context.Context, ident icetable.Identifier, schema *iceberg.Schema, opts ...icecatalog.CreateTableOpt) (*icetable.Table, error) {
	var cfg icecatalog.CreateTableCfg
	for _, opt := range opts {
		opt(&cfg)
	}
	location := cfg.Location
	if location == "" {
		location = filepath.Join(c.root, filepath.Join(ident...))
	}
	meta, err := icetable.NewMetadata(schema, iceberg.UnpartitionedSpec, icetable.UnsortedSortOrder, location, cfg.Properties)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if _, ok := c.tables[key(ident)]; ok {
		c.mu.Unlock()
		return nil, icecatalog.ErrTableAlreadyExists
	}
	c.tables[key(ident)] = meta
	c.mu.Unlock()
	return c.LoadTable(ctx, ident)
}

func (c *memCatalog) LoadTable(_ context.Context, ident icetable.Identifier) (*icetable.Table, error) {
	c.mu.Lock()
	meta, ok := c.tables[key(ident)]
	c.mu.Unlock()
	if !ok {
		return nil, icecatalog.ErrNoSuchTable
	}
	fs := func(context.Context) (iceio.IO, error) { return iceio.LocalFS{}, nil }
	return icetable.New(ident, meta, meta.Location()+"/metadata/current.json", fs, c), nil
}

func (c *memCatalog) CommitTable(_ context.Context, ident icetable.Identifier, reqs []icetable.Requirement, updates []icetable.Update) (icetable.Metadata, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	meta, ok := c.tables[key(ident)]
	if !ok {
		return nil, "", icecatalog.ErrNoSuchTable
	}
	for _, req := range reqs {
		if err := req.Validate(meta); err != nil {
			return nil, "", err
		}
	}
	updated, err := icetable.UpdateTableMetadata(meta, updates, "")
	if err != nil {
		return nil, "", err
	}
	c.tables[key(ident)] = updated
	c.commits[key(ident)]++
	return updated, updated.Location() + "/metadata/current.json", nil
}

func (c *memCatalog) ListTables(context.Context, icetable.Identifier) iter.Seq2[icetable.Identifier, error] {
	return func(func(icetable.Identifier, error) bool) {}
}

func (c *memCatalog) commitCount(resource string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.commits[key([]string{defaultNamespace, tableName(resource)})]
}

func (c *memCatalog) addedRecords(t *testing.T, resource string) string {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	snap := c.tables[key([]string{defaultNamespace, tableName(resource)})].CurrentSnapshot()
	if snap == nil || snap.Summary == nil {
		return ""
	}
	return snap.Summary.Properties["added-records"]
}

// openIsolationSink opens a sink on a fresh memory catalog with every
// resource written by the given ingestion type, and begins a write.
func openIsolationSink(t *testing.T, isolate bool, ingestion filament.IngestionType, resources ...string) (*Sink, *memCatalog) {
	t.Helper()
	cat, uri := newMemCatalog(t)
	policies := map[string]filament.WritePolicy{}
	for _, resource := range resources {
		policies[resource] = filament.WritePolicy{Capability: filament.WriteCapabilities(ingestion)[0], Keys: []string{"id"}}
	}
	s := New()
	ctx := context.Background()
	err := s.Open(ctx, filament.RunSpec{
		Run:           "run",
		Sink:          filament.Ref{Connector: "iceberg", Config: map[string]any{"catalog": map[string]any{"provider": "generic", "type": "filamenttestmem", "uri": uri}}},
		WritePolicies: policies,
		Options:       filament.RunOptions{IsolateResourceFailures: isolate},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	schema := rowmodel.Schema{Fields: []rowmodel.Field{{Name: "id", Logical: rowmodel.LogicalInt64, Nullable: true}, {Name: "value", Logical: rowmodel.LogicalString, Nullable: true}}, PrimaryKey: []string{"id"}}
	for _, resource := range resources {
		if err := s.EnsureSchema(ctx, resource, schema); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	return s, cat
}

func isolationBatch(resource string, rows int, second string) *arrowbatch.Batch {
	id := array.NewInt64Builder(memory.DefaultAllocator)
	value := array.NewStringBuilder(memory.DefaultAllocator)
	defer id.Release()
	defer value.Release()
	for i := 0; i < rows; i++ {
		id.Append(int64(i))
		value.Append("v")
	}
	ids, values := id.NewArray(), value.NewArray()
	defer ids.Release()
	defer values.Release()
	record := array.NewRecordBatch(arrow.NewSchema([]arrow.Field{{Name: "id", Type: arrow.PrimitiveTypes.Int64, Nullable: true}, {Name: second, Type: arrow.BinaryTypes.String, Nullable: true}}, nil), []arrow.Array{ids, values}, int64(rows))
	batch := arrowbatch.NewBatch(record, arrowbatch.Operations{})
	batch.Resource = resource
	return batch
}

func apply(s *Sink, resource string, rows int, second string) error {
	batch := isolationBatch(resource, rows, second)
	defer batch.Release()
	_, err := s.Apply(context.Background(), batch, filament.ApplyOptions{Policy: s.policies[resource]})
	return err
}

func TestOpenIsolatesOnlyWhenTheRunAsks(t *testing.T) {
	for _, isolate := range []bool{false, true} {
		t.Run(fmt.Sprint(isolate), func(t *testing.T) {
			s, _ := openIsolationSink(t, isolate, filament.IngestionFullAppend, "a")
			if s.IsolatesResources() != isolate {
				t.Fatalf("IsolatesResources = %v, want %v", s.IsolatesResources(), isolate)
			}
		})
	}
}

func TestIsolatedApplyFailureCommitsOnlyHealthyTables(t *testing.T) {
	// Replace is the strictest case: an aborted replace table that reached
	// the commit would be overwritten with an empty snapshot.
	for _, ingestion := range []filament.IngestionType{filament.IngestionFullReplace, filament.IngestionFullAppend} {
		t.Run(string(ingestion), func(t *testing.T) {
			s, cat := openIsolationSink(t, true, ingestion, "a", "b")
			if err := apply(s, "a", 3, "value"); err != nil {
				t.Fatal(err)
			}
			err := apply(s, "a", 1, "unexpected")
			var scoped *filament.ResourceError
			if !errors.As(err, &scoped) || scoped.Resource != "a" {
				t.Fatalf("Apply error = %v, want a *filament.ResourceError for a", err)
			}
			if err := apply(s, "a", 1, "value"); !errors.As(err, &scoped) {
				t.Fatalf("failed table accepted another Apply: %v", err)
			}
			if err := apply(s, "b", 4, "value"); err != nil {
				t.Fatal(err)
			}
			if err := s.AbortResource(context.Background(), "a"); err != nil {
				t.Fatal(err)
			}
			if err := s.Commit(context.Background()); err != nil {
				t.Fatal(err)
			}
			if n := cat.commitCount("a"); n != 0 {
				t.Fatalf("aborted table reached the catalog %d times", n)
			}
			if n := cat.commitCount("b"); n != 1 {
				t.Fatalf("b committed %d times, want 1", n)
			}
			if got := cat.addedRecords(t, "b"); got != "4" {
				t.Fatalf("b added-records = %q, want 4", got)
			}
		})
	}
}

func TestFailedTableThatWasNotAbortedFailsCommit(t *testing.T) {
	s, cat := openIsolationSink(t, true, filament.IngestionFullAppend, "a", "b")
	if err := apply(s, "b", 2, "value"); err != nil {
		t.Fatal(err)
	}
	if err := apply(s, "a", 1, "value"); err != nil {
		t.Fatal(err)
	}
	if err := apply(s, "a", 1, "unexpected"); err == nil {
		t.Fatal("expected a resource failure")
	}
	if err := s.Commit(context.Background()); err == nil {
		t.Fatal("Commit succeeded while a failed table was never aborted")
	}
	if cat.commitCount("a")+cat.commitCount("b") != 0 {
		t.Fatal("catalog was written before the commit was refused")
	}
}

func TestStrictApplyFailureStillPoisonsSession(t *testing.T) {
	s, cat := openIsolationSink(t, false, filament.IngestionFullAppend, "a", "b")
	if err := apply(s, "a", 1, "value"); err != nil {
		t.Fatal(err)
	}
	err := apply(s, "a", 1, "unexpected")
	var scoped *filament.ResourceError
	if err == nil || errors.As(err, &scoped) {
		t.Fatalf("strict Apply error = %v, want a plain session failure", err)
	}
	if err := apply(s, "b", 1, "value"); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("poisoned session accepted another table: %v", err)
	}
	if err := s.Commit(context.Background()); err == nil {
		t.Fatal("poisoned session committed")
	}
	if err := s.AbortResource(context.Background(), "a"); !errors.Is(err, sinkstate.ErrState) {
		t.Fatalf("strict AbortResource = %v, want a state error", err)
	}
	if cat.commitCount("a")+cat.commitCount("b") != 0 {
		t.Fatal("poisoned session reached the catalog")
	}
}

func TestAbortResourceRefusesUncertainState(t *testing.T) {
	t.Run("session failed", func(t *testing.T) {
		s, _ := openIsolationSink(t, true, filament.IngestionFullAppend, "a")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		batch := isolationBatch("a", 1, "value")
		defer batch.Release()
		if _, err := s.Apply(ctx, batch, filament.ApplyOptions{Policy: s.policies["a"]}); err == nil {
			t.Fatal("cancelled Apply succeeded")
		}
		if err := s.AbortResource(context.Background(), "a"); err == nil {
			t.Fatal("AbortResource reported a clean abort on a failed session")
		}
	})
	t.Run("already committed", func(t *testing.T) {
		s, _ := openIsolationSink(t, true, filament.IngestionFullAppend, "a")
		s.active.committed["a"] = true // as if a commit had published it and then failed on another table
		if err := s.AbortResource(context.Background(), "a"); err == nil {
			t.Fatal("AbortResource discarded a table already committed to the catalog")
		}
	})
}

func TestRejectedFirstBatchPreventsPublication(t *testing.T) {
	s, cat := openIsolationSink(t, true, filament.IngestionFullAppend, "a", "b")
	if err := apply(s, "b", 2, "value"); err != nil {
		t.Fatal(err)
	}
	batch := isolationBatch("a", 1, "value")
	defer batch.Release()
	policy := s.policies["a"]
	policy.Capability.AcceptsOps = []rowmodel.Operation{rowmodel.OpDelete}
	_, err := s.Apply(t.Context(), batch, filament.ApplyOptions{Policy: policy})
	var scoped *filament.ResourceError
	if !errors.As(err, &scoped) || s.active.buf["a"] != nil {
		t.Fatalf("expected policy rejection before buffering: %v", err)
	}
	if err := s.Commit(t.Context()); err == nil || cat.commitCount("b") != 0 {
		t.Fatalf("published despite unhandled rejection: %v", err)
	}
}
