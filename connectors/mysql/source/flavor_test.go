package mysql

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/galaxy-io/filament"
)

func TestMariaDBSourceSpec(t *testing.T) {
	spec := NewMariaDB().Spec()
	if spec.Name != "mariadb" || spec.Stream != nil {
		t.Fatalf("spec %s, stream %v", spec.Name, spec.Stream)
	}
	if want := []filament.ReadMode{filament.ModeFull, filament.ModeIncremental}; !slices.Equal(spec.Modes, want) {
		t.Fatalf("modes %v, want %v", spec.Modes, want)
	}
	for _, field := range spec.Config.Fields {
		if slices.Contains([]string{"replication", "server_id", "snapshot_mode"}, field.Name) {
			t.Errorf("spec offers CDC field %q", field.Name)
		}
	}
	mysql := New().Spec()
	if mysql.Name != "mysql" || mysql.Stream == nil || !slices.Contains(mysql.Modes, filament.ModeCDC) {
		t.Fatalf("mysql spec changed: %#v", mysql)
	}
}

func TestMariaDBSourceRefusesChangeCapture(t *testing.T) {
	ctx := context.Background()
	_, planErr := NewMariaDB().PlanReplicationStream(filament.ReplicationStreamPlanningRequest{Execution: filament.ExecutionContinuous})
	_, openErr := NewMariaDB().OpenStream(ctx, filament.StreamOpenOpts{})
	for name, err := range map[string]error{"plan": planErr, "open": openErr} {
		if !errors.Is(err, filament.ErrUnsupported) {
			t.Errorf("%s: error = %v, want unsupported", name, err)
		}
	}
}
