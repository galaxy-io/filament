package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"strings"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/datastore/postgres/sqlcgen"
)

// LegacyCDC previews migration without changing the slot or its checkpoints.
//
// Deprecated(legacy-cdc): Remove after checkpoint migration.
func (s *Store) LegacyCDC(ctx context.Context, r filament.RunRequest) (*filament.LegacyCDC, error) {
	exists, err := s.q.LegacyCDC(ctx, sqlcgen.LegacyCDCParams{TenantID: string(r.Tenant), PipelineID: r.PipelineID, RouteKey: r.CheckpointRoute})
	if err != nil || !exists {
		return nil, err
	}
	current, err := activeStream(ctx, s.q, filament.ReplicationStream{Tenant: r.Tenant, PipelineID: r.PipelineID, Route: r.CheckpointRoute})
	if err != nil {
		return nil, err
	}
	position, err := s.legacyPosition(ctx, r, current.ID)
	return &filament.LegacyCDC{StreamID: current.ID, Fingerprint: current.ContinuityFingerprint, Position: position}, err
}

func (s *Store) legacyPosition(ctx context.Context, r filament.RunRequest, id string) (string, error) {
	if len(r.Resources) == 0 || len(r.Resync) > 0 || len(r.PendingTables) > 0 {
		return "", nil
	}
	rows, err := s.ListResourceCheckpoints(ctx, r.Tenant, filament.ResourceCheckpointRoute{PipelineID: r.PipelineID, PipelineVersionID: r.PipelineVersionID, Route: r.CheckpointRoute, ReplicationStreamID: id})
	if err != nil {
		return "", err
	}
	position, run := alignedLegacyPosition(r.Source.Connector, r.Resources, rows)
	if position == "" {
		return "", nil
	}
	previous, err := s.LoadRun(ctx, r.Tenant, run)
	if errors.Is(err, filament.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	prior := previous.Request
	next := filament.RunState{Request: r}
	if previous.Status != filament.RunCompleted || prior.PipelineID != r.PipelineID || prior.CheckpointRoute != r.CheckpointRoute ||
		prior.SourceConnectionID != r.SourceConnectionID || prior.SinkConnectionID != r.SinkConnectionID ||
		len(next.ExecutionSpec().ChangedResources(previous.ExecutionSpec())) != 0 {
		return "", nil
	}
	// Version-scoped cursors have no stream fingerprint to check.
	if id == "" && (prior.PipelineVersionID != r.PipelineVersionID || !reflect.DeepEqual(prior.Source, r.Source) || !reflect.DeepEqual(prior.Sink, r.Sink)) {
		return "", nil
	}
	return position, nil
}

var (
	legacyWAL = regexp.MustCompile("^[0-9A-Fa-f]{1,8}/[0-9A-Fa-f]{1,8}$")
	legacyLSN = regexp.MustCompile("^[0-9A-Fa-f]{20}$")
)

func alignedLegacyPosition(connector string, resources []string, rows []filament.ResourceCheckpointState) (string, filament.RunID) {
	if len(rows) == 0 || len(rows) != len(resources) {
		return "", ""
	}
	selected := make(map[string]bool, len(resources))
	for _, name := range resources {
		selected[name] = true
	}
	var raw string
	run := rows[0].Run
	for _, row := range rows {
		value, _, ok := checkpoint.ParseStream(row.Checkpoint)
		if !ok || !selected[row.Key.Resource] || row.Run != run || raw != "" && value != raw {
			return "", ""
		}
		delete(selected, row.Key.Resource)
		raw = value
	}
	// Per-row WAL marks and file offsets cannot certify a complete log transaction.
	switch connector {
	case "postgres":
		if legacyWAL.MatchString(raw) {
			return raw, run
		}
	case "mysql":
		if set, ok := strings.CutPrefix(raw, "gtid:"); ok {
			return set, run
		}
	case "sqlserver":
		if legacyLSN.MatchString(raw) {
			return raw, run
		}
	}
	return "", ""
}

func migrateLegacyCDC(ctx context.Context, q *sqlcgen.Queries, stream *sqlcgen.ReplicationStream, r filament.RunRequest, legacy *filament.LegacyCDC, spec *filament.RunSpec) error {
	if stream.LastEpoch > 0 {
		return nil
	}
	if stream.CurrentRunID.Valid {
		// A failed first attempt may have opened the log without committing.
		var previous filament.RunSpec
		if err := json.Unmarshal(stream.RunSpec, &previous); err != nil {
			return err
		}
		spec.LegacyCDCPosition = previous.LegacyCDCPosition
		return nil
	}
	if legacy == nil {
		return nil
	}
	position, err := (&Store{q: q}).legacyPosition(ctx, r, legacy.StreamID)
	if err != nil {
		return err
	}
	if position == "" || position != legacy.Position || legacy.StreamID != "" && legacy.StreamID != stream.ID {
		return errors.New("legacy CDC checkpoint changed during admission, recompile the route")
	}
	spec.LegacyCDCPosition = position
	return nil
}
