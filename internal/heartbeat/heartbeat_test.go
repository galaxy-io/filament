package heartbeat

import (
	"context"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/internal/usage"
	"github.com/galaxy-io/filament/telemetry"
)

type recordingBackend struct {
	mu       sync.Mutex
	counters map[string]float64
	gauges   map[string]float64
}

func newRecordingBackend() *recordingBackend {
	return &recordingBackend{counters: map[string]float64{}, gauges: map[string]float64{}}
}

func (b *recordingBackend) Counter(d telemetry.Desc) telemetry.Counter {
	return recordingCounter{b: b, name: d.Name}
}

func (b *recordingBackend) Gauge(d telemetry.Desc) telemetry.Gauge {
	return recordingGauge{b: b, name: d.Name}
}

func (b *recordingBackend) Histogram(telemetry.Desc) telemetry.Histogram {
	return recordingHistogram{}
}

type recordingCounter struct {
	b    *recordingBackend
	name string
}

func (c recordingCounter) Add(_ context.Context, v float64, _ ...string) {
	c.b.mu.Lock()
	c.b.counters[c.name] += v
	c.b.mu.Unlock()
}

type recordingGauge struct {
	b    *recordingBackend
	name string
}

func (g recordingGauge) Set(_ context.Context, v float64, _ ...string) {
	g.b.mu.Lock()
	g.b.gauges[g.name] = v
	g.b.mu.Unlock()
}

type recordingHistogram struct{}

func (recordingHistogram) Observe(context.Context, float64, ...string) {}

