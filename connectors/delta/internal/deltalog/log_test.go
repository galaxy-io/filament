package deltalog

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
)

// memStore is a Store in memory. putErr, when set, decides what a
// PutIfAbsent does instead: it may store the data and still fail.
type memStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	putErr  func(key string, data []byte, objects map[string][]byte) error
}

func newMemStore() *memStore { return &memStore{objects: map[string][]byte{}} }

func (m *memStore) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[key]
	if !ok {
		return nil, fmt.Errorf("%s: %w", key, ErrNotFound)
	}
	return slices.Clone(data), nil
}

func (m *memStore) List(_ context.Context, prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var keys []string
	for key := range m.objects {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	return keys, nil
}

func (m *memStore) PutIfAbsent(_ context.Context, key string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.putErr != nil {
		return m.putErr(key, data, m.objects)
	}
	if _, ok := m.objects[key]; ok {
		return fmt.Errorf("%s: %w", key, ErrExists)
	}
	m.objects[key] = slices.Clone(data)
	return nil
}

func createTable(t *testing.T, tbl *Table, fields ...SchemaField) {
	t.Helper()
	protocol := NewProtocol()
	actions := []Action{
		{CommitInfo: &CommitInfo{Operation: "CREATE TABLE", TxnID: "create"}},
		{Protocol: &protocol},
		{MetaData: &Metadata{
			ID:               "table-id",
			Format:           Format{Provider: "parquet", Options: map[string]string{}},
			SchemaString:     NewSchema(fields...).String(),
			PartitionColumns: []string{},
			Configuration:    map[string]string{},
		}},
	}
	if err := tbl.Commit(context.Background(), 0, actions); err != nil {
		t.Fatal(err)
	}
}

func addFiles(paths ...string) []Action {
	actions := []Action{{CommitInfo: &CommitInfo{Operation: "WRITE", TxnID: strings.Join(paths, ",")}}}
	for _, p := range paths {
		actions = append(actions, Action{Add: &Add{Path: p, PartitionValues: map[string]*string{}, Size: 10, DataChange: true, Stats: Stats(3)}})
	}
	return actions
}

func filePaths(s *Snapshot) []string {
	var out []string
	for _, f := range s.Files() {
		out = append(out, f.Path)
	}
	return out
}

func TestLoadReplaysCommits(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	tbl := NewTable(store, "lake/orders")
	createTable(t, tbl, Column("id", "long"), Column("name", "string"))
	if err := tbl.Commit(ctx, 1, addFiles("a.parquet", "b.parquet")); err != nil {
		t.Fatal(err)
	}
	snap, err := tbl.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	remove := RemoveFor(snap.Files()[0], 99)
	replace := append(addFiles("c.parquet"), Action{Remove: &remove})
	if err := tbl.Commit(ctx, 2, replace); err != nil {
		t.Fatal(err)
	}

	snap, err = tbl.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Version != 2 {
		t.Fatalf("version = %d, want 2", snap.Version)
	}
	if got := filePaths(snap); !slices.Equal(got, []string{"b.parquet", "c.parquet"}) {
		t.Fatalf("files = %v", got)
	}
	if f, ok := snap.Schema.Field("NAME"); !ok || f.Name != "name" {
		t.Fatalf("schema field lookup ignores case: %+v %v", f, ok)
	}
	if _, ok := store.objects["lake/orders/_delta_log/00000000000000000002.json"]; !ok {
		t.Fatalf("commit keys = %v", slices.Sorted(maps.Keys(store.objects)))
	}
}

func TestLoadEmptyLogIsNoTable(t *testing.T) {
	snap, err := NewTable(newMemStore(), "t").Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Exists() || snap.Version != -1 {
		t.Fatalf("snapshot = %+v", snap)
	}
}

func TestUpdateReadsNewerCommits(t *testing.T) {
	ctx := context.Background()
	tbl := NewTable(newMemStore(), "t")
	createTable(t, tbl, Column("id", "long"))
	snap, err := tbl.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for v := int64(1); v <= 3; v++ {
		if err := tbl.Commit(ctx, v, addFiles(fmt.Sprintf("%d.parquet", v))); err != nil {
			t.Fatal(err)
		}
	}
	commits, err := tbl.Update(ctx, snap)
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != 3 || snap.Version != 3 || len(snap.Files()) != 3 {
		t.Fatalf("commits %d, version %d, files %v", len(commits), snap.Version, filePaths(snap))
	}
	if commits, err := tbl.Update(ctx, snap); err != nil || len(commits) != 0 {
		t.Fatalf("second update = %d commits, %v", len(commits), err)
	}
}

func TestUpdateRefusesVersionsCleanedUpUnderIt(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	tbl := NewTable(store, "t")
	createTable(t, tbl, Column("id", "long"))
	snap, err := tbl.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for v := int64(1); v <= 3; v++ {
		if err := tbl.Commit(ctx, v, addFiles(fmt.Sprintf("%d.parquet", v))); err != nil {
			t.Fatal(err)
		}
	}
	// A checkpoint that is behind the log end leaves Update alone.
	store.objects["t/_delta_log/_last_checkpoint"] = []byte(`{"version":2,"size":3}`)
	if _, err := tbl.Update(ctx, snap); err != nil || snap.Version != 3 {
		t.Fatalf("version %d, err %v", snap.Version, err)
	}
	// Another engine checkpoints at 5 and cleans up 4 and 5 while this
	// snapshot is still at 3.
	for v := int64(4); v <= 6; v++ {
		if err := tbl.Commit(ctx, v, addFiles(fmt.Sprintf("%d.parquet", v))); err != nil {
			t.Fatal(err)
		}
	}
	delete(store.objects, "t/_delta_log/00000000000000000004.json")
	delete(store.objects, "t/_delta_log/00000000000000000005.json")
	store.objects["t/_delta_log/_last_checkpoint"] = []byte(`{"version":5,"size":6}`)
	if _, err := tbl.Update(ctx, snap); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported instead of treating version 4 as the log end", err)
	}
}

