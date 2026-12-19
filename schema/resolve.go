package schema

import (
	"strconv"
	"strings"
)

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
