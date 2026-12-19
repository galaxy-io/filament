package events

import (
	"fmt"
	"strings"

	"github.com/galaxy-io/filament"
)

// QuarantineWarning summarizes durable row quarantine for run history. A
// resource filter limits the warning to that resource.
func QuarantineWarning(summaries []RowQuarantineSummary, resource string) string {
	var reasons []string
	var total int64
	for _, summary := range summaries {
		if resource == "" || summary.Resource == resource {
			total += summary.Records
			reasons = append(reasons, fmt.Sprintf("%s: %d", summary.Reason, summary.Records))
		}
	}
	if total == 0 {
		return ""
	}
	if resource != "" {
		return fmt.Sprintf("%d rows quarantined in %s (%s)", total, filament.QuarantineTable, strings.Join(reasons, ", "))
	}
	return fmt.Sprintf("%d rows quarantined in %s", total, filament.QuarantineTable)
}
