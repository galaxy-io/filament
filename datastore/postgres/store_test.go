package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/datastore/postgres"
)

const (
	tenantA          = "11111111-1111-4111-8111-111111111111"
	runOne           = "20000000-0000-4000-8000-000000000001"
	runHighWater     = "20000000-0000-4000-8000-000000000002"
	missingRun       = "20000000-0000-4000-8000-000000000099"
	runReaped        = "20000000-0000-4000-8000-000000000003"
	scheduleOne      = "30000000-0000-4000-8000-000000000001"
	scheduleDeleted  = "30000000-0000-4000-8000-000000000002"
	scheduleReaped   = "30000000-0000-4000-8000-000000000003"
	pipelineSchedule = "40000000-0000-4000-8000-000000000001"
	pipelineDeleted  = "40000000-0000-4000-8000-000000000002"
	pipelineOne      = "40000000-0000-4000-8000-000000000003"
	pipelineReaped   = "40000000-0000-4000-8000-000000000004"
	missingPipeline  = "40000000-0000-4000-8000-000000000099"
	connectionOne    = "50000000-0000-4000-8000-000000000001"
	connectionTwo    = "50000000-0000-4000-8000-000000000002"
	replicationOne   = "60000000-0000-4000-8000-000000000001"
	replicationTwo   = "60000000-0000-4000-8000-000000000002"
	runSortCompleted = "20000000-0000-4000-8000-000000000011"
	runSortRunning   = "20000000-0000-4000-8000-000000000012"
	runSortCancelled = "20000000-0000-4000-8000-000000000013"
	runSortScheduled = "20000000-0000-4000-8000-000000000014"
	runCancelStamp   = "20000000-0000-4000-8000-000000000015"
	runPauseStamp    = "20000000-0000-4000-8000-000000000016"
	runPending       = "20000000-0000-4000-8000-000000000017"
	runPromoted      = "20000000-0000-4000-8000-000000000018"
	schedulePruned   = "30000000-0000-4000-8000-000000000004"
	pipelinePruned   = "40000000-0000-4000-8000-000000000005"
)

// testDSN returns the DSN from FILAMENT_TEST_POSTGRES_DSN, or skips the test.
func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("FILAMENT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("FILAMENT_TEST_POSTGRES_DSN not set; skipping Postgres integration test")
	}
	return dsn
}

func newTestStore(t *testing.T) *postgres.Store {
	t.Helper()
	dsn := testDSN(t)

	sqlDB, err := postgres.NewSQLDB(dsn)
	if err != nil {
		t.Fatalf("NewSQLDB: %v", err)
	}
	defer sqlDB.Close()
	if err := postgres.Migrate(sqlDB); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	ctx := context.Background()
	pool, err := postgres.NewPool(ctx, dsn)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)

	// wipe between tests so each test starts from a clean slate against the
	// same long-lived container/schema.
	for _, table := range []string{"webhook_endpoints", "stream_epochs", "stream_attempts", "secrets", "run_dedup_seen", "pipeline_resource_checkpoints", "run_resource_checkpoints", "run_resource_states", "replication_stream_resources", "runs", "replication_streams", "schedules", "pipelines", "connections", "users", "tenants"} {
		if table == "runs" {
			// Release current-run references after deleting continuous history.
			if _, err := pool.Exec(ctx, "UPDATE replication_streams SET current_run_id=NULL, run_spec=NULL, desired_revision=0, desired_state='stopped', last_epoch=0"); err != nil {
				t.Fatalf("clear stream execution: %v", err)
			}
		}
		if _, err := pool.Exec(ctx, "DELETE FROM "+table); err != nil {
			t.Fatalf("truncate %s: %v", table, err)
		}
	}

	store := postgres.New(pool)
	if err := store.EnsureTenant(ctx, tenantA, "Tenant A"); err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}
	return store
}

func TestStore_RunLifecycle(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	run := filament.RunState{
		Run:    runOne,
		Tenant: tenantA,
		Status: filament.RunRequested,
		Request: filament.RunRequest{
			Tenant:         tenantA,
			Source:         filament.Ref{Connector: "postgres", Config: map[string]any{"dsn": "ref:pg-dsn"}},
			Sink:           filament.Ref{Connector: "stdout"},
			IngestionTypes: map[string]filament.IngestionType{"": filament.IngestionFullReplace},
		},
		Resources: []filament.ResourceState{
			{Resource: "orders", Enabled: true, Status: filament.RunRunning, Records: 10},
		},
		StartedAt: time.Now().Truncate(time.Microsecond),
	}

	if err := store.SaveRun(ctx, run); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}

	got, err := store.LoadRun(ctx, tenantA, runOne)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if got.Tenant != tenantA || got.Request.Source.Connector != "postgres" {
		t.Fatalf("unexpected run: %+v", got)
	}
	if len(got.Resources) != 1 || got.Resources[0].Resource != "orders" || got.Resources[0].Records != 10 {
		t.Fatalf("unexpected resources: %+v", got.Resources)
	}

	if _, err := store.LoadRun(ctx, tenantA, missingRun); err == nil {
		t.Fatal("expected ErrNotFound for missing run")
	}

	runs, _, err := store.ListRuns(ctx, filament.RunFilter{Tenant: tenantA})
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(runs))
	}

	cp := filament.NewCheckpoint("orders").Set("page", 3)
	if err := store.SaveCheckpoint(ctx, tenantA, runOne, cp); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	loaded, err := store.LoadCheckpoint(ctx, tenantA, runOne, "orders")
	if err != nil {
		t.Fatalf("LoadCheckpoint: %v", err)
	}
	if loaded.Int("page") != 3 {
		t.Fatalf("expected page=3, got %d", loaded.Int("page"))
	}

	seenBefore, err := store.DedupSeen(ctx, tenantA, runOne, 42)
	if err != nil {
		t.Fatalf("DedupSeen: %v", err)
	}
	if seenBefore {
		t.Fatal("expected first DedupSeen call to report unseen")
	}
	seenAfter, err := store.DedupSeen(ctx, tenantA, runOne, 42)
	if err != nil {
		t.Fatalf("DedupSeen: %v", err)
	}
	if !seenAfter {
		t.Fatal("expected second DedupSeen call to report already seen")
	}

	hw, ok, err := store.DedupHighWater(ctx, tenantA, runOne)
	if err != nil {
		t.Fatalf("DedupHighWater: %v", err)
	}
	if !ok || hw != 42 {
		t.Fatalf("DedupHighWater = (%d, %t), want (42, true)", hw, ok)
	}
	_, ok, err = store.DedupHighWater(ctx, tenantA, "20000000-0000-4000-8000-0000000000ff")
	if err != nil {
		t.Fatalf("DedupHighWater for unseen run: %v", err)
	}
	if ok {
		t.Fatal("expected no high-water mark for a run with no dedup row")
	}
}

// TestStore_DedupSeenHighWaterMark verifies the high-water-mark semantics:
// run_dedup_seen holds one row per (tenant, run), not one per fact, so it must
// treat any seq at or below the highest one already applied as "seen" — not
// just an exact repeat of the same seq — and correctly advance past it for a
// genuinely new, higher seq.
func TestStore_DedupSeenHighWaterMark(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	if err := store.SaveRun(ctx, filament.RunState{Run: runHighWater, Tenant: tenantA, Request: filament.RunRequest{Tenant: tenantA}}); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}

	seen, err := store.DedupSeen(ctx, tenantA, runHighWater, 10)
	if err != nil {
		t.Fatalf("DedupSeen(10): %v", err)
	}
	if seen {
		t.Fatal("expected seq 10 to be unseen (first fact for this run)")
	}

	seen, err = store.DedupSeen(ctx, tenantA, runHighWater, 20)
	if err != nil {
		t.Fatalf("DedupSeen(20): %v", err)
	}
	if seen {
		t.Fatal("expected seq 20 to be unseen (advances the mark past 10)")
	}

	// A redelivered lower seq (not just an exact repeat) must be treated as
	// already applied — this is the point of the high-water mark.
	seen, err = store.DedupSeen(ctx, tenantA, runHighWater, 15)
	if err != nil {
		t.Fatalf("DedupSeen(15): %v", err)
	}
	if !seen {
		t.Fatal("expected seq 15 to be reported already-seen (below the mark of 20)")
	}

	seen, err = store.DedupSeen(ctx, tenantA, runHighWater, 25)
	if err != nil {
		t.Fatalf("DedupSeen(25): %v", err)
	}
	if seen {
		t.Fatal("expected seq 25 to be unseen (advances the mark past 20)")
	}
}

