package filament

import (
	"context"
	"fmt"
	"reflect"
	"slices"
)

// ContinuousWritePlan is the pure compatibility decision shared by admission,
// API validation, and worker startup. Keys are bound from live schemas later.
type ContinuousWritePlan struct {
	Policy   WritePolicy
	Ordering Ordering
}

// PlanContinuousWrite selects a compatible finite write policy. Runtime limits
// belong here rather than being inferred from connector names or bounded modes.
func PlanContinuousWrite(source ConnectorSpec, sink SinkSpec, mode WriteMode) (ContinuousWritePlan, error) {
	return planContinuousWrite(source, sink, mode, nil)
}

func planContinuousWrite(source ConnectorSpec, sink SinkSpec, mode WriteMode, submitted *WritePolicyCapability) (ContinuousWritePlan, error) {
	fail := func(message string) (ContinuousWritePlan, error) {
		return ContinuousWritePlan{}, fmt.Errorf("continuous planning: %s", message)
	}
	input := source.Stream
	if input == nil || input.Delivery != DeliveryReplayableAtLeastOnce {
		return fail("source must provide replayable input")
	}
	ops := slices.Clone(input.EmitsOps)
	switch input.Input {
	case InputRows, InputMessages:
		if len(ops) == 0 {
			ops = []Operation{OpInsert}
		}
	case InputChanges:
		if len(ops) == 0 {
			return fail("change sources must declare emitted operations")
		}
	default:
		return fail("unsupported input semantics")
	}
	for _, op := range ops {
		if op != OpInsert && op != OpUpdate && op != OpDelete {
			return fail("unknown source operation")
		}
	}
	// Replacement requires a finite snapshot and a completion/swap protocol.
	if mode == WriteReplace {
		return fail("replacement requires bounded snapshot completion")
	}
	switch mode {
	case WriteAppend, WriteUpsert, WriteMerge, WriteDelete:
	default:
		return fail("unknown streaming write mode")
	}
	var selected *ContinuousWritePlan
	for _, candidate := range sink.Capabilities.WritePolicies {
		if candidate.Mode != mode || !continuousWriteCapability(candidate) || (submitted != nil && !sameStreamCapability(*submitted, candidate)) {
			continue
		}
		compatible := true
		for _, op := range ops {
			compatible = compatible && candidate.Accepts(op)
		}
		if !compatible {
			continue
		}
		ordering := OrderingNone
		if candidate.RequiresOrder {
			// RequiresOrder has no domain scope. Only a global guarantee safely
			// satisfies it; partition and transaction scheduling need richer contracts.
			if !slices.Contains(input.Ordering, OrderingGlobalStrict) {
				continue
			}
			ordering = OrderingGlobalStrict
		}
		candidate.AcceptsOps = slices.Clone(candidate.AcceptsOps)
		policy := WritePolicy{Capability: candidate, Checkpoint: CheckpointAfterCommit}
		if mode == WriteUpsert {
			policy.Version.Strategy = VersionInsertOrder
		}
		plan := ContinuousWritePlan{Policy: policy, Ordering: ordering}
		// Prefer a finite-write transaction when the sink supports one. Bounded
		// planning retains its independent batch-durable choice.
		if submitted != nil || candidate.Durability == DurabilityAfterCommit {
			return plan, nil
		}
		if selected == nil {
			selected = &plan
		}
	}
	if selected != nil {
		return *selected, nil
	}
	return fail(fmt.Sprintf("sink %q has no compatible write policy for %q (operations, ordering, or durability)", sink.Name, mode))
}