func TestEmitterPublishesLivenessBeatsWithoutCgroupUsage(t *testing.T) {
	bus := inproc.New()
	sub, err := bus.Subscribe(events.RunPattern("tenant-1", "run-1"), eventbus.SubOpts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()

	em := newEmitter(bus, nil, nil, "tenant-1", "run-1", "pipe-1", false, func() (usage.Sample, bool) {
		return usage.Sample{}, false
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := em.Start(ctx, 15*time.Millisecond)

	select {
	case msg := <-sub.C():
		fact, decErr := events.Decode(msg)
		_ = msg.Ack()
		if decErr != nil || fact.Name != events.Heartbeat.Name() {
			t.Fatalf("fact = %#v, err = %v; want run.heartbeat", fact, decErr)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for liveness heartbeat without cgroup usage")
	}
	stop()
}

func TestEmitterSeedsInitialCPUBaselineOnConstruction(t *testing.T) {
	bus := inproc.New()
	backend := newRecordingBackend()
	mx := telemetry.New(backend)
	samples := []usage.Sample{
		{CPUSeconds: 42.0, MemoryBytes: 1024},
		{CPUSeconds: 43.5, MemoryBytes: 2048},
		{CPUSeconds: 45.0, MemoryBytes: 4096},
	}
	idx := 0
	em := newEmitter(bus, mx, nil, "tenant-1", "run-1", "pipe-1", false, func() (usage.Sample, bool) {
		s := samples[idx]
		if idx+1 < len(samples) {
			idx++
		}
		return s, true
	})

	em.beat(context.Background(), true)
	em.beat(context.Background(), false)

	got := backend.counters["filament.worker.cpu.time"]
	if math.Abs(got-3.0) > 1e-9 {
		t.Fatalf("cpu counter delta = %v, want 3.0 (seeded from initial 42.0 baseline)", got)
	}
}

func TestSharedProcessEmitterOmitsCgroupUsageAndPipelineMetrics(t *testing.T) {
	bus := inproc.New()
	sub, err := bus.Subscribe(events.SubjectPattern(events.Heartbeat), eventbus.SubOpts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()

	backend := newRecordingBackend()
	mx := telemetry.New(backend)

	read := func() (usage.Sample, bool) {
		return usage.Sample{CPUSeconds: 12.5, MemoryBytes: 2048, MemoryPeakBytes: 4096}, true
	}

	em1 := newEmitter(bus, mx, nil, "tenant-1", "run-1", "pipe-1", true, read)
	em2 := newEmitter(bus, mx, nil, "tenant-1", "run-2", "pipe-2", true, read)

	em1.beat(context.Background(), true)
	em2.beat(context.Background(), true)
	// Final stop sample (livenessTick=false) must not emit an extra empty event for shared-process runs.
	em1.beat(context.Background(), false)

	for i := 0; i < 2; i++ {
		select {
		case msg := <-sub.C():
			fact, decErr := events.Decode(msg)
			_ = msg.Ack()
			if decErr != nil || fact.Name != events.Heartbeat.Name() {
				t.Fatalf("fact = %#v, err = %v; want run.heartbeat", fact, decErr)
			}
			d, ok := fact.Data.(events.HeartbeatEvent)
			if !ok {
				t.Fatalf("fact.Data = %T, want events.HeartbeatEvent", fact.Data)
			}
			if d.CPUSeconds != 0 || d.MemoryBytes != 0 || d.MemoryPeakBytes != 0 {
				t.Fatalf("shared-process HeartbeatEvent = %+v, want all cgroup usage fields omitted (0)", d)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for shared-process heartbeat event")
		}
	}
	select {
	case msg := <-sub.C():
		_ = msg.Ack()
		t.Fatalf("unexpected extra heartbeat emitted on stop for shared-process emitter: %#v", msg)
	default:
	}

	if got := backend.counters["filament.worker.cpu.time"]; got != 0 {
		t.Fatalf("shared-process pipeline cpu metric = %v, want 0 (omitted)", got)
	}
	if _, recorded := backend.gauges["filament.worker.memory.usage"]; recorded {
		t.Fatalf("shared-process pipeline memory metric was recorded (%v), want omitted", backend.gauges["filament.worker.memory.usage"])
	}
}

func TestDedicatedEmitterRetainsCPUAndMemoryFields(t *testing.T) {
	bus := inproc.New()
	sub, err := bus.Subscribe(events.SubjectPattern(events.Heartbeat), eventbus.SubOpts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()

	backend := newRecordingBackend()
	mx := telemetry.New(backend)

	samples := []usage.Sample{
		{CPUSeconds: 10.0, MemoryBytes: 1024, MemoryPeakBytes: 2048},
		{CPUSeconds: 13.0, MemoryBytes: 4096, MemoryPeakBytes: 8192},
	}
	idx := 0
	em := newEmitter(bus, mx, nil, "tenant-1", "run-1", "pipe-1", false, func() (usage.Sample, bool) {
		s := samples[idx]
		if idx+1 < len(samples) {
			idx++
		}
		return s, true
	})

	em.beat(context.Background(), true)

	select {
	case msg := <-sub.C():
		fact, decErr := events.Decode(msg)
		_ = msg.Ack()
		if decErr != nil || fact.Name != events.Heartbeat.Name() {
			t.Fatalf("fact = %#v, err = %v; want run.heartbeat", fact, decErr)
		}
		d, ok := fact.Data.(events.HeartbeatEvent)
		if !ok {
			t.Fatalf("fact.Data = %T, want events.HeartbeatEvent", fact.Data)
		}
		if d.CPUSeconds != 13.0 || d.MemoryBytes != 4096 || d.MemoryPeakBytes != 8192 {
			t.Fatalf("dedicated HeartbeatEvent = %+v, want {13 4096 8192}", d)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for dedicated heartbeat event")
	}
	if got := backend.counters["filament.worker.cpu.time"]; math.Abs(got-3.0) > 1e-9 {
		t.Fatalf("dedicated cpu metric = %v, want 3.0", got)
	}
	if got := backend.gauges["filament.worker.memory.usage"]; got != 4096 {
		t.Fatalf("dedicated memory metric = %v, want 4096", got)
	}
}