func TestStore_ScheduleClaimDue(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	if _, err := store.CreatePipeline(ctx, &ingestionv1.Pipeline{
		Id: pipelineSchedule, TenantId: tenantA, Name: "scheduled",
	}); err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}

	past := time.Now().Add(-time.Minute)
	sched := filament.ScheduleState{
		ID: scheduleOne,
		Spec: filament.ScheduleSpec{
			Tenant:     tenantA,
			PipelineID: pipelineSchedule,
			Cron:       "* * * * *",
		},
		Enabled:   true,
		NextFire:  &past,
		CreatedAt: time.Now().Truncate(time.Microsecond),
	}
	if err := store.SaveSchedule(ctx, sched); err != nil {
		t.Fatalf("SaveSchedule: %v", err)
	}

	// limit=0 must mean "unlimited", matching how the scheduler module calls it.
	due, err := store.ClaimDue(ctx, time.Now(), 0)
	if err != nil {
		t.Fatalf("ClaimDue: %v", err)
	}
	if len(due) != 1 || due[0].ID != scheduleOne {
		t.Fatalf("expected to claim sched-1, got %+v", due)
	}

	// Immediately re-claiming must not return the same schedule again — it's
	// under an active lease.
	due2, err := store.ClaimDue(ctx, time.Now(), 0)
	if err != nil {
		t.Fatalf("ClaimDue (second): %v", err)
	}
	if len(due2) != 0 {
		t.Fatalf("expected leased schedule to be excluded from a second claim, got %+v", due2)
	}

	if err := store.ReleaseScheduleClaim(ctx, tenantA, scheduleOne); err != nil {
		t.Fatalf("ReleaseScheduleClaim: %v", err)
	}
	due3, err := store.ClaimDue(ctx, time.Now(), 0)
	if err != nil {
		t.Fatalf("ClaimDue (after release): %v", err)
	}
	if len(due3) != 1 {
		t.Fatalf("expected released schedule to be claimable, got %+v", due3)
	}

	if err := store.DeleteSchedule(ctx, tenantA, scheduleOne); err != nil {
		t.Fatalf("DeleteSchedule: %v", err)
	}
	if _, err := store.LoadSchedule(ctx, tenantA, scheduleOne); err == nil {
		t.Fatal("expected ErrNotFound after DeleteSchedule")
	}
}

// TestStore_ConnectionSoftDelete verifies a deleted connection disappears from
// lists, stays loadable by id with its delete stamp, and frees its
// (tenant, kind, name) for a new connection.
func TestStore_ConnectionSoftDelete(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	if err := store.EnsureTenant(ctx, tenantA, "Tenant A"); err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}

	conn := filament.Connection{
		ID: connectionOne, Tenant: tenantA, Kind: filament.ConnectorKindSource,
		Name: "pg-main", Connector: "postgres",
	}
	if _, err := store.CreateConnection(ctx, conn); err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}

	if err := store.DeleteConnection(ctx, tenantA, connectionOne); err != nil {
		t.Fatalf("DeleteConnection: %v", err)
	}
	loaded, err := store.LoadConnection(ctx, tenantA, connectionOne)
	if err != nil {
		t.Fatalf("expected deleted connection to stay loadable, got %v", err)
	}
	if loaded.DeletedAt == 0 {
		t.Fatalf("expected deleted_at set on the loaded connection, got %+v", loaded)
	}
	stamp, ok := strings.CutPrefix(loaded.Name, "pg-main__deleted__")
	if !ok {
		t.Fatalf("expected delete stamp on the name, got %q", loaded.Name)
	}
	stampedAt, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		t.Fatalf("delete stamp %q is not RFC3339: %v", stamp, err)
	}
	if stampedAt.UnixMilli() != loaded.DeletedAt {
		t.Fatalf("delete stamp %d disagrees with deleted_at %d", stampedAt.UnixMilli(), loaded.DeletedAt)
	}
	listed, _, err := store.ListConnections(ctx, filament.ConnectionFilter{Tenant: tenantA})
	if err != nil {
		t.Fatalf("ListConnections: %v", err)
	}
	if len(listed) != 0 {
		t.Fatalf("expected deleted connection excluded from list, got %+v", listed)
	}

	withDeleted, _, err := store.ListConnections(ctx, filament.ConnectionFilter{Tenant: tenantA, IncludeDeleted: true})
	if err != nil {
		t.Fatalf("ListConnections with IncludeDeleted: %v", err)
	}
	if len(withDeleted) != 1 {
		t.Fatalf("expected deleted connection included, got %+v", withDeleted)
	}

	// The partial unique index only covers live rows, so the name is reusable.
	conn.ID = connectionTwo
	if _, err := store.CreateConnection(ctx, conn); err != nil {
		t.Fatalf("CreateConnection with reused name: %v", err)
	}
}

func TestStore_ListConnectionsSearchSortAndPage(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	for _, connection := range []filament.Connection{
		{ID: connectionOne, Tenant: tenantA, Kind: filament.ConnectorKindSource, Name: "Alpha Warehouse", Connector: "postgres"},
		{ID: connectionTwo, Tenant: tenantA, Kind: filament.ConnectorKindSource, Name: "Zulu Warehouse", Connector: "postgres"},
	} {
		if _, err := store.CreateConnection(ctx, connection); err != nil {
			t.Fatal(err)
		}
	}

	connections, total, err := store.ListConnections(ctx, filament.ConnectionFilter{
		Tenant: tenantA, Kind: filament.ConnectorKindSource,
		ListOptions: filament.ListOptions{Search: "ware", SortBy: "name", SortDescending: true, Limit: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || len(connections) != 1 || connections[0].Name != "Zulu Warehouse" {
		t.Fatalf("connections = %+v, total = %d", connections, total)
	}
}

// TestStore_PipelineSoftDelete verifies a deleted pipeline disappears from
// lists, stays loadable by id, stops accepting versions, drops its schedule,
// and keeps version history for run views.
func TestStore_PipelineSoftDelete(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	if err := store.EnsureTenant(ctx, tenantA, "Tenant A"); err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}

	created, err := store.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: pipelineDeleted, TenantId: tenantA, Name: "doomed"})
	if err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	if created.GetCreatedAt() == 0 {
		t.Fatalf("expected created_at on the create response, got %+v", created)
	}
	if _, err := store.CreatePipelineVersion(ctx, tenantA, pipelineDeleted, &ingestionv1.PipelineVersion{Graph: &ingestionv1.PipelineGraph{}}); err != nil {
		t.Fatalf("CreatePipelineVersion: %v", err)
	}
	if err := store.SaveSchedule(ctx, filament.ScheduleState{
		ID:        scheduleDeleted,
		Spec:      filament.ScheduleSpec{Tenant: tenantA, PipelineID: pipelineDeleted, Cron: "* * * * *"},
		Enabled:   true,
		CreatedAt: time.Now().Truncate(time.Microsecond),
	}); err != nil {
		t.Fatalf("SaveSchedule: %v", err)
	}

	if err := store.DeletePipeline(ctx, tenantA, pipelineDeleted); err != nil {
		t.Fatalf("DeletePipeline: %v", err)
	}
	loaded, err := store.LoadPipeline(ctx, tenantA, pipelineDeleted)
	if err != nil {
		t.Fatalf("expected deleted pipeline to stay loadable, got %v", err)
	}
	if loaded.GetDeletedAt() == 0 {
		t.Fatalf("expected deleted_at set on the loaded pipeline, got %+v", loaded)
	}
	stamp, ok := strings.CutPrefix(loaded.GetName(), "doomed__deleted__")
	if !ok {
		t.Fatalf("expected delete stamp on the name, got %q", loaded.GetName())
	}
	stampedAt, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		t.Fatalf("delete stamp %q is not RFC3339: %v", stamp, err)
	}
	if stampedAt.UnixMilli() != loaded.GetDeletedAt() {
		t.Fatalf("delete stamp %d disagrees with deleted_at %d", stampedAt.UnixMilli(), loaded.GetDeletedAt())
	}
	pipelines, _, err := store.ListPipelines(ctx, filament.PipelineFilter{Tenant: tenantA})
	if err != nil {
		t.Fatalf("ListPipelines: %v", err)
	}
	if len(pipelines) != 0 {
		t.Fatalf("expected deleted pipeline excluded from list, got %+v", pipelines)
	}

	withDeleted, _, err := store.ListPipelines(ctx, filament.PipelineFilter{Tenant: tenantA, IncludeDeleted: true})
	if err != nil {
		t.Fatalf("ListPipelines with IncludeDeleted: %v", err)
	}
	if len(withDeleted) != 1 {
		t.Fatalf("expected deleted pipeline included, got %+v", withDeleted)
	}
	if withDeleted[0].GetCreatedAt() == 0 || withDeleted[0].GetDeletedAt() == 0 {
		t.Fatalf("expected created_at and deleted_at set, got %+v", withDeleted[0])
	}
	if _, err := store.CreatePipelineVersion(ctx, tenantA, pipelineDeleted, &ingestionv1.PipelineVersion{Graph: &ingestionv1.PipelineGraph{}}); !errors.Is(err, filament.ErrNotFound) {
		t.Fatalf("expected ErrNotFound creating version on deleted pipeline, got %v", err)
	}
	if _, err := store.LoadPipelineSchedule(ctx, tenantA, pipelineDeleted); !errors.Is(err, filament.ErrNotFound) {
		t.Fatalf("expected schedule removed with pipeline, got %v", err)
	}

	// History survives for run views.
	versions, _, err := store.ListPipelineVersions(ctx, filament.PipelineVersionFilter{Tenant: tenantA, PipelineID: pipelineDeleted})
	if err != nil {
		t.Fatalf("ListPipelineVersions: %v", err)
	}
	if len(versions) != 1 {
		t.Fatalf("expected version history kept, got %d versions", len(versions))
	}
}

