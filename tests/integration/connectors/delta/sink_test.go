//go:build integration

package delta_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/minio/minio-go/v7"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	deltasink "github.com/galaxy-io/filament/connectors/delta/sink"
	"github.com/galaxy-io/filament/rowmodel"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

const bucket = "filament-delta"

var schema = rowmodel.Schema{
	Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "note", Logical: rowmodel.LogicalString, Nullable: true},
	},
	PrimaryKey: []string{"id"},
}

func TestDeltaSinkOnS3(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	store := testcontainers.MinIOContainer(t)
	if err := store.Client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{Region: "us-east-1"}); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"storage": "s3", "bucket": bucket, "prefix": "lake", "region": "us-east-1",
		"endpoint": "http://" + store.Endpoint, "auth_method": "iam_credentials",
		"access_key_id": store.AccessKey, "secret_access_key": store.SecretKey,
	}
	if err := deltasink.New().TestConnection(ctx, filament.NewConfig(cfg)); err != nil {
		t.Fatalf("connection: %v", err)
	}

	t.Run("appends and a replace land as table versions", func(t *testing.T) {
		run(ctx, t, cfg, "orders", filament.IngestionFullAppend, 0, 100)
		run(ctx, t, cfg, "orders", filament.IngestionFullAppend, 100, 150)
		if got := tableIDs(ctx, t, store, "orders"); !slices.Equal(got, span(0, 150)) {
			t.Fatalf("after appends ids = %v", got)
		}
		run(ctx, t, cfg, "orders", filament.IngestionFullReplace, 150, 160)
		if got := tableIDs(ctx, t, store, "orders"); !slices.Equal(got, span(150, 160)) {
			t.Fatalf("after replace ids = %v", got)
		}
		if versions := logVersions(ctx, t, store, "orders"); len(versions) != 4 {
			t.Fatalf("log = %v, want versions 0 through 3", versions)
		}
	})

	t.Run("concurrent writers keep every commit", func(t *testing.T) {
		run(ctx, t, cfg, "events", filament.IngestionFullAppend, 0, 0)
		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for w := range 4 {
			wg.Go(func() {
				sink := open(ctx, t, cfg, "events", filament.IngestionCDCAppend)
				for i := range 3 {
					from := (w*3 + i) * 10
					if err := boundary(ctx, sink, "events", filament.IngestionCDCAppend, from, from+10); err != nil {
						errs <- err
						return
					}
				}
				errs <- sink.Close(ctx)
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		if versions := logVersions(ctx, t, store, "events"); len(versions) != 13 {
			t.Fatalf("log = %v, want the creation and 12 appends", versions)
		}
		if got := tableIDs(ctx, t, store, "events"); !slices.Equal(got, span(0, 120)) {
			t.Fatalf("ids = %v", got)
		}
	})

	t.Run("abort deletes uncommitted files", func(t *testing.T) {
		sink := open(ctx, t, cfg, "aborted", filament.IngestionFullAppend)
		if err := sink.EnsureSchema(ctx, "aborted", schema); err != nil {
			t.Fatal(err)
		}
		if err := sink.Begin(ctx); err != nil {
			t.Fatal(err)
		}
		policy := policyFor("aborted", filament.IngestionFullAppend)
		b := batch("aborted", 0, 100)
		defer b.Release()
		if _, err := sink.Apply(ctx, b, filament.ApplyOptions{Policy: policy}); err != nil {
			t.Fatal(err)
		}
		if err := sink.Abort(ctx); err != nil {
			t.Fatal(err)
		}
		if err := sink.Close(ctx); err != nil {
			t.Fatal(err)
		}
		for obj := range store.Client.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: "lake/aborted/", Recursive: true}) {
			if obj.Err != nil {
				t.Fatal(obj.Err)
			}
			if !strings.Contains(obj.Key, "/_delta_log/") {
				t.Errorf("abort left %s", obj.Key)
			}
		}
	})
}

func policyFor(resource string, ingestion filament.IngestionType) filament.WritePolicy {
	policy := filament.WritePolicyForIngestion(ingestion)
	policy.Resource = resource
	policy.Keys = []string{"id"}
	return policy
}

