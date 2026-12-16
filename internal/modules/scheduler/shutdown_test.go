package scheduler

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	_ "github.com/galaxy-io/filament/connectors/sample"
	_ "github.com/galaxy-io/filament/connectors/stdout"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/module"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/worker"
)

// stopOnPublish delivers the shutdown signal between the run insert and its
// trigger. The wrapped bus then sees the canceled context itself.
type stopOnPublish struct {
	eventbus.Bus
	stop context.CancelFunc
}

func (b stopOnPublish) Publish(ctx context.Context, subject string, payload any) error {
	b.stop()
	return b.Bus.Publish(ctx, subject, payload)
}

// A control plane stopped between persisting a scheduled run and publishing
// its run.requested must not leave the schedule unable to fire again.
func TestScheduleFiresAgainAfterShutdownMidSubmit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		overlap filament.OverlapPolicy
		stop    bool
	}{
		{"skip, no shutdown", filament.OverlapSkip, false},
		{"allow, shutdown mid submit", filament.OverlapAllow, true},
		{"skip, shutdown mid submit", filament.OverlapSkip, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, err := sqlite.Open(filepath.Join(t.TempDir(), "f.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			due := time.Date(2026, 1, 1, 3, 0, 0, 0, time.UTC)
			st := seedSchedule(t, store, tc.overlap, due)

			bus := inproc.New()
			sub, err := bus.Subscribe(events.SubjectPattern(events.RunRequested), eventbus.SubOpts{})
			if err != nil {
				t.Fatal(err)
			}
			mount := func(b eventbus.Bus) *Module {
				m := New(store)
				if err := m.Mount(ctx, module.Deps{Bus: b, DataStore: store, Worker: worker.Local(registry.DefaultSources, registry.DefaultSinks)}); err != nil {
					t.Fatal(err)
				}
				return m
			}

			first, stop := context.WithCancel(ctx)
			defer stop()
			firstBus := eventbus.Bus(bus)
			if tc.stop {
				firstBus = stopOnPublish{bus, stop}
			}
			if _, err := mount(firstBus).runDue(first, due.Add(time.Second)); err != nil && !tc.stop {
				t.Fatal(err)
			}

			// The replacement process runs with a healthy bus and the same store.
			second := mount(bus)
			fired := 0
			for day := range 30 {
				n, err := second.runDue(ctx, due.AddDate(0, 0, day).Add(10*time.Minute))
				if err != nil {
					t.Logf("day %d: %v", day, err)
				}
				fired += n
			}
			t.Logf("occurrences fired after the restart: %d", fired)

			select {
			case <-sub.C():
			default:
				got, err := store.LoadSchedule(ctx, filament.DefaultTenantID, st)
				t.Fatalf("no run.requested in 30 daily occurrences; schedule = %+v, load error = %v", got, err)
			}
		})
	}
}

func seedSchedule(t *testing.T, store *sqlite.Store, overlap filament.OverlapPolicy, due time.Time) filament.ScheduleID {
	t.Helper()
	ctx := t.Context()
	tenant := string(filament.DefaultTenantID)
	src, snk, pipe := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, c := range []filament.Connection{
		{ID: src, Tenant: tenant, Kind: filament.ConnectorKindSource, Name: "src", Connector: "sample"},
		{ID: snk, Tenant: tenant, Kind: filament.ConnectorKindSink, Name: "snk", Connector: "stdout"},
	} {
		if _, err := store.CreateConnection(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: pipe, TenantId: tenant, Name: "daily"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreatePipelineVersion(ctx, filament.DefaultTenantID, pipe, &ingestionv1.PipelineVersion{Graph: &ingestionv1.PipelineGraph{
		Nodes: []*ingestionv1.PipelineNode{
			{Id: "src", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, ConnectionId: src},
			{Id: "snk", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, ConnectionId: snk},
		},
		Edges: []*ingestionv1.PipelineEdge{{FromNode: "src", ToNode: "snk", Resource: "users", WriteMode: ingestionv1.WriteMode_WRITE_MODE_APPEND}},
	}}); err != nil {
		t.Fatal(err)
	}
	id := filament.ScheduleID(uuid.NewString())
	if err := store.SaveSchedule(ctx, filament.ScheduleState{
		ID: id, Enabled: true, NextFire: &due, CreatedAt: due.Add(-time.Hour),
		Spec: filament.ScheduleSpec{Tenant: filament.DefaultTenantID, PipelineID: pipe, Cron: "0 3 * * *", Timezone: "UTC", Overlap: overlap, Enabled: true},
	}); err != nil {
		t.Fatal(err)
	}
	return id
}
