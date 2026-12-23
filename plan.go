package filament

import (
	"context"
	"fmt"
	"maps"
)

// ResolveIngestionPlan validates each of the run's ingestion types against
// both connector specs — the source's narrowed by its connection config — and
// binds one write policy per resource from that resource's own type,
// discovering primary keys where the policy requires them. Continuous execution
// negotiates native stream guarantees and epoch policies through the same entry point.
func ResolveIngestionPlan(ctx context.Context, src Source, snk Sink, spec RunSpec) (IngestionPlan, error) {
	if spec.Options.Execution.Normalize() == ExecutionContinuous || spec.Options.DrainToHead {
		return resolveContinuousIngestionPlan(ctx, src, snk, spec)
	}
	replication := ReplicationFor(src.Spec(), NewConfig(spec.Source.Config))
	validated := map[IngestionType]bool{}
	validate := func(t IngestionType) error {
		if validated[t] {
			return nil
		}
		validated[t] = true
		if err := ValidateReplication(replication, t); err != nil {
			return err
		}
		if err := ValidateSourceIngestion(src.Spec(), t); err != nil {
			return err
		}
		return ValidateSinkIngestion(snk.Spec(), t)
	}

	policies := map[string]WritePolicy{}
	types := maps.Clone(spec.IngestionTypes)
	if types == nil {
		types = map[string]IngestionType{}
	}
	if len(spec.Resources) == 0 {
		t := TypeFor(spec.IngestionTypes, "")
		if err := validate(t); err != nil {
			return IngestionPlan{}, err
		}
		policy := WritePolicyForIngestion(t)
		sinkCapability, err := sinkCapabilityForIngestion(snk.Spec(), t)
		if err != nil {
			return IngestionPlan{}, err
		}
		bindSinkDurability(&policy, sinkCapability)
		policies[""] = policy
	}
	for _, resource := range spec.Resources {
		t := TypeFor(spec.IngestionTypes, resource)
		var keys []string
		if t.WriteCapability().RequiresPK {
			var err error
			keys, err = PrimaryKeyForResource(ctx, src, resource)
			if err != nil {
				return IngestionPlan{}, err
			}
			t = IngestionForKeys(t, keys)
			if t.WriteCapability().RequiresPK && len(keys) == 0 {
				return IngestionPlan{}, fmt.Errorf("%s requested for resource %q but no primary key was discovered", t, resource)
			}
		}
		if err := validate(t); err != nil {
			return IngestionPlan{}, err
		}
		types[resource] = t
		policy := WritePolicyForIngestion(t)
		sinkCapability, err := sinkCapabilityForIngestion(snk.Spec(), t)
		if err != nil {
			return IngestionPlan{}, err
		}
		bindSinkDurability(&policy, sinkCapability)
		policy.Resource = resource
		policy.DestinationResource = spec.WritePolicies[resource].DestinationResource
		policy.Keys = keys

		version, err := ResolveWriteVersionPolicy(
			ctx, src, resource, spec.CursorConfigs[resource], SourcePolicyForIngestion(t).Mode, policy.Capability.Mode,
		)
		if err != nil {
			return IngestionPlan{}, err
		}
		policy.Version = version
		policies[resource] = policy
	}

	return IngestionPlan{
		WritePolicies:  policies,
		IngestionTypes: types,
		RequiresCDC:    IsCDC(spec.IngestionTypes),
	}, nil
}

func bindSinkDurability(policy *WritePolicy, capability WritePolicyCapability) {
	policy.Capability.Atomicity = capability.Atomicity
	policy.Capability.Durability = capability.Durability
	if policy.Checkpoint != CheckpointNone && capability.Durability == DurabilityAfterCommit {
		policy.Checkpoint = CheckpointAfterCommit
	}
}

