package postgres

import (
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/datastore/postgres/sqlcgen"
)

func TestAlignedLegacyPosition(t *testing.T) {
	const set = "24bc7850-2c16-11e6-a073-0242ac110002:1-15"
	for _, tc := range []struct{ connector, first, second, want string }{
		{"postgres", "0/FF", "0/FF", "0/FF"},
		{"postgres", "0/FF", "0/AB", ""},
		{"postgres", "0/FE@0/FF", "0/FE@0/FF", ""},
		{"mysql", "gtid:" + set, "gtid:" + set, set},
		{"mysql", "binlog.1:23", "binlog.1:23", ""},
		{"sqlserver", "0000002b00000f380001", "0000002b00000f380001", "0000002b00000f380001"},
	} {
		rows := []filament.ResourceCheckpointState{
			{Key: filament.ResourceCheckpointKey{Resource: "a"}, Run: "one", Checkpoint: checkpoint.NewStreamDelta("a", tc.first, 10)},
			{Key: filament.ResourceCheckpointKey{Resource: "b"}, Run: "one", Checkpoint: checkpoint.NewStreamDelta("b", tc.second, 2)},
		}
		resources := []string{"b", "a"}
		if got, _ := alignedLegacyPosition(tc.connector, resources, rows); got != tc.want {
			t.Errorf("%s %s got %q want %q", tc.connector, tc.first, got, tc.want)
		}
		if got, _ := alignedLegacyPosition(tc.connector, resources, rows[:1]); got != "" {
			t.Error("accepted missing checkpoint")
		}
		rows[1].Run = "two"
		if got, _ := alignedLegacyPosition(tc.connector, resources, rows); got != "" {
			t.Error("accepted mixed writers")
		}
	}
}

func TestLegacyPositionUntilFirstEpoch(t *testing.T) {
	prior, err := json.Marshal(filament.RunSpec{LegacyCDCPosition: "0/FF"})
	if err != nil {
		t.Fatal(err)
	}
	stream := &sqlcgen.ReplicationStream{CurrentRunID: pgtype.Text{String: "failed", Valid: true}, RunSpec: prior}
	for epoch, want := range []string{"0/FF", ""} {
		stream.LastEpoch = int64(epoch)
		var next filament.RunSpec
		if err := migrateLegacyCDC(t.Context(), nil, stream, filament.RunRequest{}, nil, &next); err != nil || next.LegacyCDCPosition != want {
			t.Fatalf("epoch %d position=%q err=%v", epoch, next.LegacyCDCPosition, err)
		}
	}
}
