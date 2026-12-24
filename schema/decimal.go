package schema

import (
	"fmt"
	"strings"

	"github.com/galaxy-io/filament/rowmodel"
)

// DecimalSize recovers the declaration of decimals carried as text.
func DecimalSize(f rowmodel.Field) (int, int) {
	if f.Precision > 0 {
		return f.Precision, f.Scale
	}
	native := f.Native
	if strings.HasPrefix(native, "decimal(") {
		native = strings.TrimSuffix(native, " unsigned")
	}
	for _, typ := range []string{"decimal", "numeric"} {
		var p, s int
		if _, err := fmt.Sscanf(native, typ+"(%d,%d)", &p, &s); err == nil && fmt.Sprintf("%s(%d,%d)", typ, p, s) == native {
			return p, s
		}
	}
	return 0, 0
}
