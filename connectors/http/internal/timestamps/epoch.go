package timestamps

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// ValidUnit reports whether unit names a supported Unix epoch unit.
func ValidUnit(unit string) bool {
	return unit == "seconds" || unit == "milliseconds" || unit == "microseconds"
}

// ParseValue accepts ISO timestamps and Unix epochs. With no declared unit,
// reserve ten digits for seconds and thirteen for milliseconds. Explicit
// units disambiguate small offsets from 1970.
func ParseValue(s, unit string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if !json.Valid([]byte(s)) {
		return Parse(s)
	}
	us, err := epoch(s, unit)
	if err != nil {
		return time.Time{}, err
	}
	return time.UnixMicro(us).UTC(), nil
}

func epoch(s, unit string) (int64, error) {
	n, intErr := strconv.ParseInt(s, 10, 64)
	f := float64(n)
	if intErr != nil {
		if !strings.ContainsAny(s, ".eE") {
			return 0, intErr
		}
		var err error
		f, err = strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, fmt.Errorf("%q is not an epoch", s)
		}
	}
	if unit == "" {
		switch {
		case math.Abs(f) < 1e10:
			unit = "seconds"
		case math.Abs(f) < 1e13:
			unit = "milliseconds"
		default:
			unit = "microseconds"
		}
	}
	var factor int64
	switch unit {
	case "seconds":
		factor = 1_000_000
	case "milliseconds":
		factor = 1000
	case "microseconds":
		factor = 1
	default:
		return 0, fmt.Errorf("invalid epoch unit %q", unit)
	}
	// Preserve integer microseconds beyond the exact range of float64.
	if intErr == nil {
		if n >= math.MinInt64/factor && n <= math.MaxInt64/factor {
			return n * factor, nil
		}
	} else if us := math.Round(f * float64(factor)); us >= math.MinInt64 && us < 1<<63 {
		return int64(us), nil
	}
	return 0, fmt.Errorf("epoch %q is outside the microsecond range", s)
}

// NormalizeCursor accepts existing ISO checkpoints even when the API
// returns numeric epochs. Never guess the unit of a durable watermark.
func NormalizeCursor(s, unit string) (string, error) {
	if unit == "" {
		return Normalize(s)
	}
	t, err := ParseValue(s, unit)
	if err != nil {
		return "", err
	}
	if t.Year() < 0 || t.Year() > 9999 {
		return "", fmt.Errorf("epoch %q is outside the RFC3339 range", s)
	}
	return t.Format(time.RFC3339Nano), nil
}
