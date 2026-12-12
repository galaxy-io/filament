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

func TestSharedProcessEmitterLeavesRunCPUSecondsUnset(t *testing.T) {
	sharedProcessCPUMu.Lock()
	sharedLastCPU = 0
	sharedLastCPUSeeded = false
	sharedProcessCPUMu.Unlock()

	bus := inproc.New()
	sub, err := bus.Subscribe(events.SubjectPattern(events.Heartbeat), eventbus.SubOpts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()

	backend := newRecordingBackend()
	mx := telemetry.New(backend)

	var mu sync.Mutex
	currentCPU := 10.0
	read := func() (usage.Sample, bool) {
		mu.Lock()
		defer mu.Unlock()
		return usage.Sample{CPUSeconds: currentCPU, MemoryBytes: 2048, MemoryPeakBytes: 4096}, true
	}

	em1 := newEmitter(bus, mx, nil, "tenant-1", "run-1", "pipe-1", true, read)
	em2 := newEmitter(bus, mx, nil, "tenant-1", "run-2", "pipe-2", true, read)

	mu.Lock()
	currentCPU = 12.5
	mu.Unlock()

	em1.beat(context.Background(), true)
	em2.beat(context.Background(), true)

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
			if d.CPUSeconds != 0 {
				t.Fatalf("shared-process HeartbeatEvent.CPUSeconds = %v, want 0 (unset)", d.CPUSeconds)
			}
			if d.MemoryBytes != 2048 || d.MemoryPeakBytes != 4096 {
				t.Fatalf("memory fields = (%d, %d), want (2048, 4096)", d.MemoryBytes, d.MemoryPeakBytes)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for shared-process heartbeat event")
		}
	}

	got := backend.counters["filament.worker.cpu.time"]
	if math.Abs(got-2.5) > 1e-9 {
		t.Fatalf("shared process cpu counter delta = %v, want 2.5 (no double-count across overlapping runs)", got)
	}
}
