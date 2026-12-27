package pipeline

import (
	"fmt"
	"slices"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
	schemadrift "github.com/galaxy-io/filament/schema"
)

// Only the destination changes. Keeping the original Arrow input type is
// essential for decimal rescaling and for detecting lossy alterations.
func overrideColumns(input rowmodel.Schema, live conform.Destination, review schemadrift.Review) (conform.Destination, error) {
	live.Fields = slices.Clone(live.Fields)
	for name, decl := range review.ColumnTypes {
		i := slices.IndexFunc(live.Fields, func(f rowmodel.Field) bool { return f.Name == name })
		if i < 0 || slices.Contains(input.PrimaryKey, name) || slices.Contains(live.PrimaryKey, name) || slices.Contains(review.KeepLimits, name) {
			return live, fmt.Errorf("cannot edit destination column %q", name)
		}
		old := live.Fields[i]
		if !slices.ContainsFunc(input.Fields, func(f rowmodel.Field) bool { return f.Name == name && f.Logical == old.Logical }) {
			return live, fmt.Errorf("missing or incompatible input for %q", name)
		}
		next := old
		switch old.Logical {
		case rowmodel.LogicalString:
			n := schemadrift.VarcharLength(decl)
			if n <= 0 || n > 10485760 || fmt.Sprintf("varchar(%d)", n) != decl || old.Length <= 0 || n < old.Length {
				return live, fmt.Errorf("expected a bounded varchar at least as wide as %q", name)
			}
			next.Length = n
		case rowmodel.LogicalDecimal:
			var p, s int
			if _, err := fmt.Sscanf(decl, "decimal(%d,%d)", &p, &s); err != nil || fmt.Sprintf("decimal(%d,%d)", p, s) != decl || p < 1 || p > 1000 || s < 0 || s > p {
				return live, fmt.Errorf("invalid decimal size for %q", name)
			}
			next.Precision, next.Scale = p, s
			if (p != old.Precision || s != old.Scale) && !schemadrift.Wider(old, next) {
				return live, fmt.Errorf("decimal size would narrow %q", name)
			}
		default:
			return live, fmt.Errorf("unsupported column type for %q", name)
		}
		next.Native = ""
		live.Fields[i] = next
	}
	return live, nil
}
