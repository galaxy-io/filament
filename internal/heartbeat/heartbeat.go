// Package heartbeat publishes periodic run.heartbeat facts while a bounded run
// executes, both to report cgroup resource usage when available and to advance
// RunState.UpdatedAt so the control-plane reaper can distinguish live runs
// from dead workers under any dispatch mode.
package heartbeat

import (
	"context"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/internal/usage"
	"github.com/galaxy-io/filament/telemetry"
)

const defaultHeartbeatSeconds = 30

var (
	sharedProcessCPUMu  sync.Mutex
	sharedLastCPU       float64
	sharedLastCPUSeeded bool
)

// Emitter publishes periodic run.heartbeat facts for one active run.
type Emitter struct {
	bus           eventbus.Bus
	mx            *telemetry.Set
	log           filament.Logger
	tenant        filament.TenantID
	run           filament.RunID
	pipeline      string
	sharedProcess bool

	readUsage func() (usage.Sample, bool)
	lastCPU   float64
}

// New constructs a heartbeat emitter for a dedicated one-run worker process.
func New(
	bus eventbus.Bus,
	mx *telemetry.Set,
	log filament.Logger,
	tenant filament.TenantID,
	run filament.RunID,
	pipeline string,
) *Emitter {
	return newEmitter(bus, mx, log, tenant, run, pipeline, false, usage.Read)
}

// NewSharedProcess constructs a heartbeat emitter for an in-process dispatched
// run sharing its cgroup with other runs. Because cgroup CPU counters are
// process-wide rather than run-scoped, emitted HeartbeatEvents leave
// CPUSeconds unset (0) so RunState.CPUSeconds does not overstate or merge
// overlapping runs.
func NewSharedProcess(
	bus eventbus.Bus,
	mx *telemetry.Set,
	log filament.Logger,
	tenant filament.TenantID,
	run filament.RunID,
	pipeline string,
) *Emitter {
	return newEmitter(bus, mx, log, tenant, run, pipeline, true, usage.Read)
}

func newEmitter(
	bus eventbus.Bus,
	mx *telemetry.Set,
	log filament.Logger,
	tenant filament.TenantID,
	run filament.RunID,
	pipeline string,
	sharedProcess bool,
	readUsage func() (usage.Sample, bool),
) *Emitter {
	if readUsage == nil {
		readUsage = usage.Read
	}
	var baselineCPU float64
	if sharedProcess {
		sharedProcessCPUMu.Lock()
		if !sharedLastCPUSeeded {
			if s, ok := readUsage(); ok {
				sharedLastCPU = s.CPUSeconds
				sharedLastCPUSeeded = true
			}
		}
		baselineCPU = sharedLastCPU
		sharedProcessCPUMu.Unlock()
	} else if s, ok := readUsage(); ok {
		baselineCPU = s.CPUSeconds
	}
	return &Emitter{
		bus:           bus,
		mx:            mx,
		log:           log,
		tenant:        tenant,
		run:           run,
		pipeline:      pipeline,
		sharedProcess: sharedProcess,
		readUsage:     readUsage,
		lastCPU:       baselineCPU,
	}
}

// Interval returns HEARTBEAT_SECONDS or the 30s default.
func Interval() time.Duration {
	if v := os.Getenv("HEARTBEAT_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return defaultHeartbeatSeconds * time.Second
}

// Start launches the periodic heartbeat loop. Each interval tick emits a
// run.heartbeat fact even when cgroup metrics are unavailable so long-lived
// worker processes refresh RunState.UpdatedAt. On stop, one final usage sample
// is emitted only when cgroup usage is readable and the context is still live.
func (h *Emitter) Start(ctx context.Context, every time.Duration) (stop func()) {
	if h == nil || h.bus == nil || every <= 0 {
		return func() {}
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				h.beat(ctx, true)
			}
		}
	}()
	return func() {
		close(done)
		<-finished
		if ctx.Err() == nil {
			h.beat(ctx, false)
		}
	}
}

func (h *Emitter) beat(ctx context.Context, livenessTick bool) {
	read := h.readUsage
	if read == nil {
		read = usage.Read
	}
	s, ok := read()
	if !ok && !livenessTick {
		return
	}
	var ev events.HeartbeatEvent
	if ok {
		ev = events.HeartbeatEvent{
			MemoryBytes:     s.MemoryBytes,
			MemoryPeakBytes: s.MemoryPeakBytes,
		}
		if !h.sharedProcess {
			ev.CPUSeconds = s.CPUSeconds
		}
	}
	err := events.Emit(ctx, h.bus, events.Heartbeat,
		events.Envelope{Tenant: h.tenant, Run: h.run, At: time.Now()},
		ev)
	if err != nil && h.log != nil {
		h.log.Warn("heartbeat not published",
			filament.Field{Key: "event.name", Value: "worker.heartbeat.publish_failed"},
			filament.Field{Key: "error", Value: err.Error()})
	} else if h.log != nil {
		h.log.Trace("heartbeat published",
			filament.Field{Key: "event.name", Value: "worker.heartbeat.published"},
			filament.Field{Key: "cpu_seconds", Value: ev.CPUSeconds},
			filament.Field{Key: "memory_bytes", Value: ev.MemoryBytes},
			filament.Field{Key: "memory_peak_bytes", Value: ev.MemoryPeakBytes})
	}
	if !ok {
		return
	}
	if h.sharedProcess {
		sharedProcessCPUMu.Lock()
		if !sharedLastCPUSeeded {
			sharedLastCPU = s.CPUSeconds
			sharedLastCPUSeeded = true
		}
		delta := max(0, s.CPUSeconds-sharedLastCPU)
		if s.CPUSeconds > sharedLastCPU {
			sharedLastCPU = s.CPUSeconds
		}
		sharedProcessCPUMu.Unlock()
		h.mx.WorkerUsage(ctx, h.pipeline, delta, s.MemoryBytes)
		return
	}
	h.mx.WorkerUsage(ctx, h.pipeline, max(0, s.CPUSeconds-h.lastCPU), s.MemoryBytes)
	h.lastCPU = s.CPUSeconds
}
