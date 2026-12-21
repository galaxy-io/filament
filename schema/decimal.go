package schema

import (
	"fmt"

	"github.com/galaxy-io/filament/rowmodel"
)

// DecimalSize recovers the declaration of decimals carried as text.
func DecimalSize(f rowmodel.Field) (int, int) {
	if f.Precision > 0 {
		return f.Precision, f.Scale
	}
	for _, typ := range []string{"decimal", "numeric"} {
		var p, s int
		if _, err := fmt.Sscanf(f.Native, typ+"(%d,%d)", &p, &s); err == nil && fmt.Sprintf("%s(%d,%d)", typ, p, s) == f.Native {
			return p, s
		}
	}
	return 0, 0
}