// onGetStore runs before once, ahead of the first read of key.
type onGetStore struct {
	*memStore
	key    string
	before func()
}

func (s *onGetStore) Get(ctx context.Context, key string) ([]byte, error) {
	if key == s.key && s.before != nil {
		before := s.before
		s.before = nil
		before()
	}
	return s.memStore.Get(ctx, key)
}

func TestUpdateReadsAVersionCommittedWhileCheckingForCleanup(t *testing.T) {
	ctx := context.Background()
	mem := newMemStore()
	writer := NewTable(mem, "t")
	createTable(t, writer, Column("id", "long"))
	store := &onGetStore{memStore: mem, key: "t/_delta_log/_last_checkpoint"}
	tbl := NewTable(store, "t")
	snap, err := tbl.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Another writer commits version 1 and checkpoints at it between the
	// read that found no version 1 and the read of _last_checkpoint.
	store.before = func() {
		if err := writer.Commit(ctx, 1, addFiles("1.parquet")); err != nil {
			t.Error(err)
		}
		mem.objects["t/_delta_log/_last_checkpoint"] = []byte(`{"version":1,"size":2}`)
	}
	if _, err := tbl.Update(ctx, snap); err != nil || snap.Version != 1 {
		t.Fatalf("version %d, err %v; want version 1 read on the second look", snap.Version, err)
	}
}

func TestUpdateListsTheLogWhenLastCheckpointDoesNotParse(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	tbl := NewTable(store, "t")
	createTable(t, tbl, Column("id", "long"))
	snap, err := tbl.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	store.objects["t/_delta_log/_last_checkpoint"] = []byte(`{"vers`)
	if _, err := tbl.Update(ctx, snap); err != nil {
		t.Fatalf("no checkpoint in the log: err %v", err)
	}
	for v := int64(1); v <= 3; v++ {
		if err := tbl.Commit(ctx, v, addFiles(fmt.Sprintf("%d.parquet", v))); err != nil {
			t.Fatal(err)
		}
	}
	delete(store.objects, "t/_delta_log/00000000000000000001.json")
	delete(store.objects, "t/_delta_log/00000000000000000002.json")
	store.objects["t/_delta_log/00000000000000000002.checkpoint.parquet"] = []byte("checkpoint")
	if _, err := tbl.Update(ctx, snap); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported from the listed checkpoint", err)
	}
}

