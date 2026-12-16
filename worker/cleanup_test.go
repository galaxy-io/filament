package worker_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/api/worker/v1/workerv1connect"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/worker"
)

// cleaningSource records what reaches it through a release.
type cleaningSource struct {
	filament.Source
	calls *[]map[string]any
	fail  error
	cfg   map[string]any
}

func (s *cleaningSource) Spec() filament.ConnectorSpec {
	return filament.ConnectorSpec{Name: "cleaning"}
}

func (s *cleaningSource) Configure(_ context.Context, cfg filament.Config) error {
	s.cfg = cfg.Raw()
	return nil
}

func (s *cleaningSource) Teardown(context.Context) error { return nil }

func (s *cleaningSource) CleanupReplicationStream(_ context.Context, stream filament.ReplicationStream) error {
	*s.calls = append(*s.calls, map[string]any{
		"config": s.cfg, "consumer": stream.ConsumerName, "consumer_config": stream.ConsumerConfig,
	})
	return s.fail
}

// plainSource keeps no consumers, so it cannot release any.
type plainSource struct{ filament.Source }

func (plainSource) Spec() filament.ConnectorSpec { return filament.ConnectorSpec{Name: "plain"} }

func TestRemoteCleanupMatchesLocal(t *testing.T) {
	calls := []map[string]any{}
	sources := registry.NewSources()
	sources.Register("cleaning", func() filament.Source { return &cleaningSource{calls: &calls} })
	sources.Register("in-use", func() filament.Source {
		return &cleaningSource{calls: &calls, fail: errors.New("replication slot is active")}
	})
	sources.Register("plain", func() filament.Source { return plainSource{} })
	local := worker.Local(sources, registry.NewSinks())
	mux := http.NewServeMux()
	mux.Handle(worker.Handler(local))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	stream := filament.ReplicationStream{ConsumerName: "filament_a", ConsumerConfig: map[string]any{"publication": "filament_a"}}
	config := filament.NewConfig(map[string]any{"dsn": "postgres://source"})
	want := map[string]any{
		"config": config.Raw(), "consumer": stream.ConsumerName, "consumer_config": stream.ConsumerConfig,
	}
	for name, w := range map[string]filament.Worker{"local": local, "remote": worker.Remote(srv.URL)} {
		t.Run(name, func(t *testing.T) {
			calls = nil
			released, err := w.CleanupReplicationStream(t.Context(), "cleaning", config, stream)
			if err != nil || !released {
				t.Fatalf("released = %v, err = %v", released, err)
			}
			if !reflect.DeepEqual(calls, []map[string]any{want}) {
				t.Fatalf("source saw %v, want %v", calls, want)
			}
			if _, err := w.CleanupReplicationStream(t.Context(), "in-use", config, stream); err == nil {
				t.Fatal("a release the source refused succeeded")
			}
			released, err = w.CleanupReplicationStream(t.Context(), "plain", filament.NewConfig(nil), stream)
			if err != nil || released {
				t.Fatalf("a source with nothing to release: released = %v, err = %v", released, err)
			}
			if _, err := w.CleanupReplicationStream(t.Context(), "missing", config, stream); !errors.Is(err, filament.ErrNotFound) {
				t.Fatalf("unknown source: got %v, want ErrNotFound", err)
			}
		})
	}
}

// Releasing a deleted connection's streams relies on this to tell a source
// that lost its consumer from one that never kept any.
func TestCleanupWithoutConfig(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle(worker.Handler(worker.Local(registry.DefaultSources, registry.DefaultSinks)))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	remote := worker.Remote(srv.URL)
	none := filament.NewConfig(nil)

	if _, err := remote.CleanupReplicationStream(t.Context(), "postgres", none, filament.ReplicationStream{}); !errors.Is(err, filament.ErrConfigure) {
		t.Fatalf("postgres: got %v, want ErrConfigure", err)
	}
	for _, source := range []string{"mysql", "kafka", "nats"} {
		released, err := remote.CleanupReplicationStream(t.Context(), source, none, filament.ReplicationStream{})
		if err != nil || released {
			t.Errorf("%s: released = %v, err = %v", source, released, err)
		}
	}
}

// A worker that predates the call must read as unable to release, never as
// having released.
func TestCleanupAgainstAnOlderWorker(t *testing.T) {
	mux := http.NewServeMux()
	path, current := worker.Handler(worker.Local(registry.NewSources(), registry.NewSinks()))
	mux.Handle(path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == workerv1connect.WorkerServiceCleanupReplicationStreamProcedure {
			http.NotFound(w, r)
			return
		}
		current.ServeHTTP(w, r)
	}))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	_, err := worker.Remote(srv.URL).CleanupReplicationStream(t.Context(), "postgres", filament.NewConfig(nil), filament.ReplicationStream{})
	if !errors.Is(err, filament.ErrUnsupported) {
		t.Fatalf("got %v, want ErrUnsupported", err)
	}
}