// ValidateSourceIngestion reports whether the source spec can serve the
// read-side policy the ingestion type implies.
func ValidateSourceIngestion(spec ConnectorSpec, t IngestionType) error {
	t = t.OrDefault()
	policy := SourcePolicyForIngestion(t)
	for _, candidate := range spec.SourcePolicies {
		if candidate.Mode == policy.Mode && acceptsOperations(candidate.EmitsOps, policy.EmitsOps) && (!policy.Ordered || candidate.Ordered) {
			return nil
		}
	}
	return fmt.Errorf("source %q does not support ingestion type %q", spec.Name, t)
}

// ValidateReplication enforces the one rule tying edges to connections: CDC
// runs happen on CDC connections, everything else on standard ones.
func ValidateReplication(replication ReplicationMode, t IngestionType) error {
	isCDC := IsCDCIngestion(t)
	switch {
	case isCDC && replication != ReplicationCDC:
		return fmt.Errorf("CDC requires a connection created with CDC replication")
	case !isCDC && replication == ReplicationCDC:
		return fmt.Errorf("a CDC connection replicates from the change stream and requires append or merge write mode")
	}
	return nil
}

// ValidateSinkIngestion reports whether the sink spec declares a write policy
// that can serve the ingestion type. Undeclared policies are rejected.
func ValidateSinkIngestion(spec SinkSpec, t IngestionType) error {
	_, err := sinkCapabilityForIngestion(spec, t)
	return err
}

func sinkCapabilityForIngestion(spec SinkSpec, t IngestionType) (WritePolicyCapability, error) {
	policy := WritePolicyForIngestion(t)
	for _, candidate := range spec.Capabilities.WritePolicies {
		if candidate.Mode == policy.Capability.Mode && (!policy.Capability.RequiresPK || candidate.RequiresPK) &&
			(!policy.Capability.RequiresOrder || candidate.RequiresOrder) && acceptsOperations(candidate.AcceptsOps, policy.Capability.AcceptsOps) {
			if candidate.Durability != DurabilityAfterApply && candidate.Durability != DurabilityAfterCommit {
				return WritePolicyCapability{}, fmt.Errorf("sink %q write policy %q must declare durability as %q or %q", spec.Name, candidate.Mode, DurabilityAfterApply, DurabilityAfterCommit)
			}
			return candidate, nil
		}
	}
	return WritePolicyCapability{}, fmt.Errorf("sink %q does not support write policy %q", spec.Name, policy.Capability.Mode)
}

// PrimaryKeyForResource resolves a resource's primary key from the source's
// schema or discovery catalog; nil when neither reports one.
func PrimaryKeyForResource(ctx context.Context, src Source, resource string) ([]string, error) {
	if schemas, ok := src.(SchemaProvider); ok {
		schema, err := schemas.Schema(ctx, resource)
		if err != nil {
			return nil, fmt.Errorf("schema for %q: %w", resource, err)
		}
		return schema.PrimaryKey, nil
	}
	if discoverable, ok := src.(Discoverable); ok {
		result, err := discoverable.Discover(ctx, DiscoverOpts{})
		if err != nil {
			return nil, fmt.Errorf("discover resources: %w", err)
		}
		for _, candidate := range result.Resources {
			if candidate.Name == resource {
				return candidate.PrimaryKey, nil
			}
		}
	}
	return nil, nil
}

func acceptsOperations(have, want []Operation) bool {
	if len(want) == 0 {
		return true
	}
	if len(have) == 0 {
		return false
	}
	set := make(map[Operation]bool, len(have))
	for _, op := range have {
		set[op] = true
	}
	for _, op := range want {
		if !set[op] {
			return false
		}
	}
	return true
}

// IngestionForKeys resolves bounded upsert to append when a resource has no key.
// CDC and delete policies retain their key requirements.
func IngestionForKeys(t IngestionType, keys []string) IngestionType {
	if len(keys) == 0 {
		switch t.OrDefault() {
		case IngestionFullUpsert:
			return IngestionFullAppend
		case IngestionIncrementalUpsert:
			return IngestionIncrementalAppend
		}
	}
	return t.OrDefault()
}