func open(ctx context.Context, t *testing.T, cfg map[string]any, resource string, ingestion filament.IngestionType) *deltasink.Sink {
	t.Helper()
	sink := deltasink.New()
	if err := sink.Open(ctx, filament.RunSpec{
		Run: "delta-it", StartedAt: time.Now(), Resources: []string{resource},
		Sink:          filament.Ref{Connector: "delta", Config: cfg},
		WritePolicies: map[string]filament.WritePolicy{resource: policyFor(resource, ingestion)},
	}); err != nil {
		t.Fatal(err)
	}
	return sink
}

// boundary writes ids [start, end) to resource in one Begin and Commit.
func boundary(ctx context.Context, sink *deltasink.Sink, resource string, ingestion filament.IngestionType, start, end int) error {
	if err := sink.EnsureSchema(ctx, resource, schema); err != nil {
		return err
	}
	if err := sink.Begin(ctx); err != nil {
		return err
	}
	if end > start {
		b := batch(resource, start, end-start)
		defer b.Release()
		if _, err := sink.Apply(ctx, b, filament.ApplyOptions{Policy: policyFor(resource, ingestion)}); err != nil {
			return err
		}
	}
	return sink.Commit(ctx)
}

// run writes ids [start, end) in one bounded run.
func run(ctx context.Context, t *testing.T, cfg map[string]any, resource string, ingestion filament.IngestionType, start, end int) {
	t.Helper()
	sink := open(ctx, t, cfg, resource, ingestion)
	if err := boundary(ctx, sink, resource, ingestion, start, end); err != nil {
		t.Fatal(err)
	}
	if err := sink.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func batch(resource string, start, count int) *arrowbatch.Batch {
	builder := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(schema))
	defer builder.Release()
	for id := start; id < start+count; id++ {
		builder.Field(0).(*array.Int64Builder).Append(int64(id))
		builder.Field(1).(*array.StringBuilder).Append("note-" + strconv.Itoa(id))
	}
	b := arrowbatch.NewBatch(builder.NewRecordBatch(), arrowbatch.NewOperations(nil))
	b.Resource = resource
	return b
}

func span(start, end int) []int64 {
	out := make([]int64, 0, end-start)
	for i := start; i < end; i++ {
		out = append(out, int64(i))
	}
	return out
}

// logVersions lists the table's commit files.
func logVersions(ctx context.Context, t *testing.T, store *testcontainers.MinIO, table string) []string {
	t.Helper()
	var out []string
	for obj := range store.Client.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: "lake/" + table + "/_delta_log/", Recursive: true}) {
		if obj.Err != nil {
			t.Fatal(obj.Err)
		}
		if strings.HasSuffix(obj.Key, ".json") {
			out = append(out, obj.Key)
		}
	}
	slices.Sort(out)
	return out
}

// tableIDs replays the table's log on its own and reads the ids of its live
// files, sorted.
func tableIDs(ctx context.Context, t *testing.T, store *testcontainers.MinIO, table string) []int64 {
	t.Helper()
	live := map[string]bool{}
	for _, key := range logVersions(ctx, t, store, table) {
		for _, line := range strings.Split(strings.TrimSpace(string(readObject(ctx, t, store, key))), "\n") {
			var action struct {
				Add    *struct{ Path string } `json:"add"`
				Remove *struct{ Path string } `json:"remove"`
			}
			if err := json.Unmarshal([]byte(line), &action); err != nil {
				t.Fatalf("%s: %v", key, err)
			}
			if action.Add != nil {
				live[action.Add.Path] = true
			}
			if action.Remove != nil {
				delete(live, action.Remove.Path)
			}
		}
	}
	var ids []int64
	for p := range live {
		data := readObject(ctx, t, store, path.Join("lake", table, p))
		rdr, err := file.NewParquetReader(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		fr, err := pqarrow.NewFileReader(rdr, pqarrow.ArrowReadProperties{}, memory.DefaultAllocator)
		if err != nil {
			t.Fatal(err)
		}
		tbl, err := fr.ReadTable(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, chunk := range tbl.Column(tbl.Schema().FieldIndices("id")[0]).Data().Chunks() {
			ids = append(ids, chunk.(*array.Int64).Int64Values()...)
		}
		tbl.Release()
	}
	slices.Sort(ids)
	return ids
}

func readObject(ctx context.Context, t *testing.T, store *testcontainers.MinIO, key string) []byte {
	t.Helper()
	obj, err := store.Client.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = obj.Close() }()
	data, err := io.ReadAll(obj)
	if err != nil {
		t.Fatalf("read %s: %v", key, err)
	}
	return data
}