// TestStore_DeletePipelineReapsScheduledRuns pins the delete cascade against
// the runs.schedule_id ON DELETE SET NULL foreign key: removing the schedules
// row nulls the pointer before any post-delete reap could use it, so the
// delete transaction itself must remove pending RunScheduled rows, and a
// stale SaveSchedule afterward must not resurrect the schedule.
func TestStore_DeletePipelineReapsScheduledRuns(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	if _, err := store.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: pipelineReaped, TenantId: tenantA, Name: "reaped"}); err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	version, err := store.CreatePipelineVersion(ctx, tenantA, pipelineReaped, &ingestionv1.PipelineVersion{Graph: &ingestionv1.PipelineGraph{}})
	if err != nil {
		t.Fatalf("CreatePipelineVersion: %v", err)
	}
	fire := time.Now().Add(time.Hour).Truncate(time.Microsecond)
	schedule := filament.ScheduleState{
		ID:        scheduleReaped,
		Spec:      filament.ScheduleSpec{Tenant: tenantA, PipelineID: pipelineReaped, Cron: "0 * * * *", Timezone: "UTC", Enabled: true},
		Enabled:   true,
		NextFire:  &fire,
		CreatedAt: time.Now().Truncate(time.Microsecond),
	}
	if err := store.SaveSchedule(ctx, schedule); err != nil {
		t.Fatalf("SaveSchedule: %v", err)
	}
	if err := store.CreateRun(ctx, filament.RunState{
		Run:    runReaped,
		Tenant: tenantA,
		Status: filament.RunScheduled,
		Request: filament.RunRequest{
			Tenant:            tenantA,
			PipelineID:        pipelineReaped,
			PipelineVersionID: version.GetId(),
			ScheduleID:        scheduleReaped,
		},
		ScheduleID:  scheduleReaped,
		ScheduledAt: fire,
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	pending, _, err := store.ListRuns(ctx, filament.RunFilter{Tenant: tenantA, PipelineID: pipelineReaped, Status: []filament.RunStatus{filament.RunScheduled}})
	if err != nil {
		t.Fatalf("ListRuns before delete: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending scheduled run before delete, got %d", len(pending))
	}

	if err := store.DeletePipeline(ctx, tenantA, pipelineReaped); err != nil {
		t.Fatalf("DeletePipeline: %v", err)
	}

	pending, _, err = store.ListRuns(ctx, filament.RunFilter{Tenant: tenantA, PipelineID: pipelineReaped, Status: []filament.RunStatus{filament.RunScheduled}})
	if err != nil {
		t.Fatalf("ListRuns after delete: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected pending scheduled runs reaped on pipeline delete, got %d", len(pending))
	}
	orphans, _, err := store.ListRuns(ctx, filament.RunFilter{Tenant: tenantA, Status: []filament.RunStatus{filament.RunScheduled}})
	if err != nil {
		t.Fatalf("ListRuns for orphans: %v", err)
	}
	if len(orphans) != 0 {
		t.Fatalf("expected no scheduled runs left for the tenant, got %+v", orphans)
	}
	if _, err := store.LoadPipelineSchedule(ctx, tenantA, pipelineReaped); !errors.Is(err, filament.ErrNotFound) {
		t.Fatalf("expected schedule removed with pipeline, got %v", err)
	}

	// A scheduler tick that claimed the schedule before the delete saves its
	// detached state afterward — that save must not re-insert the row.
	if err := store.SaveSchedule(ctx, schedule); !errors.Is(err, filament.ErrNotFound) {
		t.Fatalf("expected ErrNotFound saving a schedule for a deleted pipeline, got %v", err)
	}
	if _, err := store.LoadPipelineSchedule(ctx, tenantA, pipelineReaped); !errors.Is(err, filament.ErrNotFound) {
		t.Fatalf("expected schedule to stay deleted after stale save, got %v", err)
	}
}

func TestStore_PipelineOptimisticLock(t *testing.T) {
	ctx := context.Background()
	dsn := testDSN(t)

	sqlDB, err := postgres.NewSQLDB(dsn)
	if err != nil {
		t.Fatalf("NewSQLDB: %v", err)
	}
	defer sqlDB.Close()
	if err := postgres.Migrate(sqlDB); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	pool, err := postgres.NewPool(ctx, dsn)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, "DELETE FROM replication_stream_resources"); err != nil {
		t.Fatalf("truncate replication stream resources: %v", err)
	}
	if _, err := pool.Exec(ctx, "DELETE FROM replication_streams"); err != nil {
		t.Fatalf("truncate replication streams: %v", err)
	}
	if _, err := pool.Exec(ctx, "DELETE FROM pipelines"); err != nil {
		t.Fatalf("truncate pipelines: %v", err)
	}

	store := postgres.New(pool)
	if err := store.EnsureTenant(ctx, tenantA, "Tenant A"); err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}
	created, err := store.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: pipelineOne, TenantId: tenantA, Name: "orders-sync"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	version, err := store.CreatePipelineVersion(ctx, tenantA, created.Id, &ingestionv1.PipelineVersion{Graph: &ingestionv1.PipelineGraph{}})
	if err != nil {
		t.Fatalf("CreatePipelineVersion: %v", err)
	}
	if version.Version != 1 {
		t.Fatalf("expected version 1, got %d", version.Version)
	}

	second, err := store.CreatePipelineVersion(ctx, tenantA, created.Id, &ingestionv1.PipelineVersion{Graph: &ingestionv1.PipelineGraph{}})
	if err != nil {
		t.Fatalf("CreatePipelineVersion second: %v", err)
	}
	if second.Version != 2 {
		t.Fatalf("expected version 2, got %d", second.Version)
	}

	versions, _, err := store.ListPipelineVersions(ctx, filament.PipelineVersionFilter{Tenant: tenantA, PipelineID: created.Id})
	if err != nil {
		t.Fatalf("ListPipelineVersions: %v", err)
	}
	if len(versions) != 2 {
		t.Fatalf("expected 2 versions, got %d", len(versions))
	}
	if versions[0].Version != 2 || versions[1].Version != 1 {
		t.Fatalf("expected versions newest first, got %d then %d", versions[0].Version, versions[1].Version)
	}
	if versions[0].CreatedAt == 0 {
		t.Fatalf("expected nonzero CreatedAt")
	}
	unknown, _, err := store.ListPipelineVersions(ctx, filament.PipelineVersionFilter{Tenant: tenantA, PipelineID: missingPipeline})
	if err != nil {
		t.Fatalf("ListPipelineVersions unknown: %v", err)
	}
	if len(unknown) != 0 {
		t.Fatalf("expected empty versions for unknown pipeline, got %d", len(unknown))
	}

	created.Name = "orders-sync-v2"
	updated, err := store.UpdatePipeline(ctx, created)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.Name != "orders-sync-v2" {
		t.Fatalf("expected updated name, got %q", updated.Name)
	}

	fetched, err := store.LoadPipeline(ctx, tenantA, pipelineOne)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if fetched.Name != "orders-sync-v2" {
		t.Fatalf("got name %q", fetched.Name)
	}
	if fetched.GetCurrentVersion().GetId() != second.Id {
		t.Fatalf("expected current version %q, got %q", second.Id, fetched.GetCurrentVersion().GetId())
	}
}

func TestStore_EnsureUserIdempotent(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	first, err := store.EnsureUser(ctx, tenantA, "zitadel-user-1")
	if err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	if first == "" {
		t.Fatal("EnsureUser returned an empty id")
	}
	again, err := store.EnsureUser(ctx, tenantA, "zitadel-user-1")
	if err != nil {
		t.Fatalf("EnsureUser again: %v", err)
	}
	if again != first {
		t.Fatalf("EnsureUser minted a second id %q for the same subject, want %q", again, first)
	}
	other, err := store.EnsureUser(ctx, tenantA, "zitadel-user-2")
	if err != nil {
		t.Fatalf("EnsureUser other: %v", err)
	}
	if other == first {
		t.Fatalf("EnsureUser reused id %q across distinct subjects", first)
	}
	if _, err := store.EnsureUser(ctx, tenantA, ""); err == nil {
		t.Fatal("EnsureUser accepted an empty external id")
	}
}

