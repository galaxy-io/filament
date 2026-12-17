package streamjanitor

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/module"
)

type fakeStore struct {
	filament.DataStore

	mu         sync.Mutex
	streams    []filament.ReplicationStream
	connection filament.Connection
	cleaned    []string
}

func (s *fakeStore) RetireReleasableReplicationStreams(context.Context, filament.ReplicationStreamReleaseFilter) (int, error) {
	return 0, nil
}

func (s *fakeStore) ListUnreleasedReplicationStreams(context.Context, filament.ReplicationStreamReleaseFilter) ([]filament.ReplicationStream, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(s.streams), func(stream filament.ReplicationStream) bool {
		return slices.Contains(s.cleaned, stream.ID)
	}), nil
}

func (s *fakeStore) ListConnectionReplicationStreams(context.Context, filament.TenantID, string) ([]filament.ReplicationStream, error) {
	return nil, nil
}

func (s *fakeStore) MarkReplicationStreamCleaned(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleaned = append(s.cleaned, id)
	return nil
}

func (s *fakeStore) add(stream filament.ReplicationStream) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.streams = append(s.streams, stream)
}

func (s *fakeStore) released() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.Clone(s.cleaned)
	slices.Sort(out)
	return out
}

func (s *fakeStore) LoadConnection(context.Context, filament.TenantID, string) (filament.Connection, error) {
	return s.connection, nil
}

type fakeWorker struct {
	filament.Worker
	cleanup func(ctx context.Context, stream filament.ReplicationStream) error
}

func (w fakeWorker) CleanupReplicationStream(ctx context.Context, _ string, _ filament.Config, stream filament.ReplicationStream) (bool, error) {
	err := w.cleanup(ctx, stream)
	return err == nil, err
}

// plainWorker answers for a source that keeps no consumers.
type plainWorker struct{ filament.Worker }

func (plainWorker) CleanupReplicationStream(context.Context, string, filament.Config, filament.ReplicationStream) (bool, error) {
	return false, nil
}

type goneSecrets struct{ filament.Secrets }

func (goneSecrets) Read(context.Context, string) (filament.Secret, error) {
	return filament.Secret{}, filament.ErrNotFound
}

