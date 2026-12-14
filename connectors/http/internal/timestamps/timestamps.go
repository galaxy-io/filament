// Package timestamps parses the ISO 8601 spellings APIs commonly emit for
// timestamp values, and normalizes them to RFC3339 for storage.
//
// Jira Cloud, for example, emits created and updated as
// 2026-11-15T01:09:44.630+0000, a colon-less numeric offset that strict
// RFC3339 parsing rejects. Timestamp columns and incremental cursors share
// these layouts, so the two paths cannot drift apart again.
package timestamps

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Layouts are the timestamp spellings tried in order. RFC3339Nano first so
// the common case parses without trying the rest.
var Layouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.999999999-0700",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02",
}

// Parse reads s as an instant, trying each layout in order.
func Parse(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, layout := range Layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("%q is not a timestamp", s)
}

// Normalize parses s and renders it as RFC3339Nano, the canonical form
// stored in checkpoints and compared by the time comparator.
func Normalize(s string) (string, error) {
	t, err := Parse(s)
	if err != nil {
		return "", err
	}
	return t.UTC().Format(time.RFC3339Nano), nil
}

// epochMillisAbove separates the two epoch units numbers arrive in. Unix
// seconds stay below it until the year 33658; milliseconds pass it from
// September 2001.
const epochMillisAbove = 1e12

// EpochMicros reads a Unix epoch number, in seconds or milliseconds, integer
// or fractional, as microseconds since the epoch. Values above 1e12 are
// milliseconds. timestamptz columns and time cursors both read JSON numbers
// with this rule.
func EpochMicros(f float64) int64 {
	if f > epochMillisAbove {
		return int64(math.Round(f * 1000))
	}
	return int64(math.Round(f * 1_000_000))
}

// NormalizeEpoch renders a Unix epoch number, read with EpochMicros, as the
// RFC3339Nano form Normalize produces.
func NormalizeEpoch(f float64) string {
	return time.UnixMicro(EpochMicros(f)).UTC().Format(time.RFC3339Nano)
}

// ResolveInitial resolves an absolute timestamp or a runtime-relative duration
// from now. Relative values use a leading '-' and support h or d suffixes,
// for example '-365d'. A relative value that overflows int64 nanoseconds or
// would land before year 1 is rejected. It returns an RFC3339Nano timestamp
// in UTC.
func ResolveInitial(value string, now time.Time) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if strings.HasPrefix(value, "-") {
		raw := strings.TrimPrefix(value, "-")
		var duration time.Duration
		switch {
		case strings.HasSuffix(raw, "d"):
			days, err := strconv.ParseFloat(strings.TrimSuffix(raw, "d"), 64)
			if err != nil || math.IsNaN(days) || math.IsInf(days, 0) || days < 0 {
				return "", fmt.Errorf("invalid relative initial %q", value)
			}
			if days*24*float64(time.Hour) > float64(math.MaxInt64) {
				return "", fmt.Errorf("relative initial out of range %q", value)
			}
			duration = time.Duration(days * 24 * float64(time.Hour))
		case strings.HasSuffix(raw, "h"):
			hours, err := strconv.ParseFloat(strings.TrimSuffix(raw, "h"), 64)
			if err != nil || math.IsNaN(hours) || math.IsInf(hours, 0) || hours < 0 {
				return "", fmt.Errorf("invalid relative initial %q", value)
			}
			if hours*float64(time.Hour) > float64(math.MaxInt64) {
				return "", fmt.Errorf("relative initial out of range %q", value)
			}
			duration = time.Duration(hours * float64(time.Hour))
		default:
			parsed, err := time.ParseDuration(raw)
			if err != nil || parsed < 0 {
				return "", fmt.Errorf("invalid relative initial %q", value)
			}
			duration = parsed
		}
		resolved := now.UTC().Add(-duration)
		if resolved.Before(time.Time{}) {
			return "", fmt.Errorf("relative initial out of range %q", value)
		}
		return resolved.Truncate(time.Second).Format(time.RFC3339Nano), nil
	}
	parsed, err := Parse(value)
	if err != nil {
		return "", err
	}
	return parsed.UTC().Format(time.RFC3339Nano), nil
}
