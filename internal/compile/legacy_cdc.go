package compile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/internal/continuity"
)

// Deprecated(legacy-cdc): Remove after checkpoint migration.
type legacyCDCStore interface {
	LegacyCDC(context.Context, filament.RunRequest) (*filament.LegacyCDC, error)
}

// Both execution modes consult the same migration evidence before admission.
//
// Deprecated(legacy-cdc): Remove after checkpoint migration.
func (c *Compiler) legacyCheckpoint(ctx context.Context, req filament.RunRequest, group *routeGroup, connections map[string]filament.Connection, source, sink filament.ConfigSchema, planner map[string]any) (*filament.LegacyCDC, error) {
	store, ok := c.Store.(legacyCDCStore)
	if !ok {
		return nil, nil
	}
	legacy, err := store.LegacyCDC(ctx, req)
	if err != nil || legacy == nil {
		return nil, err
	}
	// A full resync starts with no seed. Normal generation review still
	// applies to an existing slot, so it cannot silently change ownership.
	if len(req.Resources) > 0 && !slices.ContainsFunc(req.Resources, func(name string) bool { return !slices.Contains(req.Resync, name) }) {
		return nil, nil
	}
	if legacy.Position == "" {
		return nil, fmt.Errorf("%w: CDC route %q has no common completed legacy checkpoint. Complete a catch-up on the previous version if supported, or resync all resources on this route", ErrPrecondition, req.CheckpointRoute)
	}
	if legacy.StreamID == "" {
		return legacy, nil
	}
	mode, err := group.routeWriteMode()
	if err != nil {
		return nil, err
	}
	fingerprint, err := continuity.Fingerprint(continuity.Endpoint(req.Source, source), continuity.Endpoint(req.Sink, sink), planner, []any{"bounded", mode, group.destinations()})
	if err != nil {
		return nil, err
	}
	original, err := replicationStreamContinuityFingerprint(group, connections, req.Source.Connector, planner, req.Sink)
	if err != nil {
		return nil, err
	}
	if legacy.Fingerprint != fingerprint && legacy.Fingerprint != original {
		return nil, fmt.Errorf("%w: CDC route %q has incompatible legacy settings, resync all resources on this route", ErrPrecondition, req.CheckpointRoute)
	}
	return legacy, nil
}

// replicationStreamContinuityFingerprint reproduces the original bounded CDC
// hash for in-place upgrades. Versions have no role in the new identity.
func replicationStreamContinuityFingerprint(group *routeGroup, connections map[string]filament.Connection, sourceConnector string, sourceContinuity map[string]any, sinkRef filament.Ref) (string, error) {
	writeMode, err := group.routeWriteMode()
	if err != nil {
		return "", err
	}
	sourceConnection := connections[group.source.GetConnectionId()]
	sinkConnection := connections[group.sink.GetConnectionId()]
	identity := struct {
		SourceConnector         string            `json:"source_connector"`
		SourceConnectionID      string            `json:"source_connection_id"`
		SourceConnectionVersion int64             `json:"source_connection_version"`
		SourceContinuity        map[string]any    `json:"source_continuity"`
		SinkConnector           string            `json:"sink_connector"`
		SinkConnectionID        string            `json:"sink_connection_id"`
		SinkConnectionVersion   int64             `json:"sink_connection_version"`
		SinkConfig              map[string]any    `json:"sink_config"`
		WriteMode               string            `json:"write_mode"`
		DestinationResources    map[string]string `json:"destination_resources,omitempty"`
	}{
		SourceConnector: sourceConnector, SourceConnectionID: sourceConnection.ID,
		SourceConnectionVersion: sourceConnection.Version,
		SourceContinuity:        sourceContinuity,
		SinkConnector:           sinkRef.Connector, SinkConnectionID: sinkConnection.ID,
		SinkConnectionVersion: sinkConnection.Version, SinkConfig: sinkRef.Config,
		WriteMode:            fmt.Sprint(writeMode),
		DestinationResources: group.destinations(),
	}
	raw, err := json.Marshal(identity)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
