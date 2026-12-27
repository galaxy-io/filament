//go:build integration

package s3_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"

	"github.com/galaxy-io/filament"
	s3sink "github.com/galaxy-io/filament/connectors/object/s3"
	"github.com/galaxy-io/filament/connectors/sample"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

type successManifest struct {
	Run       string `json:"run"`
	Resources []struct {
		Name string `json:"name"`
		Key  string `json:"key"`
		Rows int64  `json:"rows"`
	} `json:"resources"`
}

func (m successManifest) names() []string {
	out := make([]string, len(m.Resources))
	for i, resource := range m.Resources {
		out[i] = resource.Name
	}
	return out
}

func newIsolationBucket(t *testing.T, ctx context.Context, bucket string) (*testcontainers.MinIO, map[string]any) {
	t.Helper()
	store := testcontainers.MinIOContainer(t)
	if err := store.Client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{Region: "us-east-1"}); err != nil {
		t.Fatal(err)
	}
	return store, map[string]any{
		"bucket": bucket, "prefix": "exports", "region": "us-east-1",
		"endpoint": "http://" + store.Endpoint, "path_style": true,
		"auth_method": "iam_credentials", "access_key_id": store.AccessKey, "secret_access_key": store.SecretKey,
		"part_size_mib": 5, "upload_concurrency": 2,
	}
}

func objectKeys(t *testing.T, ctx context.Context, store *testcontainers.MinIO, bucket, prefix string) []string {
	t.Helper()
	var keys []string
	for info := range store.Client.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if info.Err != nil {
			t.Fatal(info.Err)
		}
		keys = append(keys, info.Key)
	}
	slices.Sort(keys)
	return keys
}

// incompleteUploads counts multipart uploads for one key. MinIO lists
// incomplete uploads only for an exact object name, not a key prefix.
func incompleteUploads(t *testing.T, ctx context.Context, store *testcontainers.MinIO, bucket, key string) int {
	t.Helper()
	n := 0
	for upload := range store.Client.ListIncompleteUploads(ctx, bucket, key, true) {
		if upload.Err != nil {
			t.Fatal(upload.Err)
		}
		n++
	}
	return n
}

