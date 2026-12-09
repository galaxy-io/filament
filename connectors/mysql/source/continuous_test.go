package mysql

import (
	"errors"
	"testing"

	"github.com/galaxy-io/filament"
)

func TestGTIDCodecOrdersByContainment(t *testing.T) {
	const a = "3e11fa47-71ca-11e1-9e33-c80aa9429562"
	const b = "4f22fa47-71ca-11e1-9e33-c80aa9429562"
	at := func(set string) filament.Position { return filament.Position{Codec: PositionCodec, Value: []byte(set)} }
	for _, c := range []struct {
		x, y string
		want filament.PositionOrder
	}{
		{a + ":1-5", a + ":1-5", filament.PositionEqual},
		{a + ":1-5", a + ":1-6", filament.PositionBefore},
		{a + ":1-6", a + ":1-5", filament.PositionAfter},
		{"", a + ":1", filament.PositionBefore},
		{a + ":1-5", a + ":1-5," + b + ":1", filament.PositionBefore},
		{a + ":1-5", b + ":1-5", filament.PositionIncomparable},
		{a + ":1-3:5", a + ":1-4", filament.PositionIncomparable},
	} {
		got, err := GTIDCodec{}.Compare(at(c.x), at(c.y))
		if err != nil || got != c.want {
			t.Errorf("Compare(%q, %q) = %v %v, want %v", c.x, c.y, got, err, c.want)
		}
	}
	canonical, err := GTIDCodec{}.Canonicalize(at(a + ":1-3," + a + ":4-6"))
	if err != nil || string(canonical.Value) != a+":1-6" {
		t.Errorf("Canonicalize = %q %v", canonical.Value, err)
	}
	if _, err := (GTIDCodec{}).Canonicalize(at("not a set")); err == nil {
		t.Error("accepted a malformed set")
	}
}

func TestPlanReplicationStream(t *testing.T) {
	cdc := filament.NewConfig(map[string]any{"replication": "cdc"})
	if _, err := New().PlanReplicationStream(filament.ReplicationStreamPlanningRequest{ReplicationStreamID: "s", Config: cdc}); !errors.Is(err, filament.ErrUnsupported) {
		t.Fatalf("bounded plan = %v, want unsupported", err)
	}
	request := filament.ReplicationStreamPlanningRequest{Execution: filament.ExecutionContinuous, ReplicationStreamID: "a-b", Config: cdc, Resources: []string{"t"}}
	plan, err := New().PlanReplicationStream(request)
	if err != nil {
		t.Fatal(err)
	}
	id, ok := plan.ConsumerConfig["server_id"].(uint32)
	if !ok || id < 1<<30 || plan.ConsumerName != "filament_ab" {
		t.Fatalf("plan = %+v", plan)
	}
	other, err := New().PlanReplicationStream(filament.ReplicationStreamPlanningRequest{Execution: filament.ExecutionContinuous, ReplicationStreamID: "c-d", Config: cdc, Resources: []string{"t"}})
	if err != nil || other.ConsumerConfig["server_id"] == id {
		t.Fatalf("two streams share server_id %v: %v", id, err)
	}
	request.Config = filament.NewConfig(map[string]any{"replication": "cdc", "server_id": 77})
	if plan, err = New().PlanReplicationStream(request); err != nil || plan.ConsumerConfig["server_id"] != uint32(77) {
		t.Fatalf("configured server_id: %+v %v", plan.ConsumerConfig, err)
	}
	bound, err := New().BindReplicationStream(map[string]any{"replication": "cdc"}, filament.ReplicationStream{ConsumerConfig: map[string]any{"server_id": float64(77)}})
	if err != nil || bound["server_id"] != float64(77) {
		t.Fatalf("bound = %v %v", bound, err)
	}
}
