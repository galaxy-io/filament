package timestamps

import "testing"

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

func TestEpochPrecisionAndRange(t *testing.T) {
	for _, tc := range []struct {
		s, unit string
		want    int64
	}{
		{"9007199254740993", "microseconds", 9007199254740993},
		{"-1.25", "seconds", -1250000},
		{"9.466848e11", "", 946684800000000},
		{"946684800000", "seconds", 946684800000000000},
	} {
		got, err := ParseValue(tc.s, tc.unit)
		if err != nil || got.UnixMicro() != tc.want {
			t.Errorf("%s %s: %v, %v", tc.s, tc.unit, got, err)
		}
	}
	for _, s := range []string{"NaN", "-Inf", "1e100", "9223372036854775808", "-9223372036854775809", "123456789012345"} {
		if _, err := ParseValue(s, "seconds"); err == nil {
			t.Errorf("accepted %s seconds", s)
		}
	}
}
