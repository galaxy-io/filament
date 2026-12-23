// Package cron parses standard 5-field cron expressions and computes the next
// fire time, with no external dependencies. Fields are: minute (0–59), hour
// (0–23), day-of-month (1–31), month (1–12), day-of-week (0–6, Sunday=0; 7 also
// accepted for Sunday). Each field supports '*', lists (a,b), ranges (a-b), and
// steps (*/n or a-b/n). It deliberately omits names (JAN, MON), '?', 'L', 'W',
// and '#' — the scheduler only needs the common numeric grammar.
package cron

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Schedule is a parsed cron expression as per-field bit sets.
type Schedule struct {
	minute uint64 // bits 0..59
	hour   uint64 // bits 0..23
	dom    uint64 // bits 1..31
	month  uint64 // bits 1..12
	dow    uint64 // bits 0..6 (Sunday=0)

	domRestricted bool // day-of-month field does not start with "*"
	dowRestricted bool // day-of-week field does not start with "*"

	// wild is set when the minute or hour field starts with '*'. Such a
	// schedule follows real time across clock changes. See Next.
	wild bool
}

// maxSearch bounds Next's minute-by-minute scan at ~5 years — enough to reach the
// rarest valid schedule (e.g. Feb 29) while still terminating on an impossible one.
const maxSearch = 5 * 366 * 24 * 60

// Parse compiles a 5-field cron expression.
func Parse(expr string) (Schedule, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return Schedule{}, fmt.Errorf("cron: expected 5 fields, got %d in %q", len(fields), expr)
	}

	var s Schedule
	var err error
	if s.minute, err = parseField(fields[0], 0, 59); err != nil {
		return Schedule{}, fmt.Errorf("cron: minute: %w", err)
	}
	if s.hour, err = parseField(fields[1], 0, 23); err != nil {
		return Schedule{}, fmt.Errorf("cron: hour: %w", err)
	}
	if s.dom, err = parseField(fields[2], 1, 31); err != nil {
		return Schedule{}, fmt.Errorf("cron: day-of-month: %w", err)
	}
	if s.month, err = parseField(fields[3], 1, 12); err != nil {
		return Schedule{}, fmt.Errorf("cron: month: %w", err)
	}
	if s.dow, err = parseField(fields[4], 0, 7); err != nil {
		return Schedule{}, fmt.Errorf("cron: day-of-week: %w", err)
	}
	// Fold Sunday-as-7 into Sunday-as-0.
	if s.dow&(1<<7) != 0 {
		s.dow = (s.dow &^ (1 << 7)) | 1
	}

	// A day field that starts with '*' is unrestricted even with a step, so
	// only the other day field's restriction applies (crontab(5)).
	s.domRestricted = !strings.HasPrefix(fields[2], "*")
	s.dowRestricted = !strings.HasPrefix(fields[4], "*")
	s.wild = strings.HasPrefix(fields[0], "*") || strings.HasPrefix(fields[1], "*")
	return s, nil
}

// Next returns the first fire time strictly after t, and whether one was found
// within the search bound. The result is in t's location.
//
// Clock changes in t's location, such as daylight saving, follow the classic
// cron rule from crontab(5). A schedule whose minute or hour field starts with
// '*', such as "*/15 1 * * *" or "30 * * * *", follows real time. It fires at
// every minute whose local time matches, so it fires again in a repeated hour
// and not at all in a skipped one. Every other schedule, such as "30 1 * * *",
// "0,30 1 * * *" or "0 1-3 * * *", is a fixed local time and fires once for
// each local time it matches:
//
//   - A local time that happens twice fires only the first time.
//   - A local time skipped by a forward change fires at the first instant after
//     the gap, which is 03:00 when the clock jumps from 02:00 to 03:00.
func (s Schedule) Next(t time.Time) (time.Time, bool) {
	t = t.Truncate(time.Minute).Add(time.Minute)
	p := periodOf(t)
	for range maxSearch {
		if !p.end.IsZero() && !t.Before(p.end) {
			p = periodOf(t)
		}
		if s.fires(t, p) {
			return t, true
		}
		t = t.Add(time.Minute)
	}
	return time.Time{}, false
}