// PlanContinuousRun requires an explicit write policy for every resource, either
// resource-specific or supplied as the default policy. IngestionTypes are not
// used to infer continuous policies. The sink declaration is authoritative;
// stale or weakened submitted capabilities
// are rejected. It is safe to repeat this before opening I/O.
func PlanContinuousRun(source Source, sink Sink, spec RunSpec) (map[string]WritePolicy, Ordering, error) {
	if err := ValidateContinuous(source.Spec(), sink.Spec()); err != nil {
		return nil, "", err
	}
	if err := validateReplay(source.Spec(), sink, NewConfig(spec.Sink.Config)); err != nil {
		return nil, "", err
	}
	policies := make(map[string]WritePolicy, len(spec.Resources))
	ordering := OrderingNone
	for _, resource := range spec.Resources {
		if resource == "" {
			return nil, "", fmt.Errorf("continuous planning: empty resource")
		}
		if _, exists := policies[resource]; exists {
			return nil, "", fmt.Errorf("continuous planning: duplicate resource %q", resource)
		}
		submitted, ok := spec.WritePolicies[resource]
		if !ok {
			submitted, ok = spec.WritePolicies[""]
		}
		if !ok {
			return nil, "", fmt.Errorf("continuous planning: explicit write policy required for %q", resource)
		}
		plan, err := planContinuousWrite(source.Spec(), sink.Spec(), submitted.Capability.Mode, &submitted.Capability)
		if err != nil {
			return nil, "", fmt.Errorf("resource %q: %w", resource, err)
		}
		if submitted.Version != (VersionPolicy{}) && submitted.Version != plan.Policy.Version {
			return nil, "", fmt.Errorf("continuous planning: unsupported version policy for %q", resource)
		}
		policy := plan.Policy
		policy.Resource = resource
		policy.DestinationResource = submitted.DestinationResource
		policies[resource] = policy
		if plan.Ordering == OrderingGlobalStrict {
			ordering = plan.Ordering
		}
	}
	return policies, ordering, nil
}

// validateReplay fails a sink config that needs a repeatable replay when the
// source does not declare one.
func validateReplay(source ConnectorSpec, sink Sink, cfg Config) error {
	bound, ok := sink.(ReplayBound)
	if !ok {
		return nil
	}
	needs, err := bound.RequiresRepeatableReplay(cfg)
	if err != nil {
		return fmt.Errorf("continuous planning: sink %q: %w", sink.Spec().Name, err)
	}
	if needs && (source.Stream == nil || source.Stream.Replay != ReplayRepeatable) {
		return fmt.Errorf("continuous planning: sink %q needs a source whose replay repeats the same records, and source %q does not promise that", sink.Spec().Name, source.Name)
	}
	return nil
}

func sameStreamCapability(a, b WritePolicyCapability) bool {
	a.AcceptsOps = slices.Clone(a.AcceptsOps)
	b.AcceptsOps = slices.Clone(b.AcceptsOps)
	slices.Sort(a.AcceptsOps)
	slices.Sort(b.AcceptsOps)
	a.AcceptsOps = slices.Compact(a.AcceptsOps)
	b.AcceptsOps = slices.Compact(b.AcceptsOps)
	return reflect.DeepEqual(a, b)
}

// resolveContinuousIngestionPlan mirrors bounded resolution: negotiate both
// connector contracts, then bind resource keys using the configured source.
func resolveContinuousIngestionPlan(ctx context.Context, source Source, sink Sink, spec RunSpec) (IngestionPlan, error) {
	policies, ordering, err := PlanContinuousRun(source, sink, spec)
	if err != nil {
		return IngestionPlan{}, err
	}
	for resource, policy := range policies {
		if policy.Capability.RequiresPK {
			keys, err := PrimaryKeyForResource(ctx, source, resource)
			if err != nil {
				return IngestionPlan{}, err
			}
			if len(keys) == 0 {
				return IngestionPlan{}, fmt.Errorf("continuous planning: resource %q requires a primary key", resource)
			}
			submitted, ok := spec.WritePolicies[resource]
			if !ok {
				submitted = spec.WritePolicies[""]
			}
			if len(submitted.Keys) > 0 && !slices.Equal(submitted.Keys, keys) {
				return IngestionPlan{}, fmt.Errorf("continuous planning: primary key changed for %q", resource)
			}
			policy.Keys = slices.Clone(keys)
		}
		policies[resource] = policy
	}
	return IngestionPlan{WritePolicies: policies, Ordering: ordering}, nil
}

// SupportsContinuousWrites reports whether any finite write policy can serve
// continuous input. Source operations, ordering, and keys are checked per edge.
func SupportsContinuousWrites(sink SinkSpec) bool {
	for _, p := range sink.Capabilities.WritePolicies {
		if continuousWriteCapability(p) {
			return true
		}
	}
	return false
}

func continuousWriteCapability(p WritePolicyCapability) bool {
	switch p.Mode {
	case WriteAppend, WriteMerge, WriteUpsert, WriteDelete:
	default:
		return false
	}
	if p.Durability != DurabilityAfterApply && p.Durability != DurabilityAfterCommit {
		return false
	}
	for _, op := range p.AcceptsOps {
		if op != OpInsert && op != OpUpdate && op != OpDelete {
			return false
		}
	}
	return true
}