func TestStore_ResolveTenantIdempotent(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	first, err := store.ResolveTenant(ctx, "zitadel-org-1", "Org One")
	if err != nil {
		t.Fatalf("ResolveTenant: %v", err)
	}
	if first == "" {
		t.Fatal("ResolveTenant returned an empty id")
	}
	again, err := store.ResolveTenant(ctx, "zitadel-org-1", "")
	if err != nil {
		t.Fatalf("ResolveTenant again: %v", err)
	}
	if again != first {
		t.Fatalf("ResolveTenant minted a second id %q for the same org, want %q", again, first)
	}
	loaded, err := store.LoadTenant(ctx, first)
	if err != nil {
		t.Fatalf("LoadTenant: %v", err)
	}
	if loaded.Name != "Org One" {
		t.Fatalf("empty name overwrote %q with %q", "Org One", loaded.Name)
	}
	other, err := store.ResolveTenant(ctx, "zitadel-org-2", "Org Two")
	if err != nil {
		t.Fatalf("ResolveTenant other: %v", err)
	}
	if other == first {
		t.Fatalf("ResolveTenant reused id %q across distinct orgs", first)
	}
	if _, err := store.ResolveTenant(ctx, "", "Nameless"); err == nil {
		t.Fatal("ResolveTenant accepted an empty external id")
	}
	if ext, err := store.TenantExternalID(ctx, first); err != nil || ext != "zitadel-org-1" {
		t.Fatalf("TenantExternalID = %q, %v", ext, err)
	}
	local := filament.TenantID("11111111-1111-1111-1111-111111111111")
	if err := store.EnsureTenant(ctx, local, "Local"); err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}
	if ext, err := store.TenantExternalID(ctx, local); err != nil || ext != "" {
		t.Fatalf("provider-less tenant external id = %q, %v", ext, err)
	}
	if _, err := store.TenantExternalID(ctx, "22222222-2222-2222-2222-222222222222"); !errors.Is(err, filament.ErrNotFound) {
		t.Fatalf("missing tenant: %v", err)
	}
}

// TestStore_ListRunsDefaultSortEffectiveTime pins the default ordering to
// effective time — started_at, then requested_at, then scheduled_at, then
// created_at — so a pre-created scheduled row sorts by its future fire time
// instead of sinking to the moment it was reconciled into existence.
func TestStore_ListRunsDefaultSortEffectiveTime(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	now := time.Now().Truncate(time.Microsecond)
	ended := now.Add(-time.Hour)
	for _, run := range []filament.RunState{
		{Run: runSortCompleted, Tenant: tenantA, Status: filament.RunCompleted, StartedAt: now.Add(-2 * time.Hour), EndedAt: &ended},
		{Run: runSortRunning, Tenant: tenantA, Status: filament.RunRunning, StartedAt: now.Add(-5 * time.Minute)},
		{Run: runSortCancelled, Tenant: tenantA, Status: filament.RunCanceled, RequestedAt: now.Add(-time.Hour), EndedAt: &ended},
		{Run: runSortScheduled, Tenant: tenantA, Status: filament.RunScheduled, ScheduledAt: now.Add(time.Hour)},
	} {
		if err := store.SaveRun(ctx, run); err != nil {
			t.Fatalf("SaveRun %s: %v", run.Run, err)
		}
	}
	// Recreate the regression shape: the scheduled row was pre-created hours
	// before the other runs started. created_at is not settable through
	// SaveRun (DEFAULT now()), so backdate it directly.
	pool, err := postgres.NewPool(ctx, testDSN(t))
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, "UPDATE runs SET created_at = now() - interval '3 hours' WHERE id = $1", runSortScheduled); err != nil {
		t.Fatalf("backdate created_at: %v", err)
	}

	runs, total, err := store.ListRuns(ctx, filament.RunFilter{Tenant: tenantA, SortDescending: true})
	if err != nil {
		t.Fatalf("ListRuns descending: %v", err)
	}
	want := []filament.RunID{runSortScheduled, runSortRunning, runSortCancelled, runSortCompleted}
	if total != len(want) || len(runs) != len(want) {
		t.Fatalf("runs = %d, total = %d, want %d", len(runs), total, len(want))
	}
	for i, id := range want {
		if runs[i].Run != id {
			t.Fatalf("descending order[%d] = %s, want %s", i, runs[i].Run, id)
		}
	}

	runs, _, err = store.ListRuns(ctx, filament.RunFilter{Tenant: tenantA})
	if err != nil {
		t.Fatalf("ListRuns ascending: %v", err)
	}
	for i, id := range want {
		if runs[len(want)-1-i].Run != id {
			t.Fatalf("ascending order[%d] = %s, want %s", len(want)-1-i, runs[len(want)-1-i].Run, id)
		}
	}
}

// TestStore_TransitionRunCancelStampsEndedAt pins the synchronous ended_at
// stamp on cancel: the row must carry an end time even if the async
// run.canceled fact never folds, and a later save must not move the stamp.
func TestStore_TransitionRunCancelStampsEndedAt(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	requested := time.Now().Truncate(time.Microsecond)
	for _, id := range []string{runCancelStamp, runPauseStamp} {
		if err := store.SaveRun(ctx, filament.RunState{
			Run: filament.RunID(id), Tenant: tenantA, Status: filament.RunRequested, RequestedAt: requested,
		}); err != nil {
			t.Fatalf("SaveRun %s: %v", id, err)
		}
	}

	cancelled, err := store.TransitionRun(ctx, tenantA, runCancelStamp,
		[]filament.RunStatus{filament.RunRequested}, filament.RunCanceled, filament.RunTransitionOptions{Ended: true})
	if err != nil {
		t.Fatalf("TransitionRun cancel: %v", err)
	}
	if cancelled.EndedAt == nil || !cancelled.StartedAt.IsZero() {
		t.Fatalf("expected ended_at stamped and started_at empty, got %+v", cancelled)
	}
	stamp := *cancelled.EndedAt

	later := stamp.Add(time.Hour)
	cancelled.EndedAt = &later
	if err := store.SaveRun(ctx, cancelled); err != nil {
		t.Fatalf("SaveRun after cancel: %v", err)
	}
	got, err := store.LoadRun(ctx, tenantA, runCancelStamp)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if got.EndedAt == nil || !got.EndedAt.Equal(stamp) {
		t.Fatalf("expected ended_at first-write-wins at %v, got %v", stamp, got.EndedAt)
	}

	paused, err := store.TransitionRun(ctx, tenantA, runPauseStamp,
		[]filament.RunStatus{filament.RunRequested}, filament.RunPaused, filament.RunTransitionOptions{})
	if err != nil {
		t.Fatalf("TransitionRun pause: %v", err)
	}
	if paused.EndedAt != nil {
		t.Fatalf("expected no ended_at on pause, got %v", paused.EndedAt)
	}
}

// TestStore_DeleteScheduleReapsScheduledRuns pins the schedule delete against
// the runs.schedule_id ON DELETE SET NULL foreign key: the delete transaction
// itself must remove pending RunScheduled rows before the schedules row goes,
// or they are orphaned forever. Promoted runs are history and must survive.
func TestStore_DeleteScheduleReapsScheduledRuns(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	if _, err := store.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: pipelinePruned, TenantId: tenantA, Name: "pruned"}); err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	version, err := store.CreatePipelineVersion(ctx, tenantA, pipelinePruned, &ingestionv1.PipelineVersion{Graph: &ingestionv1.PipelineGraph{}})
	if err != nil {
		t.Fatalf("CreatePipelineVersion: %v", err)
	}
	fire := time.Now().Add(time.Hour).Truncate(time.Microsecond)
	if err := store.SaveSchedule(ctx, filament.ScheduleState{
		ID:        schedulePruned,
		Spec:      filament.ScheduleSpec{Tenant: tenantA, PipelineID: pipelinePruned, Cron: "0 * * * *", Timezone: "UTC", Enabled: true},
		Enabled:   true,
		NextFire:  &fire,
		CreatedAt: time.Now().Truncate(time.Microsecond),
	}); err != nil {
		t.Fatalf("SaveSchedule: %v", err)
	}
	for _, run := range []filament.RunState{
		{
			Run: runPending, Tenant: tenantA, Status: filament.RunScheduled, ScheduleID: schedulePruned, ScheduledAt: fire,
			Request: filament.RunRequest{Tenant: tenantA, PipelineID: pipelinePruned, PipelineVersionID: version.GetId(), ScheduleID: schedulePruned},
		},
		{
			Run: runPromoted, Tenant: tenantA, Status: filament.RunRequested, ScheduleID: schedulePruned, RequestedAt: time.Now().Truncate(time.Microsecond),
			Request: filament.RunRequest{Tenant: tenantA, PipelineID: pipelinePruned, PipelineVersionID: version.GetId(), ScheduleID: schedulePruned},
		},
	} {
		if err := store.CreateRun(ctx, run); err != nil {
			t.Fatalf("CreateRun %s: %v", run.Run, err)
		}
	}

	if err := store.DeleteSchedule(ctx, tenantA, schedulePruned); err != nil {
		t.Fatalf("DeleteSchedule: %v", err)
	}

	pending, _, err := store.ListRuns(ctx, filament.RunFilter{Tenant: tenantA, Status: []filament.RunStatus{filament.RunScheduled}})
	if err != nil {
		t.Fatalf("ListRuns pending: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected pending scheduled runs reaped on schedule delete, got %+v", pending)
	}
	promoted, err := store.LoadRun(ctx, tenantA, runPromoted)
	if err != nil {
		t.Fatalf("LoadRun promoted: %v", err)
	}
	if promoted.Status != filament.RunRequested {
		t.Fatalf("expected promoted run to survive schedule delete, got %+v", promoted)
	}
	if _, err := store.LoadSchedule(ctx, tenantA, schedulePruned); !errors.Is(err, filament.ErrNotFound) {
		t.Fatalf("expected schedule removed, got %v", err)
	}
}

