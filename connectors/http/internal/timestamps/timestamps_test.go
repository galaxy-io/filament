package timestamps

import (
	"testing"
	"time"
)

// ResolveInitial turns the manifest's initial into a window start: an
// absolute timestamp, or a runtime-relative duration counted back from now.
func TestResolveInitial(t *testing.T) {
	now := time.Date(2026, 12, 12, 16, 30, 45, 0, time.UTC)
	for _, tc := range []struct {
		name, value string
		want        string
	}{
		{"empty", "", ""},
		{"absolute", "2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z"},
		{"absolute with offset", "2026-01-01T05:30:00+05:30", "2026-01-01T00:00:00Z"},
		// A connection created pointing at a future date keeps that start.
		{"future initial", "2099-06-15T12:00:00Z", "2099-06-15T12:00:00Z"},
		{"days", "-90d", "2026-09-13T16:30:45Z"},
		{"year of days", "-365d", "2025-12-12T16:30:45Z"},
		{"full day", "-24h", "2026-12-11T16:30:45Z"},
		{"hours", "-36h", "2026-12-11T04:30:45Z"},
		{"go duration", "-90m", "2026-12-12T15:00:45Z"},
		{"single hour", "-1h", "2026-12-12T15:30:45Z"},
		{"fractional hours", "-1.5h", "2026-12-12T15:00:45Z"},
		{"two days", "-2d", "2026-12-10T16:30:45Z"},
		{"zero days", "-0d", "2026-12-12T16:30:45Z"},
		{"minutes", "-1m", "2026-12-12T16:29:45Z"},
		{"hours and minutes", "-1h30m", "2026-12-12T15:00:45Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveInitial(tc.value, now)
			if err != nil {
				t.Fatalf("ResolveInitial(%q) = %v, want no error", tc.value, err)
			}
			if got != tc.want {
				t.Fatalf("ResolveInitial(%q) = %q, want %q", tc.value, got, tc.want)
			}
		})
	}
}

// Relative days are fixed 24-hour units, so the bound crosses Feb 29 without
// drifting: one day back from a leap-day boundary lands on the leap day.
func TestResolveInitialLeapDayArithmetic(t *testing.T) {
	for _, tc := range []struct {
		now, value string
		want       string
	}{
		{"2028-03-01T00:00:00Z", "-1d", "2028-02-29T00:00:00Z"},
		{"2028-03-01T00:00:00Z", "-60d", "2028-01-01T00:00:00Z"},
		{"2029-03-01T00:00:00Z", "-1d", "2029-02-28T00:00:00Z"},
	} {
		now, err := time.Parse(time.RFC3339, tc.now)
		if err != nil {
			t.Fatal(err)
		}
		got, err := ResolveInitial(tc.value, now)
		if err != nil {
			t.Fatalf("ResolveInitial(%q) = %v, want no error", tc.value, err)
		}
		if got != tc.want {
			t.Fatalf("ResolveInitial(%q at %s) = %q, want %q", tc.value, tc.now, got, tc.want)
		}
	}
}

// The resolved bound is UTC no matter which location now arrives in.
func TestResolveInitialReturnsUTC(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	now := time.Date(2026, 12, 12, 22, 0, 0, 0, ist)
	got, err := ResolveInitial("-1d", now)
	if err != nil {
		t.Fatal(err)
	}
	if want := "2026-12-11T16:30:00Z"; got != want {
		t.Fatalf("ResolveInitial(-1d at %s) = %q, want %q", now, got, want)
	}
}

// A malformed initial is a manifest error at plan time, not a silent epoch.
// The relative forms parse one number: trailing text after it (-1h30m0h), a
// combined d+h spelling (-1d12h, which has no unambiguous parse), a bare
// sign, a second sign left by a doubled prefix (- --1m), and non-finite
// numbers are all rejected.
func TestResolveInitialRejectsInvalidValues(t *testing.T) {
	for _, value := range []string{
		"90d", "--90d", "not-a-duration", "-abc", "2026-13-45T00:00:00Z",
		"-1h30m0h", "-1d12h", "-", "--1m", "-NaNd", "-Infd",
		// Scaled past int64 nanoseconds, so the conversion would wrap.
		"-1e10d", "-1e10h", "-9999999999999d", "-1e308d",
		// One nanosecond over the largest time.Duration: ParseDuration
		// rejects the overflow itself.
		"-2562047h47m16.854775808s",
	} {
		if _, err := ResolveInitial(value, time.Unix(0, 0)); err == nil {
			t.Errorf("ResolveInitial(%q) = no error, want an error", value)
		}
	}
}

// A relative bound that would land before year 1 is out of range instead of
// a time.Time nothing downstream can represent.
func TestResolveInitialRejectsBeforeYearOne(t *testing.T) {
	yearOne := time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := ResolveInitial("-100d", yearOne); err == nil {
		t.Errorf("ResolveInitial(-100d at year 1) = no error, want an error")
	}
	// The same value from a normal now is unaffected.
	if _, err := ResolveInitial("-100d", time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Errorf("ResolveInitial(-100d) = %v, want no error", err)
	}
}

func TestParseAcceptsCommonSpellings(t *testing.T) {
	cases := []string{
		"2026-11-15T01:09:44.630Z",
		"2026-11-15T01:09:44.630+00:00",
		"2026-11-15T01:09:44.630+0000",
		"2026-11-13T01:09:44.630+0500",
		"2026-11-15T01:09:44+00:00",
		"2026-11-15 01:09:44.630+00:00",
		"2026-11-15",
	}
	for _, c := range cases {
		if _, err := Parse(c); err != nil {
			t.Errorf("Parse(%q) = %v, want no error", c, err)
		}
	}
	if _, err := Parse("not a timestamp"); err == nil {
		t.Errorf("Parse(%q) = no error, want an error", "not a timestamp")
	}
}

func TestNormalizeRendersRFC3339(t *testing.T) {
	got, err := Normalize("2026-11-15T01:09:44.630+0000")
	if err != nil {
		t.Fatalf("Normalize = %v, want no error", err)
	}
	if want := "2026-11-15T01:09:44.63Z"; got != want {
		t.Errorf("Normalize = %q, want %q", got, want)
	}
	// A value already in RFC3339 is unchanged.
	got, err = Normalize("2024-11-07T12:00:00Z")
	if err != nil {
		t.Fatalf("Normalize = %v, want no error", err)
	}
	if want := "2024-11-07T12:00:00Z"; got != want {
		t.Errorf("Normalize = %q, want %q", got, want)
	}
}

func TestEpochMicrosUnits(t *testing.T) {
	for _, tc := range []struct {
		in   float64
		want string
	}{
		{1795822894, "2026-11-27T23:41:34Z"},
		{1795822894.25, "2026-11-27T23:41:34.25Z"},
		{1795822894123, "2026-11-27T23:41:34.123Z"},
		{1e12, "33658-09-27T01:46:40Z"},
		{0, "1970-01-01T00:00:00Z"},
	} {
		if got := NormalizeEpoch(tc.in); got != tc.want {
			t.Errorf("NormalizeEpoch(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
