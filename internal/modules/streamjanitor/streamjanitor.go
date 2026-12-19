// Package streamjanitor releases the replication consumers no run will come
// back for, so a source does not retain its change log for them: a bounded run
// that failed before saving a position, a deleted pipeline, and a retired
// stream generation. It runs in the control plane, which has exactly one
// replica.
//
// A runner releases a predecessor only after its successor succeeds. This
// sweep covers the cases where no run does, including a worker that died.
package streamjanitor

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/eventbus/host"
	"github.com/galaxy-io/filament/internal/streamrelease"
	"github.com/galaxy-io/filament/module"
	"github.com/galaxy-io/filament/runner"
	"github.com/galaxy-io/filament/telemetry"
)

const (
	defaultInterval = time.Minute
	// defaultQuiet keeps a stream whose run just ended, so a worker that is
	// still winding down can finish and an immediate retry reuses the stream.
	defaultQuiet = time.Minute
	releaseWait  = 30 * time.Second
	// parallel bounds releases in flight across sources. Each source takes one
	// at a time, so an unreachable one holds a single slot.
	parallel   = 16
	maxBackoff = time.Hour
)

// Module is the release sweep.
type Module struct {
	interval time.Duration
	quiet    time.Duration
	now      func() time.Time

	releaser streamrelease.Releaser
	log      filament.Logger
	mx       *telemetry.Set

	slots    chan struct{}
	releases sync.WaitGroup

	mu       sync.Mutex
	failures map[string]failure // by stream ID
	busy     map[string]bool    // source connections being released
}

// failure is one stream's retry state. It is in memory, so a restart retries
// every stream at once.
type failure struct {
	attempts int
	next     time.Time
}

// Option configures a Module.
type Option func(*Module)

// WithInterval sets the sweep cadence (default 1m).
func WithInterval(d time.Duration) Option { return func(m *Module) { m.interval = d } }

// WithQuiet sets how long after a stream's last run change it is left alone
// (default 1m).
func WithQuiet(d time.Duration) Option { return func(m *Module) { m.quiet = d } }

// New returns an unmounted janitor.
func New(opts ...Option) *Module {
	m := &Module{
		interval: defaultInterval, quiet: defaultQuiet, now: time.Now,
		slots: make(chan struct{}, parallel), failures: map[string]failure{}, busy: map[string]bool{},
	}
	for _, o := range opts {
		o(m)
	}
	return m
}

var _ module.Module = (*Module)(nil)

// Name identifies this module.
func (m *Module) Name() string { return "streamjanitor" }

// Subscriptions returns none; the sweep is timer-driven.
func (m *Module) Subscriptions() []host.Subscription { return nil }

// Mount captures the providers. A datastore without durable replication
// streams has nothing to release, so the module then stays idle.
func (m *Module) Mount(ctx context.Context, d module.Deps) error {
	store, ok := d.DataStore.(streamrelease.Store)
	if !ok || d.Worker == nil {
		return nil
	}
	m.releaser = streamrelease.Releaser{Store: store, Worker: d.Worker, Config: resolveConfig(d.Secrets)}
	m.mx = d.Metrics
	m.mx.Started(ctx, telemetry.StreamJanitor)
	if d.Log != nil {
		m.log = d.Log.With(filament.Field{Key: "component", Value: "streamjanitor"})
	}
	return nil
}

func resolveConfig(secrets filament.Secrets) func(context.Context, filament.Connection) (map[string]any, error) {
	return func(ctx context.Context, c filament.Connection) (map[string]any, error) {
		spec := filament.RunSpec{
			Tenant: filament.TenantID(c.Tenant),
			Source: filament.Ref{Connector: c.Connector, Config: c.Config, SecretRefs: c.SecretRefs},
		}
		if err := runner.ResolveConfigRefs(ctx, secrets, &spec); err != nil {
			return nil, err
		}
		return spec.Source.Config, nil
	}
}