func TestStore_ReplicationStreamLifecycleAndCheckpoints(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	for _, connection := range []filament.Connection{
		{ID: connectionOne, Tenant: tenantA, Kind: filament.ConnectorKindSource, Name: "source", Connector: "postgres"},
		{ID: connectionTwo, Tenant: tenantA, Kind: filament.ConnectorKindSink, Name: "sink", Connector: "postgres"},
	} {
		if _, err := store.CreateConnection(ctx, connection); err != nil {
			t.Fatalf("CreateConnection: %v", err)
		}
	}
	if _, err := store.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: pipelineOne, TenantId: tenantA, Name: "cdc"}); err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	versionOne, err := store.CreatePipelineVersion(ctx, tenantA, pipelineOne, &ingestionv1.PipelineVersion{Graph: &ingestionv1.PipelineGraph{}})
	if err != nil {
		t.Fatalf("CreatePipelineVersion: %v", err)
	}
	versionTwo, err := store.CreatePipelineVersion(ctx, tenantA, pipelineOne, &ingestionv1.PipelineVersion{Graph: &ingestionv1.PipelineGraph{}})
	if err != nil {
		t.Fatalf("CreatePipelineVersion second: %v", err)
	}

	desired := filament.ReplicationStream{
		ID: replicationOne, Tenant: tenantA, PipelineID: pipelineOne, Route: "route/source/sink",
		SourceConnectionID: connectionOne, SinkConnectionID: connectionTwo,
		ConsumerName:          "filament_60000000000040008000000000000001",
		ConsumerConfig:        map[string]any{"kind": "postgres_lsn", "publication": "filament"},
		ContinuityFingerprint: "compatible", CreatedFromPipelineVersionID: versionOne.GetId(),
	}
	stream, err := store.ResolveReplicationStream(ctx, desired)
	if err != nil {
		t.Fatalf("ResolveReplicationStream: %v", err)
	}
	if stream.ID != replicationOne || stream.Generation != 1 || stream.Status != filament.ReplicationStreamActive {
		t.Fatalf("first stream = %+v", stream)
	}
	assertMembershipRevision := func(want int64) {
		t.Helper()
		var got int64
		if err := store.Pool().QueryRow(ctx,
			"SELECT membership_revision FROM replication_streams WHERE id = $1", stream.ID).Scan(&got); err != nil {
			t.Fatalf("load membership revision: %v", err)
		}
		if got != want {
			t.Fatalf("membership revision = %d, want %d", got, want)
		}
	}
	assertMembershipRevision(1)

	// A compatible immutable pipeline version reuses the stream and slot.
	reusedDesired := desired
	reusedDesired.ID = replicationTwo
	reusedDesired.ConsumerName = "filament_60000000000040008000000000000002"
	reusedDesired.CreatedFromPipelineVersionID = versionTwo.GetId()
	reused, err := store.ResolveReplicationStream(ctx, reusedDesired)
	if err != nil {
		t.Fatalf("ResolveReplicationStream reuse: %v", err)
	}
	if reused.ID != stream.ID || reused.ConsumerName != stream.ConsumerName || reused.Generation != 1 {
		t.Fatalf("reused stream = %+v, want original %+v", reused, stream)
	}

	resources, err := store.ReconcileReplicationStreamResources(ctx, stream.ID, tenantA, []string{"orders", "customers"}, "snapshot")
	if err != nil {
		t.Fatalf("ReconcileReplicationStreamResources: %v", err)
	}
	if len(resources) != 2 || resources[0].ID == "" || resources[0].Resource != "customers" || resources[0].Status != filament.ReplicationStreamResourcePending {
		t.Fatalf("initial resources = %+v", resources)
	}
	assertMembershipRevision(2)
	if _, err := store.ReconcileReplicationStreamResources(ctx, stream.ID, tenantA, []string{"orders", "customers"}, "snapshot"); err != nil {
		t.Fatalf("ReconcileReplicationStreamResources unchanged: %v", err)
	}
	assertMembershipRevision(2)

	if err := store.SaveRun(ctx, filament.RunState{
		Run: runOne, Tenant: tenantA, Status: filament.RunCompleted,
		Request: filament.RunRequest{Tenant: tenantA, PipelineID: pipelineOne, PipelineVersionID: versionTwo.GetId()},
	}); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	key := filament.ResourceCheckpointKey{
		PipelineID: pipelineOne, PipelineVersionID: versionTwo.GetId(), Route: stream.Route,
		Resource: "customers", ReplicationStreamID: stream.ID,
	}
	legacyKey := key
	legacyKey.ReplicationStreamID = ""
	if err := store.SaveResourceCheckpoint(ctx, tenantA, filament.ResourceCheckpointState{
		Key: legacyKey, Run: runOne, Checkpoint: checkpoint.NewStreamDelta("customers", "0/10", 2),
	}); err != nil {
		t.Fatalf("SaveResourceCheckpoint legacy: %v", err)
	}
	if err := store.SaveResourceCheckpoint(ctx, tenantA, filament.ResourceCheckpointState{
		Key: key, Run: runOne, Checkpoint: checkpoint.NewStreamDelta("customers", "0/20", 4),
	}); err != nil {
		t.Fatalf("SaveResourceCheckpoint: %v", err)
	}
	assertMembershipRevision(3)
	if err := store.SaveRun(ctx, filament.RunState{
		Run: runHighWater, Tenant: tenantA, Status: filament.RunCompleted,
		Request: filament.RunRequest{Tenant: tenantA, PipelineID: pipelineOne, PipelineVersionID: versionTwo.GetId()},
	}); err != nil {
		t.Fatalf("SaveRun second: %v", err)
	}
	if err := store.SaveResourceCheckpoint(ctx, tenantA, filament.ResourceCheckpointState{
		Key: key, Run: runHighWater, Checkpoint: checkpoint.NewStreamDelta("customers", "0/30", 5),
	}); err != nil {
		t.Fatalf("SaveResourceCheckpoint second: %v", err)
	}
	assertMembershipRevision(3)
	loaded, err := store.LoadResourceCheckpoint(ctx, tenantA, key)
	if err != nil {
		t.Fatalf("LoadResourceCheckpoint: %v", err)
	}
	if loaded.Run != runHighWater {
		t.Fatalf("checkpoint writer = %q, want %q", loaded.Run, runHighWater)
	}
	resources, err = store.ListReplicationStreamResources(ctx, stream.ID)
	if err != nil {
		t.Fatalf("ListReplicationStreamResources after second checkpoint: %v", err)
	}
	foundCustomers := false
	for _, resource := range resources {
		if resource.Resource == "customers" {
			foundCustomers = true
			if resource.BootstrapRun != runOne {
				t.Fatalf("customers bootstrap run = %q, want original run %q", resource.BootstrapRun, runOne)
			}
		}
	}
	if !foundCustomers {
		t.Fatal("customers replication resource not found")
	}
	missingKey := key
	missingKey.Resource = "orders"
	if _, err := store.LoadResourceCheckpoint(ctx, tenantA, missingKey); !errors.Is(err, filament.ErrNotFound) {
		t.Fatalf("pending resource checkpoint error = %v, want ErrNotFound", err)
	}

	// Adding products preserves customers' cursor; omitting orders retires it.
	resources, err = store.ReconcileReplicationStreamResources(ctx, stream.ID, tenantA, []string{"customers", "products"}, "snapshot")
	if err != nil {
		t.Fatalf("ReconcileReplicationStreamResources update: %v", err)
	}
	statuses := map[string]filament.ReplicationStreamResourceStatus{}
	for _, resource := range resources {
		statuses[resource.Resource] = resource.Status
	}
	if statuses["customers"] != filament.ReplicationStreamResourceActive ||
		statuses["products"] != filament.ReplicationStreamResourcePending ||
		statuses["orders"] != filament.ReplicationStreamResourceRetired {
		t.Fatalf("updated resource statuses = %+v", statuses)
	}
	assertMembershipRevision(4)
	listed, err := store.ListResourceCheckpoints(ctx, tenantA, filament.ResourceCheckpointRoute{
		PipelineID: pipelineOne, PipelineVersionID: versionTwo.GetId(), Route: stream.Route,
		ReplicationStreamID: stream.ID,
	})
	if err != nil || len(listed) != 1 || listed[0].Key.Resource != "customers" {
		t.Fatalf("active stream checkpoints = %+v, err = %v", listed, err)
	}

	// Re-adding a retired resource starts a fresh bootstrap lifecycle.
	if _, err := store.ReconcileReplicationStreamResources(ctx, stream.ID, tenantA, []string{"products"}, "snapshot"); err != nil {
		t.Fatalf("retire active resource: %v", err)
	}
	assertMembershipRevision(5)
	resources, err = store.ReconcileReplicationStreamResources(ctx, stream.ID, tenantA, []string{"customers", "products"}, "snapshot")
	if err != nil {
		t.Fatalf("re-add active resource: %v", err)
	}
	foundCustomers = false
	for _, resource := range resources {
		if resource.Resource == "customers" {
			foundCustomers = true
			if resource.Status != filament.ReplicationStreamResourcePending || resource.BootstrapRun != "" || resource.BootstrapStartedAt != nil || resource.ActivatedAt != nil {
				t.Fatalf("re-added customers retained bootstrap metadata: %+v", resource)
			}
		}
	}
	if !foundCustomers {
		t.Fatal("re-added customers replication resource not found")
	}
	assertMembershipRevision(6)
	if err := store.SaveResourceCheckpoint(ctx, tenantA, filament.ResourceCheckpointState{
		Key: key, Run: runHighWater, Checkpoint: checkpoint.NewStreamDelta("customers", "0/40", 6),
	}); err != nil {
		t.Fatalf("SaveResourceCheckpoint after re-add: %v", err)
	}
	assertMembershipRevision(7)
	if err := store.DeleteResourceCheckpoint(ctx, tenantA, key); err != nil {
		t.Fatalf("DeleteResourceCheckpoint: %v", err)
	}
	assertMembershipRevision(8)

	// A continuity-breaking edit creates a new stream generation and slot.
	fork := reusedDesired
	fork.ContinuityFingerprint = "changed-sink"
	forked, err := store.ResolveReplicationStream(ctx, fork)
	if err != nil {
		t.Fatalf("ResolveReplicationStream fork: %v", err)
	}
	if forked.ID != replicationTwo || forked.Generation != 2 || forked.ConsumerName == stream.ConsumerName {
		t.Fatalf("forked stream = %+v", forked)
	}
	retired, err := store.LoadReplicationStream(ctx, stream.ID)
	if err != nil || retired.Status != filament.ReplicationStreamRetired {
		t.Fatalf("retired stream = %+v, err = %v", retired, err)
	}
	cleanup, err := store.ListRetiredReplicationStreams(ctx, pipelineOne, stream.Route)
	if err != nil || len(cleanup) != 1 || cleanup[0].ID != stream.ID {
		t.Fatalf("retired cleanup candidates = %+v, err = %v", cleanup, err)
	}
	if err := store.MarkReplicationStreamCleaned(ctx, stream.ID); err != nil {
		t.Fatalf("MarkReplicationStreamCleaned: %v", err)
	}
	cleanup, err = store.ListRetiredReplicationStreams(ctx, pipelineOne, stream.Route)
	if err != nil || len(cleanup) != 0 {
		t.Fatalf("cleaned stream remained eligible: %+v, err = %v", cleanup, err)
	}
}

