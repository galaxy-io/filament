package events

import (
	"cmp"
	"fmt"
	"slices"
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

// MergeRowQuarantine adds the current attempt to the run's committed totals.
// The returned slice owns its storage and is sorted for stable event payloads.
func MergeRowQuarantine(committed, current []RowQuarantineSummary) []RowQuarantineSummary {
	if len(committed) == 0 && len(current) == 0 {
		return nil
	}
	type key struct{ resource, reason string }
	counts := make(map[key]int64, len(committed)+len(current))
	for _, summaries := range [][]RowQuarantineSummary{committed, current} {
		for _, summary := range summaries {
			counts[key{summary.Resource, summary.Reason}] += summary.Records
		}
	}
	out := make([]RowQuarantineSummary, 0, len(counts))
	for k, count := range counts {
		out = append(out, RowQuarantineSummary{Resource: k.resource, Reason: k.reason, Records: count})
	}
	slices.SortFunc(out, func(a, b RowQuarantineSummary) int {
		return cmp.Or(cmp.Compare(a.Resource, b.Resource), cmp.Compare(a.Reason, b.Reason))
	})
	return out
}

// RowQuarantineDelta reports rows that were durably quarantined since the
// last reported boundary. Removing entries from the table adds no records.
func RowQuarantineDelta(prior, current []RowQuarantineSummary) []RowQuarantineSummary {
	type key struct{ resource, reason string }
	counts := make(map[key]int64, len(prior))
	for _, summary := range prior {
		counts[key{summary.Resource, summary.Reason}] += summary.Records
	}
	var out []RowQuarantineSummary
	for _, summary := range current {
		summary.Records -= counts[key{summary.Resource, summary.Reason}]
		if summary.Records > 0 {
			out = append(out, summary)
		}
	}
	return out
}
