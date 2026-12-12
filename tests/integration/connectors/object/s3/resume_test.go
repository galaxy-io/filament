//go:build integration

package s3_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	s3sink "github.com/galaxy-io/filament/connectors/object/s3"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/eventbus/host"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/internal/modules/engine"
	"github.com/galaxy-io/filament/internal/modules/tracker"
	"github.com/galaxy-io/filament/internal/runs"
	"github.com/galaxy-io/filament/module"
	"github.com/galaxy-io/filament/registry"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// TestS3SinkPauseAndResume pauses and resumes one bounded CDC run twice. Each
// part commits its own objects and manifest, so every change must still be in
// the bucket once the run completes.
func TestS3SinkPauseAndResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	minIO := testcontainers.MinIOContainer(t)
	const bucket = "filament-resume"
	if err := minIO.Client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{Region: "us-east-1"}); err != nil {
		t.Fatal(err)
	}

	stops := make(chan struct{})
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("changes", func() filament.Source { return &pausingChangeSource{stops: stops} })
	sinks.Register("s3", func() filament.Sink { return s3sink.New() })
	bus, store := inproc.New(), sqlite.NewMemory()
	defer func() { _ = store.Close() }()
	mods, err := module.MountAll(ctx, module.Deps{Bus: bus, DataStore: store, Sources: sources, Sinks: sinks}, tracker.New(), engine.New())
	if err != nil {
		t.Fatal(err)
	}
	modules := host.New(bus, host.WithLogf(t.Logf))
	if err := modules.Run(ctx, mods...); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = modules.Close(); _ = bus.Close() }()

	run, err := runs.Submit(ctx, bus, store, filament.RunSubmission{Request: filament.RunRequest{
		Tenant: "tenant", PipelineID: "pipeline", PipelineVersionID: "v1", CheckpointRoute: "route",
		Source: filament.Ref{Connector: "changes", Config: map[string]any{"replication": "cdc"}},
		Sink: filament.Ref{Connector: "s3", Config: map[string]any{
			"bucket": bucket, "prefix": "exports", "region": "us-east-1",
			"endpoint": "http://" + minIO.Endpoint, "path_style": true,
			"auth_method": "iam_credentials", "access_key_id": minIO.AccessKey, "secret_access_key": minIO.SecretKey,
		}},
		Resources:      []string{"orders"},
		IngestionTypes: map[string]filament.IngestionType{"orders": filament.IngestionCDCAppend},
	}})
	if err != nil {
		t.Fatal(err)
	}
	waitFor := func(want filament.RunStatus) filament.RunState {
		t.Helper()
		for {
			state, err := store.LoadRun(ctx, "tenant", run)
			if err != nil {
				t.Fatal(err)
			}
			if state.Status == want {
				return state
			}
			if state.Status == filament.RunFailed {
				t.Fatalf("run failed: %s", state.Error)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	for range changeStops {
		select {
		case <-stops:
		case <-ctx.Done():
			t.Fatal("source did not reach its next stop")
		}
		if _, err := runs.Signal(ctx, bus, store, waitFor(filament.RunRunning), filament.SignalPause); err != nil {
			t.Fatal(err)
		}
		if _, err := runs.Signal(ctx, bus, store, waitFor(filament.RunPaused), filament.SignalResume); err != nil {
			t.Fatal(err)
		}
	}
	if state := waitFor(filament.RunCompleted); state.Records != changeCount {
		t.Fatalf("run records = %d, want %d", state.Records, changeCount)
	}

	var ids []int64
	manifestRows, manifests := 0, 0
	for object := range minIO.Client.ListObjects(ctx, bucket, minio.ListObjectsOptions{Recursive: true}) {
		if object.Err != nil {
			t.Fatal(object.Err)
		}
		body := readMinIOObject(t, ctx, minIO, bucket, object.Key)
		if strings.HasPrefix(object.Key, "exports/_runs/"+string(run)+"/") {
			var manifest struct {
				Run       string `json:"run"`
				Resources []struct {
					Rows int `json:"rows"`
				} `json:"resources"`
			}
			if err := json.Unmarshal(body, &manifest); err != nil {
				t.Fatal(err)
			}
			if manifest.Run != string(run) || len(manifest.Resources) != 1 {
				t.Fatalf("manifest %s = %s", object.Key, body)
			}
			manifestRows += manifest.Resources[0].Rows
			manifests++
			continue
		}
		for line := range strings.Lines(string(body)) {
			var row struct {
				ID int64 `json:"id"`
			}
			if err := json.Unmarshal([]byte(line), &row); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, row.ID)
		}
	}
	slices.Sort(ids)
	if want := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}; !slices.Equal(ids, want) {
		t.Fatalf("bucket holds changes %v, want %v", ids, want)
	}
	if manifests != len(changeStops)+1 || manifestRows != changeCount {
		t.Fatalf("%d manifests cover %d rows, want %d and %d", manifests, manifestRows, len(changeStops)+1, changeCount)
	}
}

const changeCount = 10

// changeStops are the changes after which pausingChangeSource waits for a pause.
var changeStops = []uint64{6, 8}

var changeSchema = filament.RecordSchema{
	Fields:     []filament.SchemaField{{Name: "id", Logical: filament.LogicalInt64}},
	PrimaryKey: []string{"id"},
}

// pausingChangeSource emits changes 1 to changeCount from its checkpoint.
type pausingChangeSource struct{ stops chan<- struct{} }

func (*pausingChangeSource) Spec() filament.ConnectorSpec {
	return filament.ConnectorSpec{Name: "changes", SourcePolicies: filament.SourcePolicies(filament.IngestionCDCAppend)}
}
func (*pausingChangeSource) Validate(filament.Config) error                   { return nil }
func (*pausingChangeSource) Configure(context.Context, filament.Config) error { return nil }
func (*pausingChangeSource) Teardown(context.Context) error                   { return nil }
func (*pausingChangeSource) Extract(context.Context, filament.RecordSink, filament.ExtractOpts) error {
	return fmt.Errorf("changes: full read is not supported")
}

func (*pausingChangeSource) Schema(context.Context, string) (filament.RecordSchema, error) {
	return changeSchema, nil
}

func (s *pausingChangeSource) ExtractChanges(ctx context.Context, sink filament.RecordSink, opts filament.ChangeExtractOpts) error {
	var last uint64
	if saved := opts.Checkpoints["orders"]; saved != nil {
		_, seq, ok := checkpoint.ParseStream(saved)
		if !ok {
			return fmt.Errorf("changes: checkpoint %v is not a stream position", saved)
		}
		last = seq
	}
	writer, err := sink.Builder("orders", 0, changeSchema)
	if err != nil {
		return err
	}
	position := func(id uint64) filament.RowMeta {
		return filament.RowMeta{Op: filament.OpInsert, LSN: fmt.Sprintf("0/%X", id), Seq: id}
	}
	for id := last + 1; id <= changeCount; id++ {
		writer.Int64(int64(id))
		if err := writer.EndRow(position(id)); err != nil {
			return err
		}
		if !slices.Contains(changeStops, id) {
			continue
		}
		if err := writer.Flush(); err != nil {
			return err
		}
		select {
		case s.stops <- struct{}{}:
			<-ctx.Done()
		case <-ctx.Done():
		}
		return ctx.Err()
	}
	return writer.Drain(position(changeCount))
}
