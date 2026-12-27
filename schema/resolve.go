package schema

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/galaxy-io/filament/rowmodel"
)

// WideningTarget applies validated additions and widenings under the same protection.
type WideningTarget interface {
	Target
	ApplyChanges(context.Context, []Change) error
}

// ResolveNamed previews a complete physical diff without executing DDL. Only
// connector-compiled canonical types may be used for execution.
func ResolveNamed(actual, desired rowmodel.Schema, policy Policy) (Diff, error) {
	d, err := CompareNamed(actual, desired)
	if err != nil {
		return d, err
	}
	if err := policy.Validate(); err != nil {
		return d, err
	}
	remaining := Diff{}
	for _, c := range d.Changes {
		if allowedChange(actual, desired, policy, c) {
			continue
		}
		remaining.Changes = append(remaining.Changes, c)
	}
	return d, policy.Check(desired.Resource, remaining)
}

func allowedChange(actual, desired rowmodel.Schema, policy Policy, c Change) bool {
	if policy == SafeWiden && c.Kind == ChangeType && !slices.Contains(actual.PrimaryKey, c.Field) && !slices.Contains(desired.PrimaryKey, c.Field) {
		return Wider(*c.Before, *c.After)
	}
	return policy.Check(desired.Resource, Diff{Changes: []Change{c}}) == nil
}

// VarcharLength recognizes bounded varchar declarations from both SQL sources.
func VarcharLength(native string) int {
	s := strings.ToLower(native)
	for _, prefix := range []string{"varchar(", "character varying("} {
		if strings.HasPrefix(s, prefix) && strings.HasSuffix(s, ")") {
			n, err := strconv.Atoi(s[len(prefix) : len(s)-1])
			if err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

// Wider recognizes strict containment for signed integers, bounded varchar
// and bounded decimals. Physical models have already rejected unsupported types.
func Wider(a, b rowmodel.Field) bool {
	switch a.Logical {
	case rowmodel.LogicalInt16:
		return b.Logical == rowmodel.LogicalInt32 || b.Logical == rowmodel.LogicalInt64
	case rowmodel.LogicalInt32:
		return b.Logical == rowmodel.LogicalInt64
	case rowmodel.LogicalString:
		if b.Logical != a.Logical {
			return false
		}
		x, y := VarcharLength(a.Native), VarcharLength(b.Native)
		if a.Length > 0 {
			x = a.Length
		}
		if b.Length > 0 {
			y = b.Length
		}
		return x > 0 && y > x
	case rowmodel.LogicalDecimal:
		if b.Logical != a.Logical {
			return false
		}
		// More digits cannot compensate for losing the negative range.
		if strings.HasSuffix(b.Native, " unsigned") && !strings.HasSuffix(a.Native, " unsigned") {
			return false
		}
		p, s := DecimalSize(a)
		q, t := DecimalSize(b)
		return p > 0 && q > p && s >= 0 && s <= p && t >= s && q-t >= p-s
	}
	return false
}