// TestStore_PromoteResourceCheckpointAtomicAgainstReset covers the
// concurrent form of the resync reset window on both checkpoint
// kinds: a reset write attempted while a promotion transaction is
// mid-decision must not be overwritten by that promotion. On a
// stored row the reset waits on the promotion's lock and lands
// after; on an absent row the first insert wins and the promotion
// re-decides from the winner.
func TestStore_PromoteResourceCheckpointAtomicAgainstReset(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	if _, err := store.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: pipelineOne, TenantId: tenantA, Name: "promote"}); err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	version, err := store.CreatePipelineVersion(ctx, tenantA, pipelineOne, &ingestionv1.PipelineVersion{Graph: &ingestionv1.PipelineGraph{}})
	if err != nil {
		t.Fatalf("CreatePipelineVersion: %v", err)
	}
	for _, run := range []filament.RunID{runOne, runHighWater} {
		if err := store.SaveRun(ctx, filament.RunState{
			Run: run, Tenant: tenantA, Status: filament.RunCompleted,
			Request: filament.RunRequest{Tenant: tenantA, PipelineID: pipelineOne, PipelineVersionID: version.GetId()},
		}); err != nil {
			t.Fatalf("SaveRun %s: %v", run, err)
		}
	}
	routeKey := filament.ResourceCheckpointKey{
		PipelineID: pipelineOne, PipelineVersionID: version.GetId(), Route: "route/source/sink", Resource: "customers",
	}
	if err := store.SaveResourceCheckpoint(ctx, tenantA, filament.ResourceCheckpointState{
		Key: routeKey, Run: runOne, Checkpoint: checkpoint.NewStreamDelta("customers", "0/20", 4),
	}); err != nil {
		t.Fatalf("SaveResourceCheckpoint seed: %v", err)
	}

	markerDone := make(chan error, 1)
	blocked := false
	saved, err := store.PromoteResourceCheckpoint(ctx, tenantA, routeKey, runOne, func(stored *filament.ResourceCheckpointState, runs filament.PromotionRunReader) (filament.Checkpoint, bool, error) {
		if stored == nil || stored.Run != runOne {
			t.Errorf("decide stored = %+v, want the seeded checkpoint", stored)
			return nil, false, nil
		}
		if _, err := runs.LoadRun(ctx, tenantA, runOne); err != nil {
			t.Errorf("decide LoadRun inside transaction: %v", err)
			return nil, false, nil
		}
		attempted := make(chan struct{})
		go func() {
			close(attempted)
			markerDone <- store.SaveResourceCheckpoint(ctx, tenantA, filament.ResourceCheckpointState{
				Key: routeKey, Run: runHighWater, Checkpoint: checkpoint.NewResetCheckpoint("customers"),
			})
		}()
		<-attempted
		select {
		case err := <-markerDone:
			markerDone <- err
		case <-time.After(100 * time.Millisecond):
			blocked = true
		}
		return checkpoint.NewStreamDelta("customers", "0/30", 5), true, nil
	})
	if err != nil || !saved {
		t.Fatalf("PromoteResourceCheckpoint = saved %v, err %v, want saved", saved, err)
	}
	if !blocked {
		t.Fatal("reset marker write completed during the promotion: the decision and write are not atomic")
	}
	if err := <-markerDone; err != nil {
		t.Fatalf("reset marker write: %v", err)
	}
	loaded, err := store.LoadResourceCheckpoint(ctx, tenantA, routeKey)
	if err != nil {
		t.Fatalf("LoadResourceCheckpoint after reset: %v", err)
	}
	if loaded.Run != runHighWater || !checkpoint.IsResetCheckpoint(loaded.Checkpoint) {
		t.Fatalf("checkpoint after concurrent reset = run %q raw %v, want the reset marker", loaded.Run, loaded.Checkpoint.Raw())
	}

	// A decision that refuses to save writes nothing.
	saved, err = store.PromoteResourceCheckpoint(ctx, tenantA, routeKey, runOne, func(stored *filament.ResourceCheckpointState, runs filament.PromotionRunReader) (filament.Checkpoint, bool, error) {
		return nil, false, nil
	})
	if err != nil || saved {
		t.Fatalf("refused promotion = saved %v, err %v, want not saved", saved, err)
	}
	loaded, err = store.LoadResourceCheckpoint(ctx, tenantA, routeKey)
	if err != nil || loaded.Run != runHighWater {
		t.Fatalf("checkpoint after refused promotion = %+v, err %v, want the marker untouched", loaded, err)
	}

	// Absent row: the marker insert and the promotion insert race;
	// the marker stands either way, by overwriting after the
	// promotion commits or by winning the insert and making the
	// promotion re-decide against it.
	absentKey := routeKey
	absentKey.Route = "route/source/other"
	absentMarkerDone := make(chan error, 1)
	_, err = store.PromoteResourceCheckpoint(ctx, tenantA, absentKey, runOne, func(stored *filament.ResourceCheckpointState, runs filament.PromotionRunReader) (filament.Checkpoint, bool, error) {
		if stored != nil {
			if checkpoint.IsResetCheckpoint(stored.Checkpoint) {
				return nil, false, nil
			}
			return checkpoint.NewStreamDelta("customers", "0/30", 5), true, nil
		}
		go func() {
			absentMarkerDone <- store.SaveResourceCheckpoint(ctx, tenantA, filament.ResourceCheckpointState{
				Key: absentKey, Run: runHighWater, Checkpoint: checkpoint.NewResetCheckpoint("customers"),
			})
		}()
		return checkpoint.NewStreamDelta("customers", "0/30", 5), true, nil
	})
	if err != nil {
		t.Fatalf("PromoteResourceCheckpoint absent: %v", err)
	}
	if err := <-absentMarkerDone; err != nil {
		t.Fatalf("absent reset marker write: %v", err)
	}
	loaded, err = store.LoadResourceCheckpoint(ctx, tenantA, absentKey)
	if err != nil {
		t.Fatalf("LoadResourceCheckpoint absent after reset: %v", err)
	}
	if loaded.Run != runHighWater || !checkpoint.IsResetCheckpoint(loaded.Checkpoint) {
		t.Fatalf("absent checkpoint after concurrent reset = run %q raw %v, want the reset marker", loaded.Run, loaded.Checkpoint.Raw())
	}

	// Stream checkpoint: a stream reset attempted mid-promotion
	// waits on the membership lock, then deletes the promoted
	// checkpoint and returns the member to pending.
	for _, connection := range []filament.Connection{
		{ID: connectionOne, Tenant: tenantA, Kind: filament.ConnectorKindSource, Name: "source", Connector: "postgres"},
		{ID: connectionTwo, Tenant: tenantA, Kind: filament.ConnectorKindSink, Name: "sink", Connector: "postgres"},
	} {
		if _, err := store.CreateConnection(ctx, connection); err != nil {
			t.Fatalf("CreateConnection: %v", err)
		}
	}
	stream, err := store.ResolveReplicationStream(ctx, filament.ReplicationStream{
		ID: replicationOne, Tenant: tenantA, PipelineID: pipelineOne, Route: "route/source/sink",
		SourceConnectionID: connectionOne, SinkConnectionID: connectionTwo,
		ConsumerName:          "filament_60000000000040008000000000000001",
		ConsumerConfig:        map[string]any{"kind": "postgres_lsn", "publication": "filament"},
		ContinuityFingerprint: "compatible", CreatedFromPipelineVersionID: version.GetId(),
	})
	if err != nil {
		t.Fatalf("ResolveReplicationStream: %v", err)
	}
	if _, err := store.ReconcileReplicationStreamResources(ctx, stream.ID, tenantA, []string{"customers"}, "snapshot"); err != nil {
		t.Fatalf("ReconcileReplicationStreamResources: %v", err)
	}
	streamKey := routeKey
	streamKey.ReplicationStreamID = stream.ID
	if err := store.SaveResourceCheckpoint(ctx, tenantA, filament.ResourceCheckpointState{
		Key: streamKey, Run: runOne, Checkpoint: checkpoint.NewStreamDelta("customers", "0/20", 4),
	}); err != nil {
		t.Fatalf("SaveResourceCheckpoint stream seed: %v", err)
	}
	resetDone := make(chan error, 1)
	streamBlocked := false
	saved, err = store.PromoteResourceCheckpoint(ctx, tenantA, streamKey, runOne, func(stored *filament.ResourceCheckpointState, runs filament.PromotionRunReader) (filament.Checkpoint, bool, error) {
		if stored == nil || stored.Run != runOne {
			t.Errorf("stream decide stored = %+v, want the seeded checkpoint", stored)
			return nil, false, nil
		}
		attempted := make(chan struct{})
		go func() {
			close(attempted)
			resetDone <- store.DeleteResourceCheckpoint(ctx, tenantA, streamKey)
		}()
		<-attempted
		select {
		case err := <-resetDone:
			resetDone <- err
		case <-time.After(100 * time.Millisecond):
			streamBlocked = true
		}
		return checkpoint.NewStreamDelta("customers", "0/30", 5), true, nil
	})
	if err != nil || !saved {
		t.Fatalf("stream PromoteResourceCheckpoint = saved %v, err %v, want saved", saved, err)
	}
	if !streamBlocked {
		t.Fatal("stream reset completed during the promotion: the decision and write are not atomic")
	}
	if err := <-resetDone; err != nil {
		t.Fatalf("stream reset write: %v", err)
	}
	if _, err := store.LoadResourceCheckpoint(ctx, tenantA, streamKey); !errors.Is(err, filament.ErrNotFound) {
		t.Fatalf("stream checkpoint after concurrent reset err = %v, want ErrNotFound", err)
	}

	missingKey := streamKey
	missingKey.Resource = "orders"
	if _, err := store.PromoteResourceCheckpoint(ctx, tenantA, missingKey, runOne, func(stored *filament.ResourceCheckpointState, runs filament.PromotionRunReader) (filament.Checkpoint, bool, error) {
		return checkpoint.NewStreamDelta("orders", "0/30", 5), true, nil
	}); !errors.Is(err, filament.ErrNotFound) {
		t.Fatalf("promote missing stream resource err = %v, want ErrNotFound", err)
	}
}

