package mysql

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
)

func TestMariaDBSourceSpec(t *testing.T) {
	spec := NewMariaDB().Spec()
	if spec.Name != "mariadb" || spec.Stream != nil {
		t.Fatalf("spec %s, stream %v", spec.Name, spec.Stream)
	}
	if want := []filament.ReadMode{filament.ModeFull, filament.ModeIncremental, filament.ModeCDC}; !slices.Equal(spec.Modes, want) {
		t.Fatalf("modes %v, want %v", spec.Modes, want)
	}
	mysql := New().Spec()
	if mysql.Name != "mysql" || mysql.Stream == nil || !slices.Contains(mysql.Modes, filament.ModeCDC) {
		t.Fatalf("mysql spec changed: %#v", mysql)
	}
}

func TestMariaDBSourceRefusesAContinuousStream(t *testing.T) {
	ctx := context.Background()
	_, planErr := NewMariaDB().PlanReplicationStream(filament.ReplicationStreamPlanningRequest{Execution: filament.ExecutionContinuous})
	_, openErr := NewMariaDB().OpenStream(ctx, filament.StreamOpenOpts{})
	for name, err := range map[string]error{"plan": planErr, "open": openErr} {
		if !errors.Is(err, filament.ErrUnsupported) {
			t.Errorf("%s: error = %v, want unsupported", name, err)
		}
	}
}

func TestGTIDReadErrorsNameTheServersVariable(t *testing.T) {
	// Nothing listens on port 1, so the read fails.
	db, err := sql.Open("mysql", "u:p@tcp(127.0.0.1:1)/d")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for f, want := range map[flavor]string{flavorMySQL: "gtid_executed", flavorMariaDB: "gtid_binlog_pos"} {
		_, err := (&Source{flavor: f, db: db}).gtidExecuted(context.Background())
		if err == nil || !strings.Contains(err.Error(), "read "+want) {
			t.Errorf("%s: error = %v, want it to name %s", f.name(), err, want)
		}
	}
}
