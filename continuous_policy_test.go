package filament_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
	kafka "github.com/galaxy-io/filament/connectors/kafka/sink"
	nats "github.com/galaxy-io/filament/connectors/nats/sink"
	postgres "github.com/galaxy-io/filament/connectors/postgres/sink"
	rabbitmq "github.com/galaxy-io/filament/connectors/rabbitmq/sink"
)

type auditPolicySource struct {
	filament.Source
	spec filament.ConnectorSpec
}

func (s auditPolicySource) Spec() filament.ConnectorSpec { return s.spec }
func TestSavedContinuousSinkPoliciesRemainAdmissible(t *testing.T) {
	rows := filament.ConnectorSpec{Stream: &filament.StreamCapabilities{Input: filament.InputRows, Delivery: filament.DeliveryReplayableAtLeastOnce}}
	changes := filament.ConnectorSpec{Stream: &filament.StreamCapabilities{Input: filament.InputChanges, Delivery: filament.DeliveryReplayableAtLeastOnce, EmitsOps: []filament.Operation{filament.OpInsert, filament.OpUpdate, filament.OpDelete}}}
	oldMessage := filament.WritePolicyCapability{Mode: filament.WriteAppend, AcceptsOps: []filament.Operation{filament.OpInsert, filament.OpUpdate, filament.OpDelete}, Atomicity: filament.AtomicityRecord, Durability: filament.DurabilityAfterApply}
	oldPostgres := filament.WriteCapabilities(filament.IngestionFullAppend)[0]
	oldPostgres.Durability = filament.DurabilityAfterCommit
	for _, tc := range []struct {
		name   string
		sink   filament.Sink
		source filament.ConnectorSpec
		policy filament.WritePolicyCapability
	}{
		{"kafka", kafka.New(), changes, oldMessage}, {"nats", nats.New(), changes, oldMessage}, {"rabbitmq", rabbitmq.New(), changes, oldMessage}, {"postgres", postgres.New(), rows, oldPostgres},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := filament.RunSpec{Resources: []string{"items"}, WritePolicies: map[string]filament.WritePolicy{"items": {Capability: tc.policy}}}
			policies, _, err := filament.PlanContinuousRun(auditPolicySource{spec: tc.source}, tc.sink, spec)
			if err != nil {
				t.Fatal(err)
			}
			if policies["items"].Capability.RequiresPK || policies["items"].Capability.RequiresOrder {
				t.Fatal("legacy keyless/unordered append restricted")
			}
			plan, err := filament.PlanContinuousWrite(tc.source, tc.sink.Spec(), filament.WriteAppend)
			if err != nil {
				t.Fatal(err)
			}
			if plan.Policy.Capability.Durability != tc.policy.Durability {
				t.Fatalf("durability changed: %+v", plan.Policy.Capability)
			}
		})
	}
}

// replayBoundSink wraps a real sink to add a config-driven ReplayBound, the
// way a sink with an exactly-once setting declares it.
type replayBoundSink struct {
	filament.Sink
	err error
}

func (s replayBoundSink) RequiresRepeatableReplay(cfg filament.Config) (bool, error) {
	return cfg.String("delivery") == "exactly_once", s.err
}

// A sink config that needs a repeatable replay plans only with a source that
// declares one.
func TestContinuousRunNeedsARepeatableReplayWhenTheSinkConfigSays(t *testing.T) {
	changes := func(replay filament.ReplayGuarantee) filament.ConnectorSpec {
		return filament.ConnectorSpec{Name: "db", Stream: &filament.StreamCapabilities{Input: filament.InputChanges, Delivery: filament.DeliveryReplayableAtLeastOnce, EmitsOps: []filament.Operation{filament.OpInsert, filament.OpUpdate, filament.OpDelete}, Ordering: []filament.Ordering{filament.OrderingGlobalStrict}, Replay: replay}}
	}
	policy := filament.WritePolicyCapability{Mode: filament.WriteAppend, AcceptsOps: []filament.Operation{filament.OpInsert, filament.OpUpdate, filament.OpDelete}, Atomicity: filament.AtomicityRecord, Durability: filament.DurabilityAfterApply}
	plan := func(source filament.ConnectorSpec, delivery string, hookErr error) error {
		spec := filament.RunSpec{Resources: []string{"items"}, WritePolicies: map[string]filament.WritePolicy{"items": {Capability: policy}}, Sink: filament.Ref{Config: map[string]any{"delivery": delivery}}}
		_, _, err := filament.PlanContinuousRun(auditPolicySource{spec: source}, replayBoundSink{Sink: kafka.New(), err: hookErr}, spec)
		return err
	}
	if err := plan(changes(""), "exactly_once", nil); err == nil || !strings.Contains(err.Error(), `source "db" does not promise`) {
		t.Fatalf("source without a repeatable replay planned: %v", err)
	}
	if err := plan(changes(filament.ReplayRepeatable), "exactly_once", nil); err != nil {
		t.Fatalf("repeatable source refused: %v", err)
	}
	if err := plan(changes(""), "at_least_once", nil); err != nil {
		t.Fatalf("config that needs no repeatable replay refused: %v", err)
	}
	if err := plan(changes(filament.ReplayRepeatable), "exactly_once", errors.New("bad delivery")); err == nil || !strings.Contains(err.Error(), "bad delivery") {
		t.Fatalf("hook error lost: %v", err)
	}
}