func TestUpdateListsTheLogWhenLastCheckpointIsBehindTheMissingVersion(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	tbl := NewTable(store, "t")
	createTable(t, tbl, Column("id", "long"))
	snap, err := tbl.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for v := int64(1); v <= 3; v++ {
		if err := tbl.Commit(ctx, v, addFiles(fmt.Sprintf("%d.parquet", v))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tbl.Update(ctx, snap); err != nil || snap.Version != 3 {
		t.Fatalf("version %d, err %v", snap.Version, err)
	}
	// Another engine checkpoints at 5 and cleans up 4 and 5, and leaves
	// _last_checkpoint at 2. The marker is a hint, and the listing has the
	// newer checkpoint.
	for v := int64(4); v <= 6; v++ {
		if err := tbl.Commit(ctx, v, addFiles(fmt.Sprintf("%d.parquet", v))); err != nil {
			t.Fatal(err)
		}
	}
	delete(store.objects, "t/_delta_log/00000000000000000004.json")
	delete(store.objects, "t/_delta_log/00000000000000000005.json")
	store.objects["t/_delta_log/00000000000000000005.checkpoint.parquet"] = []byte("checkpoint")
	store.objects["t/_delta_log/_last_checkpoint"] = []byte(`{"version":2,"size":3}`)
	if _, err := tbl.Update(ctx, snap); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported instead of treating version 4 as the log end", err)
	}
}

func TestLoadRefusesLogsItCannotReplay(t *testing.T) {
	ctx := context.Background()
	for name, keys := range map[string][]string{
		"cleaned up after a checkpoint": {"00000000000000000005.checkpoint.parquet", "00000000000000000005.json", "00000000000000000006.json"},
		"checkpoint without commits":    {"00000000000000000005.checkpoint.parquet", "_last_checkpoint"},
	} {
		t.Run(name, func(t *testing.T) {
			store := newMemStore()
			for _, key := range keys {
				store.objects["t/_delta_log/"+key] = []byte("{}")
			}
			if _, err := NewTable(store, "t").Load(ctx); !errors.Is(err, ErrUnsupported) {
				t.Fatalf("err = %v, want ErrUnsupported", err)
			}
		})
	}
	store := newMemStore()
	tbl := NewTable(store, "t")
	createTable(t, tbl, Column("id", "long"))
	store.objects["t/_delta_log/00000000000000000002.json"] = []byte("{}")
	if _, err := tbl.Load(ctx); err == nil || !strings.Contains(err.Error(), "missing version 1") {
		t.Fatalf("gap err = %v", err)
	}
}

func TestLoadSkipsWhatItDoesNotUse(t *testing.T) {
	store := newMemStore()
	tbl := NewTable(store, "t")
	createTable(t, tbl, Column("id", "long"))
	// Other writers put numbers in operationMetrics and write actions this
	// package does not use; neither may stop a replay.
	store.objects["t/_delta_log/00000000000000000001.json"] = []byte(`{"commitInfo":{"timestamp":1,"operationMetrics":{"execution_time_ms":3},"clientVersion":"delta-rs.0.25"}}
{"cdc":{"path":"_change_data/x.parquet","size":1,"dataChange":false}}
{"add":{"path":"a%20b.parquet","partitionValues":{},"size":5,"modificationTime":1,"dataChange":true}}
`)
	store.objects["t/_delta_log/00000000000000000002.json"] = []byte(`{"remove":{"path":"a b.parquet","deletionTimestamp":2,"dataChange":true}}`)
	store.objects["t/_delta_log/00000000000000000001.crc"] = []byte("{}")
	snap, err := tbl.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Version != 2 || len(snap.Files()) != 0 {
		t.Fatalf("version %d files %v: a remove must match its add however the path is encoded", snap.Version, filePaths(snap))
	}
}

func TestCommitOutcomes(t *testing.T) {
	ctx := context.Background()
	key := "t/_delta_log/00000000000000000001.json"
	tests := []struct {
		name   string
		putErr func(key string, data []byte, objects map[string][]byte) error
		check  func(t *testing.T, err error)
	}{
		{
			name: "another writer holds the version",
			putErr: func(key string, _ []byte, objects map[string][]byte) error {
				objects[key] = []byte(`{"commitInfo":{"txnId":"other"}}`)
				return ErrExists
			},
			check: func(t *testing.T, err error) {
				if !errors.Is(err, ErrConflict) {
					t.Fatalf("err = %v, want ErrConflict", err)
				}
			},
		},
		{
			name: "a retried put finds its own commit",
			putErr: func(key string, data []byte, objects map[string][]byte) error {
				objects[key] = data
				return ErrExists
			},
			check: func(t *testing.T, err error) {
				if err != nil {
					t.Fatalf("err = %v, want the commit recognized as landed", err)
				}
			},
		},
		{
			name: "a failed put that stored nothing may still land",
			putErr: func(string, []byte, map[string][]byte) error {
				return errors.New("connection reset")
			},
			check: func(t *testing.T, err error) {
				var uncertain *UncertainError
				if !errors.As(err, &uncertain) || uncertain.Version != 1 {
					t.Fatalf("err = %v, want *UncertainError", err)
				}
			},
		},
		{
			name: "a put raced another write that has not finished",
			putErr: func(string, []byte, map[string][]byte) error {
				return fmt.Errorf("conditional request conflict: %w", ErrBusy)
			},
			check: func(t *testing.T, err error) {
				var uncertain *UncertainError
				if !errors.Is(err, ErrConflict) || errors.As(err, &uncertain) {
					t.Fatalf("err = %v, want ErrConflict, so an append tries again", err)
				}
			},
		},
		{
			name: "a rejected put stored nothing",
			putErr: func(string, []byte, map[string][]byte) error {
				return fmt.Errorf("access denied: %w", ErrRejected)
			},
			check: func(t *testing.T, err error) {
				var uncertain *UncertainError
				if err == nil || errors.As(err, &uncertain) || errors.Is(err, ErrConflict) {
					t.Fatalf("err = %v, want a plain failure", err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newMemStore()
			tbl := NewTable(store, "t")
			createTable(t, tbl, Column("id", "long"))
			store.putErr = tt.putErr
			tt.check(t, tbl.Commit(ctx, 1, addFiles("x.parquet")))
			if _, ok := store.objects[key]; !ok && tt.name == "a retried put finds its own commit" {
				t.Fatal("commit missing")
			}
		})
	}
}

func TestCommitWritesOneActionPerLine(t *testing.T) {
	store := newMemStore()
	tbl := NewTable(store, "")
	createTable(t, tbl, Column("id", "long"))
	lines := strings.Split(strings.TrimSuffix(string(store.objects["_delta_log/00000000000000000000.json"]), "\n"), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], `{"commitInfo":`) || !strings.HasPrefix(lines[1], `{"protocol":{"minReaderVersion":1,"minWriterVersion":2}}`) || !strings.HasPrefix(lines[2], `{"metaData":`) {
		t.Fatalf("version 0 =\n%s", strings.Join(lines, "\n"))
	}
	if !strings.Contains(lines[2], `"partitionColumns":[]`) || !strings.Contains(lines[2], `"configuration":{}`) {
		t.Fatalf("metaData must spell empty lists and maps: %s", lines[2])
	}
}

func TestCheckWritable(t *testing.T) {
	invariant := Column("id", "long")
	invariant.Metadata = map[string]any{"delta.invariants": `{"expression":{"expression":"id > 0"}}`}
	nested := SchemaField{Name: "s", Type: []byte(`{"type":"struct","fields":[{"name":"x","type":"long","nullable":true,"metadata":{"delta.invariants":"x > 0"}}]}`), Nullable: true}
	plain := Metadata{Format: Format{Provider: "parquet"}, SchemaString: NewSchema(Column("id", "long")).String()}
	tests := []struct {
		name     string
		protocol Protocol
		meta     Metadata
		replace  bool
		want     string
	}{
		{name: "version 1 and 2", protocol: NewProtocol(), meta: plain},
		{name: "writer version 1", protocol: Protocol{MinReaderVersion: 1, MinWriterVersion: 1}, meta: plain},
		{name: "check constraints", protocol: Protocol{MinReaderVersion: 1, MinWriterVersion: 3}, meta: plain, want: "writer version 3"},
		{name: "table features", protocol: Protocol{MinReaderVersion: 3, MinWriterVersion: 7, ReaderFeatures: []string{"deletionVectors"}, WriterFeatures: []string{"deletionVectors"}}, meta: plain, want: "deletionVectors"},
		{name: "partitioned", protocol: NewProtocol(), meta: Metadata{SchemaString: plain.SchemaString, PartitionColumns: []string{"day"}}, want: "partitioned by day"},
		{name: "invariants", protocol: NewProtocol(), meta: Metadata{SchemaString: NewSchema(invariant).String()}, want: "invariants"},
		{name: "nested invariants", protocol: NewProtocol(), meta: Metadata{SchemaString: NewSchema(nested).String()}, want: "invariants"},
		{name: "append-only append", protocol: NewProtocol(), meta: Metadata{SchemaString: plain.SchemaString, Configuration: map[string]string{"delta.appendOnly": "true"}}},
		{name: "append-only replace", protocol: NewProtocol(), meta: Metadata{SchemaString: plain.SchemaString, Configuration: map[string]string{"delta.appendOnly": "true"}}, replace: true, want: "delta.appendOnly"},
		{name: "other format", protocol: NewProtocol(), meta: Metadata{SchemaString: plain.SchemaString, Format: Format{Provider: "orc"}}, want: "orc"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schema, err := ParseSchema(tt.meta.SchemaString)
			if err != nil {
				t.Fatal(err)
			}
			snap := &Snapshot{Version: 0, Protocol: tt.protocol, Metadata: tt.meta, Schema: schema}
			err = snap.CheckWritable(tt.replace)
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want ErrUnsupported mentioning %q", err, tt.want)
			}
		})
	}
}

func TestCheckColumnName(t *testing.T) {
	for _, name := range []string{"id", "Order_ID", "naïve", "a.b", "a-b"} {
		if err := CheckColumnName(name); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
	for _, name := range []string{"", "first name", "a,b", "a;b", "a{b", "a(b)", "a=b", "a\tb", "a\nb"} {
		if err := CheckColumnName(name); err == nil {
			t.Errorf("%q: want an error", name)
		}
	}
}
