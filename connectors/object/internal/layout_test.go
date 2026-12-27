package object

import (
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
)

func TestContinuousLayoutPreservesRunAndRefreshesDate(t *testing.T) {
	partition, err := ParsePartition("{{.Run}}/dt={{.Date}}")
	if err != nil {
		t.Fatal(err)
	}
	started := time.Date(2026, 1, 1, 23, 59, 0, 0, time.UTC)
	first := filament.RunSpec{Run: "real-run", StartedAt: started, SinkWriteID: "write-a", SinkWriteStartedAt: started}
	second := first
	second.SinkWriteID = "write-b"
	second.SinkWriteStartedAt = started.Add(2 * time.Minute)
	for _, tc := range []struct {
		run  filament.RunSpec
		date string
	}{{first, "2026-01-01"}, {second, "2026-01-02"}} {
		l := NewLayout("exports", partition, ".json", tc.run)
		key, err := l.Object("items", 0)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(key, "real-run/dt="+tc.date+"/"+string(tc.run.SinkWriteID)+".0000.json") {
			t.Fatalf("wrong object identity or partition: %s", key)
		}
		if l.Run() != "real-run" || !strings.Contains(l.Success(), "real-run/"+string(tc.run.SinkWriteID)+"/") {
			t.Fatalf("wrong manifest identity: %+v", l)
		}
	}
}

func TestResumedLayoutKeepsObjectsFromBeforeThePause(t *testing.T) {
	partition, err := ParsePartition(DefaultPartition)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	run := filament.RunSpec{Run: "real-run", StartedAt: started}
	resumed := run
	resumed.ResumeWriteID = "resume-a"
	boundary := resumed
	boundary.SinkWriteID, boundary.SinkWriteStartedAt = "write-a", started
	for _, tc := range []struct {
		run             filament.RunSpec
		object, success string
	}{
		{run, "exports/items/dt=2026-01-01/real-run.0000.json", "exports/_runs/real-run/_SUCCESS.json"},
		{resumed, "exports/items/dt=2026-01-01/resume-a.0000.json", "exports/_runs/real-run/resume-a/_SUCCESS.json"},
		{boundary, "exports/items/dt=2026-01-01/write-a.0000.json", "exports/_runs/real-run/write-a/_SUCCESS.json"},
	} {
		l := NewLayout("exports", partition, ".json", tc.run)
		key, err := l.Object("items", 0)
		if err != nil {
			t.Fatal(err)
		}
		if key != tc.object || l.Success() != tc.success || l.Run() != "real-run" {
			t.Errorf("layout = %s, %s for run %s, want %s, %s", key, l.Success(), l.Run(), tc.object, tc.success)
		}
	}
}