// TestStore_PromoteResourceCheckpointAfterResetCommits covers the
// reverse order of the reset window: the reset transaction has
// already deleted (stream) or overwritten (route) the checkpoint
// and still holds its locks when a promotion starts. The promotion
// waits, the reset commits, and the decision must run against the
// post-reset state. A promotion that decided from the checkpoint
// the reset discarded would restore pre-reset progress.
func TestStore_PromoteResourceCheckpointAfterResetCommits(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	pool := store.Pool()

	if _, err := store.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: pipelineOne, TenantId: tenantA, Name: "promote-after-reset"}); err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	version, err := store.CreatePipelineVersion(ctx, tenantA, pipelineOne, &ingestionv1.PipelineVersion{Graph: &ingestionv1.PipelineGraph{}})
	if err != nil {
		t.Fatalf("CreatePipelineVersion: %v", err)
	}
	for _, run := range []filament.RunID{runOne, runHighWater} {
		if err := store.SaveRun(ctx, filament.RunState{
			Run: run, Tenant: tenantA, Status: filament.RunCompleted,
			Request: filament.RunRequest{Tenant: tenantA, PipelineID: pipelineOne, PipelineVersionID: version.GetId()},
		}); err != nil {
			t.Fatalf("SaveRun %s: %v", run, err)
		}
	}
	routeKey := filament.ResourceCheckpointKey{
		PipelineID: pipelineOne, PipelineVersionID: version.GetId(), Route: "route/source/sink", Resource: "customers",
	}

	type promoteResult struct {
		saved bool
		err   error
	}
	promoteWhileResetHeld := func(key filament.ResourceCheckpointKey, decide filament.CheckpointPromotionDecider) (chan promoteResult, chan *filament.ResourceCheckpointState) {
		done := make(chan promoteResult, 1)
		decided := make(chan *filament.ResourceCheckpointState, 1)
		go func() {
			saved, err := store.PromoteResourceCheckpoint(ctx, tenantA, key, runOne, func(stored *filament.ResourceCheckpointState, runs filament.PromotionRunReader) (filament.Checkpoint, bool, error) {
				decided <- stored
				return decide(stored, runs)
			})
			done <- promoteResult{saved: saved, err: err}
		}()
		select {
		case res := <-done:
			t.Fatalf("promotion finished while the reset held its locks: saved %v, err %v", res.saved, res.err)
		case <-time.After(150 * time.Millisecond):
		}
		return done, decided
	}

	// Stream checkpoint: the reset deletes the checkpoint and
	// returns the member to pending, holding the stream and
	// resource locks the promotion needs.
	for _, connection := range []filament.Connection{
		{ID: connectionOne, Tenant: tenantA, Kind: filament.ConnectorKindSource, Name: "source", Connector: "postgres"},
		{ID: connectionTwo, Tenant: tenantA, Kind: filament.ConnectorKindSink, Name: "sink", Connector: "postgres"},
	} {
		if _, err := store.CreateConnection(ctx, connection); err != nil {
			t.Fatalf("CreateConnection: %v", err)
		}
	}
	stream, err := store.ResolveReplicationStream(ctx, filament.ReplicationStream{
		ID: replicationOne, Tenant: tenantA, PipelineID: pipelineOne, Route: "route/source/sink",
		SourceConnectionID: connectionOne, SinkConnectionID: connectionTwo,
		ConsumerName:          "filament_60000000000040008000000000000001",
		ConsumerConfig:        map[string]any{"kind": "postgres_lsn", "publication": "filament"},
		ContinuityFingerprint: "compatible", CreatedFromPipelineVersionID: version.GetId(),
	})
	if err != nil {
		t.Fatalf("ResolveReplicationStream: %v", err)
	}
	if _, err := store.ReconcileReplicationStreamResources(ctx, stream.ID, tenantA, []string{"customers"}, "snapshot"); err != nil {
		t.Fatalf("ReconcileReplicationStreamResources: %v", err)
	}
	streamKey := routeKey
	streamKey.ReplicationStreamID = stream.ID
	if err := store.SaveResourceCheckpoint(ctx, tenantA, filament.ResourceCheckpointState{
		Key: streamKey, Run: runOne, Checkpoint: checkpoint.NewStreamDelta("customers", "0/20", 4),
	}); err != nil {
		t.Fatalf("SaveResourceCheckpoint stream seed: %v", err)
	}

	resetTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin reset transaction: %v", err)
	}
	defer resetTx.Rollback(ctx)
	var resourceID string
	if err := resetTx.QueryRow(ctx, "SELECT id FROM replication_streams WHERE id = $1 AND tenant_id = $2 FOR UPDATE", stream.ID, tenantA).Scan(&resourceID); err != nil {
		t.Fatalf("lock stream row: %v", err)
	}
	if err := resetTx.QueryRow(ctx, "SELECT id FROM replication_stream_resources WHERE replication_stream_id = $1 AND resource_name = $2 FOR UPDATE", stream.ID, "customers").Scan(&resourceID); err != nil {
		t.Fatalf("lock resource row: %v", err)
	}
	if _, err := resetTx.Exec(ctx, "DELETE FROM pipeline_resource_checkpoints WHERE replication_stream_resource_id = $1", resourceID); err != nil {
		t.Fatalf("reset delete checkpoint: %v", err)
	}
	if _, err := resetTx.Exec(ctx, "UPDATE replication_stream_resources SET status = 0, activated_at = NULL, error = NULL, updated_at = now() WHERE id = $1", resourceID); err != nil {
		t.Fatalf("reset resource status: %v", err)
	}
	if _, err := resetTx.Exec(ctx, "UPDATE replication_streams SET membership_revision = membership_revision + 1 WHERE id = $1", stream.ID); err != nil {
		t.Fatalf("reset stream revision: %v", err)
	}

	streamDone, streamDecided := promoteWhileResetHeld(streamKey, func(stored *filament.ResourceCheckpointState, runs filament.PromotionRunReader) (filament.Checkpoint, bool, error) {
		if stored == nil {
			return nil, false, nil
		}
		return checkpoint.NewStreamDelta("customers", "0/30", 5), true, nil
	})
	if err := resetTx.Commit(ctx); err != nil {
		t.Fatalf("commit reset transaction: %v", err)
	}
	res := <-streamDone
	if res.err != nil || res.saved {
		t.Fatalf("stream promotion after reset commit = saved %v, err %v, want not saved", res.saved, res.err)
	}
	if stored := <-streamDecided; stored != nil {
		t.Fatalf("stream decision stored = run %q raw %v, want no checkpoint after the reset", stored.Run, stored.Checkpoint.Raw())
	}
	if _, err := store.LoadResourceCheckpoint(ctx, tenantA, streamKey); !errors.Is(err, filament.ErrNotFound) {
		t.Fatalf("stream checkpoint after reset and promotion err = %v, want ErrNotFound", err)
	}

	// Route checkpoint: the reset marker write holds the
	// checkpoint row lock while the promotion waits on it.
	if err := store.SaveResourceCheckpoint(ctx, tenantA, filament.ResourceCheckpointState{
		Key: routeKey, Run: runOne, Checkpoint: checkpoint.NewStreamDelta("customers", "0/20", 4),
	}); err != nil {
		t.Fatalf("SaveResourceCheckpoint route seed: %v", err)
	}
	markerCursor, err := json.Marshal(checkpoint.NewResetCheckpoint("customers").Raw())
	if err != nil {
		t.Fatalf("marshal reset marker: %v", err)
	}
	markerTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin marker transaction: %v", err)
	}
	defer markerTx.Rollback(ctx)
	if _, err := markerTx.Exec(ctx, "UPDATE pipeline_resource_checkpoints SET cursor = $1, last_run_id = $2, updated_at = now() WHERE tenant_id = $3 AND pipeline_id = $4 AND pipeline_version_id = $5 AND route_key = $6 AND resource_name = $7",
		markerCursor, runHighWater, tenantA, routeKey.PipelineID, routeKey.PipelineVersionID, routeKey.Route, routeKey.Resource); err != nil {
		t.Fatalf("marker write: %v", err)
	}

	routeDone, routeDecided := promoteWhileResetHeld(routeKey, func(stored *filament.ResourceCheckpointState, runs filament.PromotionRunReader) (filament.Checkpoint, bool, error) {
		if stored != nil && checkpoint.IsResetCheckpoint(stored.Checkpoint) {
			return nil, false, nil
		}
		return checkpoint.NewStreamDelta("customers", "0/30", 5), true, nil
	})
	if err := markerTx.Commit(ctx); err != nil {
		t.Fatalf("commit marker transaction: %v", err)
	}
	res = <-routeDone
	if res.err != nil || res.saved {
		t.Fatalf("route promotion after marker commit = saved %v, err %v, want not saved", res.saved, res.err)
	}
	stored := <-routeDecided
	if stored == nil || stored.Run != runHighWater || !checkpoint.IsResetCheckpoint(stored.Checkpoint) {
		t.Fatalf("route decision stored = %+v, want the reset marker", stored)
	}
	loaded, err := store.LoadResourceCheckpoint(ctx, tenantA, routeKey)
	if err != nil || loaded.Run != runHighWater || !checkpoint.IsResetCheckpoint(loaded.Checkpoint) {
		t.Fatalf("route checkpoint after marker and promotion = %+v, err %v, want the marker untouched", loaded, err)
	}
}

