package sqlcursor

import (
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
)

func TestCheckSettings(t *testing.T) {
	if err := CheckSettings("t", filament.ResourceCursorConfig{Field: "id", LookbackSeconds: 30}); err != nil {
		t.Fatal(err)
	}
	if err := CheckSettings("t", filament.ResourceCursorConfig{LookbackSeconds: -1}); err == nil {
		t.Fatal("a negative lookback was accepted")
	}
}

func TestReusePlanResetsOnChangedStart(t *testing.T) {
	cols, types := []string{"id"}, []string{"bigint"}
	prev := checkpoint.KeysetCheckpoint{
		Mode: checkpoint.ModeIncremental, Cols: cols, Types: types,
		Shards: []checkpoint.KeysetShard{{}}, Meta: map[string]string{MetaStart: "100"},
	}.ToCheckpoint("t")
	if _, ok := ReusePlan("t", prev, cols, types, "100"); !ok {
		t.Fatal("same start should reuse the plan")
	}
	if _, ok := ReusePlan("t", prev, cols, types, "200"); ok {
		t.Fatal("changed start should reset the plan")
	}
	if _, ok := ReusePlan("t", prev, []string{"updated_at"}, types, "100"); ok {
		t.Fatal("changed cursor should reset the plan")
	}
}

func TestConventionalRank(t *testing.T) {
	if ConventionalRank("Updated_At") != 2 || ConventionalRank("ModifiedOn") >= AfterConventional || ConventionalRank("created_at") != 0 {
		t.Fatal("conventional ranks out of order")
	}
}