// Start sweeps at once and then on every tick until ctx ends.
func (m *Module) Start(ctx context.Context) {
	if m.releaser.Store == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(m.interval)
		defer ticker.Stop()
		for {
			if err := m.dispatch(ctx); err != nil && ctx.Err() == nil && m.log != nil {
				m.log.Error("replication stream sweep failed", err,
					filament.Field{Key: "event.name", Value: "streamjanitor.sweep.failed"})
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// Sweep retires the streams no run can continue from, then releases every
// retired consumer that is due, and waits for those releases. A release that
// fails is logged and retried with backoff, not returned.
func (m *Module) Sweep(ctx context.Context) error {
	err := m.dispatch(ctx)
	m.releases.Wait()
	return err
}

// dispatch is one pass that does not wait for its releases, so a slow source
// never delays the next pass. A source still being released is skipped.
func (m *Module) dispatch(ctx context.Context) error {
	if m.releaser.Store == nil {
		return nil
	}
	retired, retireErr := m.releaser.Store.RetireReleasableReplicationStreams(ctx, filament.ReplicationStreamReleaseFilter{Quiet: m.quiet})
	if retired > 0 && m.log != nil {
		m.log.Info("replication streams retired",
			filament.Field{Key: "event.name", Value: "streamjanitor.streams.retired"},
			filament.Field{Key: "streams", Value: retired})
	}
	streams, err := m.releaser.Store.ListUnreleasedReplicationStreams(ctx, filament.ReplicationStreamReleaseFilter{})
	if err != nil {
		return errors.Join(retireErr, err)
	}

	sources := map[string][]filament.ReplicationStream{}
	for _, stream := range m.due(streams) {
		sources[stream.SourceConnectionID] = append(sources[stream.SourceConnectionID], stream)
	}
	for source, batch := range sources {
		if !m.claim(source) {
			continue
		}
		m.releases.Add(1)
		go func() {
			defer m.releases.Done()
			defer m.unclaim(source)
			for _, stream := range batch {
				select {
				case m.slots <- struct{}{}:
				case <-ctx.Done():
					return
				}
				m.release(ctx, stream)
				<-m.slots
			}
		}()
	}
	return retireErr
}

func (m *Module) claim(source string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy[source] {
		return false
	}
	m.busy[source] = true
	return true
}

func (m *Module) unclaim(source string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.busy, source)
}

// due drops the streams still backing off and forgets the retry state of those
// no longer listed.
func (m *Module) due(streams []filament.ReplicationStream) []filament.ReplicationStream {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	listed := make(map[string]failure, len(m.failures))
	out := make([]filament.ReplicationStream, 0, len(streams))
	for _, stream := range streams {
		f, failed := m.failures[stream.ID]
		if failed {
			listed[stream.ID] = f
		}
		if !failed || !now.Before(f.next) {
			out = append(out, stream)
		}
	}
	m.failures = listed
	return out
}

func (m *Module) release(ctx context.Context, stream filament.ReplicationStream) {
	releaseCtx, cancel := context.WithTimeout(ctx, releaseWait)
	defer cancel()
	released, err := m.releaser.Release(releaseCtx, stream)
	switch {
	case err == nil:
		m.forget(stream.ID)
		if released {
			m.mx.StreamReleased(ctx)
			m.logRelease(stream)
		}
	case ctx.Err() != nil:
		// Shutting down; the next process retries.
	case errors.Is(err, streamrelease.ErrCredentialsGone):
		m.abandon(ctx, stream, err)
	default:
		retryIn := m.backOff(stream.ID)
		m.mx.StreamReleaseFailed(ctx)
		if m.log != nil {
			m.log.Warn("replication consumer not released; it keeps retaining the source's change log",
				append(streamFields("streamjanitor.stream.release_failed", stream),
					filament.Field{Key: "retry_in_seconds", Value: int(retryIn.Seconds())},
					filament.Field{Key: "error", Value: err.Error()})...)
		}
	}
}

// abandon stops retrying a consumer that can no longer be reached, naming it
// so an operator can drop it on the source.
func (m *Module) abandon(ctx context.Context, stream filament.ReplicationStream, cause error) {
	if err := m.releaser.Store.MarkReplicationStreamCleaned(ctx, stream.ID); err != nil {
		m.backOff(stream.ID)
		if m.log != nil {
			m.log.Error("replication stream release could not be recorded", err,
				streamFields("streamjanitor.stream.mark_failed", stream)...)
		}
		return
	}
	m.forget(stream.ID)
	m.mx.StreamReleaseFailed(ctx)
	if m.log != nil {
		m.log.Warn("replication consumer must be dropped on the source by hand",
			append(streamFields("streamjanitor.stream.abandoned", stream),
				filament.Field{Key: "error", Value: cause.Error()})...)
	}
}

func (m *Module) logRelease(stream filament.ReplicationStream) {
	if m.log != nil {
		m.log.Info("replication consumer released", streamFields("streamjanitor.stream.released", stream)...)
	}
}

func (m *Module) backOff(stream string) time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	attempts := m.failures[stream].attempts + 1
	delay := m.interval
	for i := 1; i < attempts && delay < maxBackoff; i++ {
		delay *= 2
	}
	delay = min(delay, maxBackoff)
	m.failures[stream] = failure{attempts: attempts, next: m.now().Add(delay)}
	return delay
}

func (m *Module) forget(stream string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.failures, stream)
}

func streamFields(event string, stream filament.ReplicationStream) []filament.Field {
	return []filament.Field{
		{Key: "event.name", Value: event},
		{Key: "tenant_id", Value: string(stream.Tenant)},
		{Key: "pipeline_id", Value: stream.PipelineID},
		{Key: "replication_stream_id", Value: stream.ID},
		{Key: "consumer_name", Value: stream.ConsumerName},
		{Key: "source_connection_id", Value: stream.SourceConnectionID},
	}
}