// fires reports whether the schedule fires at minute t, which lies in p.
func (s Schedule) fires(t time.Time, p period) bool {
	if s.wild || p.shift == 0 {
		return s.matches(t)
	}
	since := t.Sub(p.start)
	if p.shift < 0 && since < -p.shift {
		// The clock went back at p.start, so t's local time already happened
		// and a fixed-time schedule fired then.
		return false
	}
	if p.shift > 0 && since < time.Minute && s.matchesSkipped(p) {
		return true
	}
	return s.matches(t)
}

// matchesSkipped reports whether a local time skipped by the forward change at
// p.start matches. Those are the minutes from p.start to p.start+p.shift read
// at the old offset.
func (s Schedule) matchesSkipped(p period) bool {
	old := time.FixedZone("", p.before)
	end := p.start.Add(p.shift)
	for m := p.start.In(old); m.Before(end); m = m.Add(time.Minute) {
		if s.matches(m) {
			return true
		}
	}
	return false
}

// period is the span of one UTC offset in a location.
type period struct {
	start, end time.Time     // zero when the span has no bound on that side
	before     int           // offset in seconds just before start
	shift      time.Duration // offset change at start; > 0 skips local times, < 0 repeats them
}

func periodOf(t time.Time) period {
	var p period
	p.start, p.end = t.ZoneBounds()
	if !p.start.IsZero() {
		_, offset := t.Zone()
		_, p.before = p.start.Add(-time.Second).Zone()
		p.shift = time.Duration(offset-p.before) * time.Second
	}
	return p
}

// matches reports whether t satisfies every field. Day-of-month and day-of-week
// combine with cron's quirk: when both are restricted a day matches if *either*
// does; otherwise both must. A field that starts with '*' is unrestricted, but
// a step such as "*/2" still constrains its day through the AND.
func (s Schedule) matches(t time.Time) bool {
	if s.minute&(1<<uint(t.Minute())) == 0 {
		return false
	}
	if s.hour&(1<<uint(t.Hour())) == 0 {
		return false
	}
	if s.month&(1<<uint(int(t.Month()))) == 0 {
		return false
	}
	domMatch := s.dom&(1<<uint(t.Day())) != 0
	dowMatch := s.dow&(1<<uint(int(t.Weekday()))) != 0
	if s.domRestricted && s.dowRestricted {
		return domMatch || dowMatch
	}
	return domMatch && dowMatch
}

// parseField compiles one comma-separated field into a bit set.
func parseField(spec string, minVal, maxVal int) (uint64, error) {
	var bits uint64
	for part := range strings.SplitSeq(spec, ",") {
		b, err := parsePart(part, minVal, maxVal)
		if err != nil {
			return 0, err
		}
		bits |= b
	}
	return bits, nil
}

// parsePart compiles one term: '*', 'n', 'a-b', or any of those with a '/step'.
// A bare value with a step ('n/s') runs from n to the field max, as cronie,
// Quartz, and cronstrue read it.
func parsePart(part string, minVal, maxVal int) (uint64, error) {
	step := 1
	rng := part
	hasStep := false
	if i := strings.Index(part, "/"); i >= 0 {
		hasStep = true
		rng = part[:i]
		n, err := strconv.Atoi(part[i+1:])
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid step in %q", part)
		}
		step = n
	}

	var lo, hi int
	switch {
	case rng == "*":
		lo, hi = minVal, maxVal
	case strings.ContainsRune(rng, '-'):
		ab := strings.SplitN(rng, "-", 2)
		a, err1 := strconv.Atoi(ab[0])
		b, err2 := strconv.Atoi(ab[1])
		if err1 != nil || err2 != nil {
			return 0, fmt.Errorf("invalid range %q", rng)
		}
		lo, hi = a, b
	default:
		n, err := strconv.Atoi(rng)
		if err != nil {
			return 0, fmt.Errorf("invalid value %q", rng)
		}
		lo, hi = n, n
		if hasStep {
			hi = maxVal
		}
	}

	if lo < minVal || hi > maxVal || lo > hi {
		return 0, fmt.Errorf("value out of range [%d,%d] in %q", minVal, maxVal, part)
	}

	var bits uint64
	for v := lo; v <= hi; v += step {
		bits |= 1 << uint(v)
		// Stop before adding a step that would leave the range or overflow int.
		if step > hi-v {
			break
		}
	}
	return bits, nil
}