// changedSchemaRows is one "large" batch whose schema differs from
// objectTestRows, so the sink rejects it for that resource only.
func changedSchemaRows(t *testing.T) *testutil.CollectSink {
	t.Helper()
	out := &testutil.CollectSink{}
	writer, err := out.Builder("large", 0, filament.RecordSchema{
		Fields:     []filament.SchemaField{{Name: "id", Logical: filament.LogicalInt64}, {Name: "extra", Logical: filament.LogicalString}},
		PrimaryKey: []string{"id"},
	})
	if err != nil {
		t.Fatal(err)
	}
	writer.Int64(9)
	writer.String("changed")
	if err := writer.EndRow(filament.RowMeta{Op: filament.OpInsert}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Drain(filament.RowMeta{}); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestS3SinkIsolatesFailedResource drives the sink as the runner does: one
// resource fails at Apply after its multipart upload started, the runner
// aborts it, and Commit publishes the rest.
func TestS3SinkIsolatesFailedResource(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	const bucket = "filament-isolation"
	store, cfg := newIsolationBucket(t, ctx, bucket)
	startedAt := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	policy := filament.WritePolicyForIngestion(filament.IngestionFullAppend)

	for _, isolate := range []bool{true, false} {
		t.Run(fmt.Sprintf("isolate=%v", isolate), func(t *testing.T) {
			run := filament.RunID(fmt.Sprintf("s3-iso-%v", isolate))
			largeKey := fmt.Sprintf("exports/large/dt=2026-09-10/%s.0000.ndjson", run)
			small, large, changed := objectTestRows(t, false), objectTestRows(t, true), changedSchemaRows(t)
			defer small.Release()
			defer large.Release()
			defer changed.Release()
			dst := s3sink.New()
			if err := dst.Open(ctx, filament.RunSpec{
				Run: run, StartedAt: startedAt, Resources: []string{"accounts", "large"}, Sink: filament.Ref{Config: cfg},
				Options: filament.RunOptions{IsolateResourceFailures: isolate},
			}); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = dst.Abort(ctx) }()
			if dst.IsolatesResources() != isolate {
				t.Fatalf("IsolatesResources = %v, want %v", dst.IsolatesResources(), isolate)
			}
			for _, batch := range small.BatchesFor("accounts") {
				if _, err := dst.Apply(ctx, batch, filament.ApplyOptions{Policy: policy}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := dst.Apply(ctx, large.BatchesFor("large")[0], filament.ApplyOptions{Policy: policy}); err != nil {
				t.Fatal(err)
			}
			if incompleteUploads(t, ctx, store, bucket, largeKey) == 0 {
				t.Fatal("large did not start a multipart upload")
			}
			_, err := dst.Apply(ctx, changed.BatchesFor("large")[0], filament.ApplyOptions{Policy: policy})
			var scoped *filament.ResourceError
			if !isolate {
				if err == nil || errors.As(err, &scoped) {
					t.Fatalf("strict Apply = %v, want a plain error", err)
				}
				if err := dst.Abort(ctx); err != nil {
					t.Fatal(err)
				}
				if keys := objectKeys(t, ctx, store, bucket, "exports/"); slices.ContainsFunc(keys, func(k string) bool { return strings.Contains(k, string(run)) }) {
					t.Fatalf("strict run published objects: %v", keys)
				}
				if n := incompleteUploads(t, ctx, store, bucket, largeKey); n != 0 {
					t.Fatalf("strict abort leaked %d multipart uploads", n)
				}
				return
			}
			if !errors.As(err, &scoped) || scoped.Resource != "large" {
				t.Fatalf("Apply = %v, want *ResourceError for large", err)
			}
			if err := dst.AbortResource(ctx, "large"); err != nil {
				t.Fatal(err)
			}
			if err := dst.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			prefix := fmt.Sprintf("exports/_runs/%s/_SUCCESS.json", run)
			want := []string{fmt.Sprintf("exports/accounts/dt=2026-09-10/%s.0000.ndjson", run), prefix}
			slices.Sort(want)
			got := slices.DeleteFunc(objectKeys(t, ctx, store, bucket, "exports/"), func(k string) bool { return !strings.Contains(k, string(run)) })
			if !slices.Equal(got, want) {
				t.Fatalf("published objects = %v, want %v", got, want)
			}
			if n := incompleteUploads(t, ctx, store, bucket, largeKey); n != 0 {
				t.Fatalf("failed resource leaked %d multipart uploads", n)
			}
			var manifest successManifest
			if err := json.Unmarshal(readMinIOObject(t, ctx, store, bucket, prefix), &manifest); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(manifest.names(), []string{"accounts"}) || manifest.Resources[0].Rows != 2 {
				t.Fatalf("manifest = %+v, want only accounts with 2 rows", manifest)
			}
		})
	}
}

// runSampleToS3 runs the sample source into S3 through runner.RunOne. The
// partition template renders an invalid path for "bad", so every Apply for
// that resource fails inside the sink.
func runSampleToS3(t *testing.T, ctx context.Context, cfg map[string]any, run filament.RunID, isolate bool) events.Fact {
	t.Helper()
	sinkCfg := map[string]any{}
	for k, v := range cfg {
		sinkCfg[k] = v
	}
	sinkCfg["partition"] = `{{if eq .Resource "bad"}}..{{else}}dt={{.Date}}{{end}}`
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("sample", func() filament.Source { return sample.New() })
	sinks.Register("s3", func() filament.Sink { return s3sink.New() })
	spec := filament.RunSpec{
		Tenant: "t1", Run: run, StartedAt: time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC),
		Source:         filament.Ref{Connector: "sample", Config: map[string]any{"rows": 200}},
		Sink:           filament.Ref{Connector: "s3", Config: sinkCfg},
		Resources:      []string{"alpha", "bad", "gamma"},
		IngestionTypes: map[string]filament.IngestionType{"": filament.IngestionFullReplace},
		Options:        filament.RunOptions{IsolateResourceFailures: isolate, BatchMaxRows: 50},
	}
	return testutil.RunToTerminal(t, ctx, sources, sinks, spec)
}

func TestS3RunIsolatesSinkFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	const bucket = "filament-isolation-run"
	store, cfg := newIsolationBucket(t, ctx, bucket)

	t.Run("isolated", func(t *testing.T) {
		f := runSampleToS3(t, ctx, cfg, "s3-run-iso", true)
		completed, ok := f.Data.(events.RunCompletedEvent)
		if !ok {
			t.Fatalf("terminal = %#v, want run.completed", f.Data)
		}
		if !slices.Equal(completed.FailedResources, []string{"bad"}) {
			t.Fatalf("failed resources = %v, want [bad]", completed.FailedResources)
		}
		keys := objectKeys(t, ctx, store, bucket, "exports/")
		want := []string{
			"exports/_runs/s3-run-iso/_SUCCESS.json",
			"exports/alpha/dt=2026-09-10/s3-run-iso.0000.ndjson",
			"exports/gamma/dt=2026-09-10/s3-run-iso.0000.ndjson",
		}
		if !slices.Equal(keys, want) {
			t.Fatalf("published objects = %v, want %v", keys, want)
		}
		var manifest successManifest
		if err := json.Unmarshal(readMinIOObject(t, ctx, store, bucket, want[0]), &manifest); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(manifest.names(), []string{"alpha", "gamma"}) {
			t.Fatalf("manifest resources = %v, want alpha and gamma", manifest.names())
		}
		for _, resource := range manifest.Resources {
			if resource.Rows != 200 {
				t.Fatalf("manifest %s rows = %d, want 200", resource.Name, resource.Rows)
			}
		}
	})

	t.Run("strict", func(t *testing.T) {
		f := runSampleToS3(t, ctx, cfg, "s3-run-strict", false)
		if failed, ok := f.Data.(events.RunFailedEvent); !ok || failed.ErrorType != "sink_write" || !strings.Contains(failed.Error, "invalid path") {
			t.Fatalf("terminal = %#v, want sink_write failure containing invalid path", f.Data)
		}
		for _, key := range objectKeys(t, ctx, store, bucket, "exports/") {
			if strings.Contains(key, "s3-run-strict") {
				t.Fatalf("strict run published %s", key)
			}
		}
	})
}
