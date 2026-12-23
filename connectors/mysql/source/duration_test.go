package mysql

import (
	"testing"
	"time"
)

func TestMySQLDuration(t *testing.T) {
	for text, want := range map[string]time.Duration{
		"-01:30:00": -90 * time.Minute, "24:00:00": 24 * time.Hour, "100:00:00.1": 100*time.Hour + 100*time.Millisecond,
		"-00:00:00.000001": -time.Microsecond, "838:59:59": 839*time.Hour - time.Second, "-838:59:59": -839*time.Hour + time.Second,
	} {
		var w stubRowWriter
		if err := parseTime(&w, []byte(text)); err != nil || w.nullCalled || w.timeVal != want.Microseconds() {
			t.Errorf("%q: writer=%+v err=%v", text, w, err)
		}
	}
	for _, text := range []string{"", "noon", "10:60:00", "10:00", "10:00:00.", "10:00:00.1234567", "--01:00:00", "839:00:00", "-838:59:59.000001"} {
		var w stubRowWriter
		if err := parseTime(&w, []byte(text)); err == nil || w.nullCalled {
			t.Errorf("accepted %q", text)
		}
	}
}
