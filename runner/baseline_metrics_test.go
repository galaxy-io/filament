package runner

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/streamkit"
	"github.com/galaxy-io/filament/telemetry"
)

// recordingBackend keeps what counters added and gauges last held, by metric
// name and attribute values.
type recordingBackend struct{ values map[string]float64 }

func (b *recordingBackend) Counter(d telemetry.Desc) telemetry.Counter {
	return recordingInstrument{b, d.Name, true}
}

func (*recordingBackend) Histogram(telemetry.Desc) telemetry.Histogram { return recordingInstrument{} }

func (b *recordingBackend) Gauge(d telemetry.Desc) telemetry.Gauge {
	return recordingInstrument{b, d.Name, false}
}

type recordingInstrument struct {
	b    *recordingBackend
	name string
	adds bool
}

func (i recordingInstrument) Add(_ context.Context, v float64, values ...string) {
	i.b.values[strings.Join(append([]string{i.name}, values...), ",")] += v
}

func (i recordingInstrument) Set(_ context.Context, v float64, values ...string) {
	i.b.values[strings.Join(append([]string{i.name}, values...), ",")] = v
}

func (recordingInstrument) Observe(context.Context, float64, ...string) {}

func TestMeasureBaselinesCountsLandedWindows(t *testing.T) {
	backend := &recordingBackend{values: map[string]float64{}}
	cfg := ContinuousConfig{Metrics: telemetry.New(backend), Spec: filament.RunSpec{PipelineID: "p"}}
	log := filament.DomainKey{Domain: "mysql/server", Incarnation: "1"}
	cursor := func(seq int, done bool) filament.Position {
		t.Helper()
		// A planned cursor is the zero one.
		var c streamkit.BaselineCursor
		if seq > 0 {
			c = streamkit.BaselineCursor{Generation: 1, Seq: seq, Done: done}
			if err := c.Encode(map[string]string{"id": "a"}, map[string]string{}); err != nil {
				t.Fatal(err)
			}
		}
		p, err := c.Position("test.baseline")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	at := time.Unix(1700000000, 0)
	// A log epoch carries no cursor, and a planned baseline one with no
	// sequence: neither landed a window.
	measureBaselines(t.Context(), cfg, filament.Coverage{Positions: filament.DomainPositions{log: {Codec: "test.log", Value: []byte("1")}}}, at)
	measureBaselines(t.Context(), cfg, filament.Coverage{Positions: filament.DomainPositions{streamkit.BaselineDomain(log, "later"): cursor(0, false)}}, at)
	if len(backend.values) != 0 {
		t.Fatalf("recorded %v for epochs that landed no window", backend.values)
	}
	measureBaselines(t.Context(), cfg, filament.Coverage{Positions: filament.DomainPositions{log: {Codec: "test.log", Value: []byte("2")}, streamkit.BaselineDomain(log, "orders"): cursor(1, false)}}, at)
	measureBaselines(t.Context(), cfg, filament.Coverage{Positions: filament.DomainPositions{streamkit.BaselineDomain(log, "orders"): cursor(2, false)}}, at.Add(time.Minute))
	if got := backend.values["filament.stream.baseline.windows,p,orders"]; got != 2 {
		t.Fatalf("windows = %v, want 2", got)
	}
	if got := backend.values["filament.stream.baseline.window.time,p,orders"]; got != float64(at.Add(time.Minute).Unix()) {
		t.Fatalf("window time = %v, want the last window's", got)
	}
	measureBaselines(t.Context(), cfg, filament.Coverage{Positions: filament.DomainPositions{streamkit.BaselineDomain(log, "orders"): cursor(3, true)}}, at.Add(2*time.Minute))
	if got := backend.values["filament.stream.baseline.window.time,p,orders"]; got != 0 {
		t.Fatalf("window time of a done baseline = %v, want 0", got)
	}
}
