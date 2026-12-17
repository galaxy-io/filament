package mysql

import (
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"math"
	"strings"

	"github.com/galaxy-io/filament"
)

var _ filament.ReplicationStreamPlanner = (*Source)(nil)

// PlanReplicationStream gives a continuous stream its own replication client
// identity. MySQL holds no state for a replica: the binlog is kept for its
// retention period whoever reads it. What a stream owns is its server_id, which
// no two connected replicas may share. A bounded run plans nothing, and keeps
// the configured server_id.
func (s *Source) PlanReplicationStream(request filament.ReplicationStreamPlanningRequest) (filament.ReplicationStreamPlan, error) {
	if err := request.Execution.Validate(); err != nil {
		return filament.ReplicationStreamPlan{}, err
	}
	if request.Execution != filament.ExecutionContinuous || s.flavor == flavorMariaDB {
		return filament.ReplicationStreamPlan{}, filament.ErrUnsupported
	}
	if request.Config == nil {
		request.Config = filament.NewConfig(nil)
	}
	if err := validateContinuousConfig(request.Config, request.Resources); err != nil {
		return filament.ReplicationStreamPlan{}, err
	}
	if request.ReplicationStreamID == "" {
		return filament.ReplicationStreamPlan{}, errors.New("mysql source: replication stream ID is required")
	}
	serverID := streamServerID(request.ReplicationStreamID)
	if request.Config.Has("server_id") {
		configured := request.Config.Int("server_id")
		if configured <= 0 || configured > math.MaxUint32 {
			return filament.ReplicationStreamPlan{}, fmt.Errorf("mysql source: server_id %d is out of range", configured)
		}
		serverID = uint32(configured)
	}
	return filament.ReplicationStreamPlan{
		Resources:        append([]string(nil), request.Resources...),
		ConsumerName:     "filament_" + strings.ReplaceAll(request.ReplicationStreamID, "-", ""),
		ConsumerConfig:   map[string]any{"kind": s.flavor.name() + "_gtid", "server_id": int64(serverID)},
		ContinuityConfig: map[string]any{"database": request.Config.String("database")},
	}, nil
}

// BindReplicationStream runs a stream with the server_id it was planned with.
func (s *Source) BindReplicationStream(config map[string]any, stream filament.ReplicationStream) (map[string]any, error) {
	id, err := boundServerID(stream.ConsumerConfig["server_id"])
	if err != nil {
		return nil, fmt.Errorf("mysql source: replication stream %q: %w", stream.ID, err)
	}
	out := maps.Clone(config)
	if out == nil {
		out = map[string]any{}
	}
	out["server_id"] = id
	return out, nil
}

// boundServerID reads a planned server_id as the integer the source's config
// reads, whether it was planned in this process or decoded from storage.
func boundServerID(v any) (int64, error) {
	var id int64
	switch n := v.(type) {
	case uint32:
		id = int64(n)
	case int:
		id = int64(n)
	case int64:
		id = n
	case float64:
		if n != math.Trunc(n) {
			return 0, fmt.Errorf("server_id %v is not an integer", n)
		}
		id = int64(n)
	case nil:
		return 0, errors.New("no server_id")
	default:
		return 0, fmt.Errorf("server_id has type %T", v)
	}
	if id <= 0 || id > math.MaxUint32 {
		return 0, fmt.Errorf("server_id %d is out of range", id)
	}
	return id, nil
}

// streamServerID derives a server_id from a stream's identity, away from the
// small numbers servers and replicas are usually given.
func streamServerID(stream string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(stream))
	return h.Sum32() | 1<<30
}

// validateContinuousConfig is pure admission shared by API validation and
// compilation.
func validateContinuousConfig(cfg filament.Config, resources []string) error {
	if cfg.String("replication") != string(filament.ReplicationCDC) {
		return errors.New("mysql continuous requires replication=cdc")
	}
	switch filament.SnapshotMode(cfg.String("snapshot_mode")) {
	case "", filament.SnapshotNone, filament.SnapshotInitial:
	default:
		return errors.New("mysql continuous: unsupported snapshot mode")
	}
	if len(resources) == 0 {
		return errors.New("mysql continuous requires explicit table selection")
	}
	seen := make(map[string]bool, len(resources))
	for _, resource := range resources {
		if resource == "" || seen[resource] {
			return errors.New("mysql continuous requires distinct, nonempty table names")
		}
		seen[resource] = true
	}
	return nil
}
