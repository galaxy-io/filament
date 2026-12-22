package mysql

import "testing"

func TestTimeOutsideDayFlagsNull(t *testing.T) {
	for _, text := range []string{"-01:30:00", "24:00:00", "838:59:59"} {
		var w stubRowWriter
		if err := parseTime(&w, []byte(text)); err != nil || !w.nullCalled || w.rule != "time.range" {
			t.Fatalf("duration %q: writer=%+v err=%v", text, w, err)
		}
	}
	var w stubRowWriter
	if err := parseTime(&w, []byte("not a time")); err == nil || w.nullCalled {
		t.Fatalf("malformed time: writer=%+v err=%v", w, err)
	}
}

// A TIME outside the day is a duration the row model has no type for, so it
// is told apart from text that is not a TIME at all.
func TestIsDuration(t *testing.T) {
	for text, want := range map[string]bool{
		"-01:30:00": true, "30:00:00": true, "838:59:59": true, "-838:59:59.000001": true, "24:00:00": true,
		"": false, "noon": false, "1:00:00": false, "10:60:00": false, "10:00": false, "10:00:00.": false,
		"10:00:00.1234567": false, "--01:00:00": false,
	} {
		if got := isDuration([]byte(text)); got != want {
			t.Errorf("%q: got %v, want %v", text, got, want)
		}
	}
}