func mount(t *testing.T, d module.Deps, opts ...Option) *Module {
	t.Helper()
	m := New(opts...)
	if err := m.Mount(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	return m
}

func sweep(t *testing.T, m *Module) {
	t.Helper()
	if err := m.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestSweepBacksOffAFailingSource(t *testing.T) {
	store := &fakeStore{streams: []filament.ReplicationStream{{ID: "a"}}}
	calls := 0
	failing := true
	m := mount(t, module.Deps{DataStore: store, Worker: fakeWorker{cleanup: func(context.Context, filament.ReplicationStream) error {
		calls++
		if failing {
			return errors.New("connection refused")
		}
		return nil
	}}})
	now := time.Unix(0, 0)
	m.now = func() time.Time { return now }

	// The delay doubles from one interval.
	for attempt, wait := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		sweep(t, m)
		now = now.Add(wait - time.Second)
		sweep(t, m)
		if calls != attempt+1 {
			t.Fatalf("after %d failures: %d calls", attempt+1, calls)
		}
		now = now.Add(time.Second)
	}
	for range 20 {
		sweep(t, m)
		now = now.Add(maxBackoff)
	}
	if calls != 23 {
		t.Fatalf("the delay is not capped at %v: %d calls", maxBackoff, calls)
	}

	failing = false
	sweep(t, m)
	if !slices.Equal(store.cleaned, []string{"a"}) || len(m.failures) != 0 {
		t.Fatalf("cleaned %v, retry state %v", store.cleaned, m.failures)
	}
}

// A hanging source must hold up neither the other sources nor the next pass.
func TestSweepIsNotBlockedByOneSource(t *testing.T) {
	stuck := []filament.ReplicationStream{{ID: "stuck-1", SourceConnectionID: "stuck"}, {ID: "stuck-2", SourceConnectionID: "stuck"}}
	store := &fakeStore{streams: stuck}
	hang := make(chan struct{})
	var stuckCalls atomic.Int32
	entered := make(chan struct{}, len(stuck))
	m := mount(t, module.Deps{DataStore: store, Worker: fakeWorker{cleanup: func(ctx context.Context, stream filament.ReplicationStream) error {
		if _, bounded := ctx.Deadline(); !bounded {
			t.Error("a release has no time limit")
		}
		if stream.SourceConnectionID != "stuck" {
			return nil
		}
		stuckCalls.Add(1)
		entered <- struct{}{}
		<-hang
		return errors.New("timed out")
	}}})

	if err := m.dispatch(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the stuck source was never called")
	}
	// A stream retired while that release hangs goes out on the next pass.
	store.add(filament.ReplicationStream{ID: "healthy", SourceConnectionID: "healthy"})
	if err := m.dispatch(t.Context()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Equal(store.released(), []string{"healthy"}) {
		if time.Now().After(deadline) {
			t.Fatalf("cleaned %v", store.released())
		}
		time.Sleep(time.Millisecond)
	}
	// One source takes one release at a time.
	if calls := stuckCalls.Load(); calls != 1 {
		t.Fatalf("%d releases in flight on one source", calls)
	}
	close(hang)
	m.releases.Wait()
	if calls := stuckCalls.Load(); calls != 2 {
		t.Fatalf("%d calls to the stuck source, want both streams tried", calls)
	}
}

// Kafka, NATS and MySQL streams keep no consumer the control plane drops, so
// losing their credentials leaves nothing behind.
func TestSweepSettlesASourceWithoutConsumers(t *testing.T) {
	store := &fakeStore{
		streams:    []filament.ReplicationStream{{ID: "a", Tenant: "t"}},
		connection: filament.Connection{ID: "c", Tenant: "t", SecretRefs: map[string]string{"dsn": "tenants/t/connections/c/dsn"}, DeletedAt: 1},
	}
	m := mount(t, module.Deps{DataStore: store, Secrets: goneSecrets{}, Worker: plainWorker{}})
	sweep(t, m)
	if !slices.Equal(store.released(), []string{"a"}) || len(m.failures) != 0 {
		t.Fatalf("cleaned %v, retry state %v", store.released(), m.failures)
	}
}

// A worker outage must not read as a lost consumer.
func TestSweepRetriesWhenTheProbeFails(t *testing.T) {
	store := &fakeStore{
		streams:    []filament.ReplicationStream{{ID: "a", Tenant: "t"}},
		connection: filament.Connection{ID: "c", Tenant: "t", SecretRefs: map[string]string{"dsn": "tenants/t/connections/c/dsn"}, DeletedAt: 1},
	}
	m := mount(t, module.Deps{DataStore: store, Secrets: goneSecrets{}, Worker: fakeWorker{cleanup: func(context.Context, filament.ReplicationStream) error {
		return errors.New("connection refused")
	}}})
	sweep(t, m)
	if len(store.released()) != 0 || m.failures["a"].attempts != 1 {
		t.Fatalf("cleaned %v, retry state %v", store.released(), m.failures)
	}
}

// A worker that predates the release call must not be read as having released
// anything.
func TestSweepRetriesWhenTheWorkerCannotRelease(t *testing.T) {
	store := &fakeStore{streams: []filament.ReplicationStream{{ID: "a"}}}
	m := mount(t, module.Deps{DataStore: store, Worker: fakeWorker{cleanup: func(context.Context, filament.ReplicationStream) error {
		return filament.ErrUnsupported
	}}})
	sweep(t, m)
	if len(store.cleaned) != 0 || m.failures["a"].attempts != 1 {
		t.Fatalf("cleaned %v, retry state %v", store.cleaned, m.failures)
	}
}

func TestSweepGivesUpWhenTheCredentialsAreGone(t *testing.T) {
	const ref = "tenants/t/connections/c/dsn"
	for _, tt := range []struct {
		name      string
		deletedAt int64
		abandoned bool
	}{
		{"deleted connection", 1, true},
		// A live connection's secret may be restored.
		{"live connection", 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{
				streams:    []filament.ReplicationStream{{ID: "a", Tenant: "t"}},
				connection: filament.Connection{ID: "c", Tenant: "t", SecretRefs: map[string]string{"dsn": ref}, DeletedAt: tt.deletedAt},
			}
			// A source with consumers cannot configure without its credentials.
			m := mount(t, module.Deps{DataStore: store, Secrets: goneSecrets{}, Worker: fakeWorker{cleanup: func(context.Context, filament.ReplicationStream) error {
				return &filament.ConfigureError{Reason: errors.New("dsn is required")}
			}}})
			sweep(t, m)
			if abandoned := len(store.cleaned) == 1; abandoned != tt.abandoned {
				t.Fatalf("cleaned %v, retry state %v", store.cleaned, m.failures)
			}
		})
	}
}

// SQLite has no durable replication streams.
func TestJanitorIsIdleWithoutReleasableStreams(t *testing.T) {
	m := mount(t, module.Deps{DataStore: struct{ filament.DataStore }{}, Worker: fakeWorker{}})
	m.Start(t.Context())
	sweep(t, m)
}