func TestStore_ReplicationStreamAdmissionRollsBackOnRouteOverlap(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	for _, connection := range []filament.Connection{
		{ID: connectionOne, Tenant: tenantA, Kind: filament.ConnectorKindSource, Name: "source", Connector: "postgres"},
		{ID: connectionTwo, Tenant: tenantA, Kind: filament.ConnectorKindSink, Name: "sink", Connector: "postgres"},
	} {
		if _, err := store.CreateConnection(ctx, connection); err != nil {
			t.Fatalf("CreateConnection: %v", err)
		}
	}
	if _, err := store.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: pipelineOne, TenantId: tenantA, Name: "cdc-overlap"}); err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	version, err := store.CreatePipelineVersion(ctx, tenantA, pipelineOne, &ingestionv1.PipelineVersion{Graph: &ingestionv1.PipelineGraph{}})
	if err != nil {
		t.Fatalf("CreatePipelineVersion: %v", err)
	}
	first := filament.ReplicationStream{
		ID: replicationOne, Tenant: tenantA, PipelineID: pipelineOne, Route: "route/source/sink",
		SourceConnectionID: connectionOne, SinkConnectionID: connectionTwo,
		ConsumerName: "filament_60000000000040008000000000000001", ContinuityFingerprint: "first",
		CreatedFromPipelineVersionID: version.GetId(),
	}
	if err := store.CreateRunWithReplicationStream(ctx, filament.RunState{
		Run: runOne, Tenant: tenantA, Status: filament.RunPaused,
		Request: filament.RunRequest{
			Tenant: tenantA, PipelineID: pipelineOne, PipelineVersionID: version.GetId(),
			CheckpointRoute: first.Route,
		},
	}, first); err != nil {
		t.Fatalf("CreateRunWithReplicationStream first: %v", err)
	}

	second := first
	second.ID = replicationTwo
	second.ConsumerName = "filament_60000000000040008000000000000002"
	second.ContinuityFingerprint = "second"
	err = store.CreateRunWithReplicationStream(ctx, filament.RunState{
		Run: runHighWater, Tenant: tenantA, Status: filament.RunRequested,
		Request: filament.RunRequest{
			Tenant: tenantA, PipelineID: pipelineOne, PipelineVersionID: version.GetId(),
			CheckpointRoute: second.Route,
		},
	}, second)
	if !errors.Is(err, filament.ErrRunOverlap) {
		t.Fatalf("overlapping admission error = %v, want ErrRunOverlap", err)
	}
	active, err := store.LoadReplicationStream(ctx, first.ID)
	if err != nil || active.Status != filament.ReplicationStreamActive {
		t.Fatalf("predecessor after rejected admission = %+v, err = %v", active, err)
	}
	if _, err := store.LoadReplicationStream(ctx, second.ID); !errors.Is(err, filament.ErrNotFound) {
		t.Fatalf("rejected successor exists: %v", err)
	}
}
