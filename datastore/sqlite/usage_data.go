package sqlite

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/datastore/sqlite/sqlcgen"
)

var _ filament.UsageDataStore = (*Store)(nil)

// LoadUsageInstall returns the install row, creating it on first use.
func (s *Store) LoadUsageInstall(ctx context.Context) (filament.UsageInstall, error) {
	err := s.q.CreateUsageInstall(ctx, sqlcgen.CreateUsageInstallParams{
		InstallID: strings.ReplaceAll(uuid.NewString(), "-", ""),
		CreatedAt: nowMillis(),
	})
	if err != nil {
		return filament.UsageInstall{}, fmt.Errorf("datastore/sqlite: create usage install: %w", err)
	}
	row, err := s.q.LoadUsageInstall(ctx)
	if err != nil {
		return filament.UsageInstall{}, fmt.Errorf("datastore/sqlite: load usage install: %w", err)
	}
	return filament.UsageInstall{ID: row.InstallID, CreatedAt: millisTime(row.CreatedAt)}, nil
}

// CountUsage reads what the install holds now and what ended or was created
// in [start, end).
func (s *Store) CountUsage(ctx context.Context, start, end time.Time) (filament.UsageCounts, error) {
	from, to := start.UnixMilli(), end.UnixMilli()
	totals, err := s.q.CountUsageTotals(ctx, sqlcgen.CountUsageTotalsParams{DayStart: from, DayEnd: to})
	if err != nil {
		return filament.UsageCounts{}, fmt.Errorf("datastore/sqlite: count usage: %w", err)
	}
	connections, err := s.q.ListUsageConnections(ctx)
	if err != nil {
		return filament.UsageCounts{}, fmt.Errorf("datastore/sqlite: list usage connections: %w", err)
	}
	pipelines, err := s.q.ListUsagePipelines(ctx)
	if err != nil {
		return filament.UsageCounts{}, fmt.Errorf("datastore/sqlite: list usage pipelines: %w", err)
	}
	notifiers, err := s.q.CountUsageNotifiers(ctx)
	if err != nil {
		return filament.UsageCounts{}, fmt.Errorf("datastore/sqlite: count usage notifiers: %w", err)
	}
	runs, err := s.q.CountUsageRuns(ctx, sqlcgen.CountUsageRunsParams{DayStart: from, DayEnd: to})
	if err != nil {
		return filament.UsageCounts{}, fmt.Errorf("datastore/sqlite: count usage runs: %w", err)
	}
	counts := filament.UsageCounts{
		Tenants:            totals.Tenants,
		Members:            totals.Members,
		Notifiers:          make(map[string]int64, len(notifiers)),
		WebhookEndpoints:   totals.WebhookEndpoints,
		PipelinesCreated:   totals.PipelinesCreated,
		ConnectionsCreated: totals.ConnectionsCreated,
		Records:            totals.Records,
		Bytes:              totals.Bytes,
	}
	for _, row := range connections {
		counts.Connections = append(counts.Connections, filament.UsageConnection{ID: row.ID, Kind: row.Kind, Connector: row.Connector, Deleted: row.IsDeleted != 0})
	}
	for _, row := range pipelines {
		graph, err := usageGraph(row.Graph)
		if err != nil {
			return filament.UsageCounts{}, err
		}
		counts.Pipelines = append(counts.Pipelines, filament.UsagePipeline{
			Continuous: row.ExecutionMode == int64(ingestionv1.ExecutionMode_EXECUTION_MODE_CONTINUOUS),
			Scheduled:  row.Scheduled != 0,
			Graph:      graph,
		})
	}
	for _, row := range notifiers {
		counts.Notifiers[row.NotificationType] = row.Notifiers
	}
	for _, row := range runs {
		graph, err := usageGraph(row.Graph)
		if err != nil {
			return filament.UsageCounts{}, err
		}
		counts.Runs = append(counts.Runs, filament.UsageRuns{Status: filament.RunStatus(row.Status), Scheduled: row.Scheduled != 0, Graph: graph, Count: row.Runs})
	}
	return counts, nil
}

func usageGraph(graphJSON string) (*ingestionv1.PipelineGraph, error) {
	graph := &ingestionv1.PipelineGraph{}
	if err := protojson.Unmarshal([]byte(graphJSON), graph); err != nil {
		return nil, fmt.Errorf("datastore/sqlite: unmarshal graph: %w", err)
	}
	return graph, nil
}
