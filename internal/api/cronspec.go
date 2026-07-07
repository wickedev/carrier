package api

// Self-written 5-field cron parser (plan 03 Phase 4). NO third-party dependency
// — plan Phase 0 forbids robfig/cron (unmaintained since 2020) and mandates a
// zero-dep parser. Fields (in order) are minute, hour, day-of-month, month, and
// day-of-week; each is expanded to a uint64 bitmask over its legal range so
// matching is a single bit test.
//
// Supported field syntax: "*", a single number "n", a range "a-b", a step over
// the whole field "*/n", a step over a range "a-b/n", and comma lists of any of
// those ("1,15,30", "0-5,20-23"). Named descriptors "@hourly", "@daily",
// "@weekly", "@monthly" (plus "@yearly"/"@annually") expand to their canonical
// 5-field forms before parsing.
//
// Determinism contract: Next takes the reference time as a PARAMETER and never
// calls time.Now() — the scheduler and its tests supply the clock, so schedules
// are reproducible (the repo bans Date.now()-style nondeterminism in tests).

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// cronSpec is a parsed 5-field schedule. Each mask has one bit per legal value
// of its field (minute 0-59, hour 0-23, dom 1-31, month 1-12, dow 0-6 with
// Sunday=0). domRestricted/dowRestricted record whether the raw field was
// something other than "*", which drives the standard day-of-month OR
// day-of-week quirk (see dayMatches).
type cronSpec struct {
	minute uint64 // bits 0..59
	hour   uint64 // bits 0..23
	dom    uint64 // bits 1..31
	month  uint64 // bits 1..12
	dow    uint64 // bits 0..6 (Sunday = 0)

	domRestricted bool
	dowRestricted bool
}

// cronDescriptors maps the "@name" shorthands to their 5-field equivalents.
var cronDescriptors = map[string]string{
	"@hourly":   "0 * * * *",
	"@daily":    "0 0 * * *",
	"@midnight": "0 0 * * *",
	"@weekly":   "0 0 * * 0",
	"@monthly":  "0 0 1 * *",
	"@yearly":   "0 0 1 1 *",
	"@annually": "0 0 1 1 *",
}

// parseCron parses a 5-field cron expression or an "@name" descriptor into a
// cronSpec. It errors on the wrong field count, an out-of-range value, or
// malformed syntax.
func parseCron(spec string) (*cronSpec, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, fmt.Errorf("cron: empty spec")
	}
	if strings.HasPrefix(spec, "@") {
		expanded, ok := cronDescriptors[strings.ToLower(spec)]
		if !ok {
			return nil, fmt.Errorf("cron: unknown descriptor %q", spec)
		}
		spec = expanded
	}
	fields := strings.Fields(spec)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron: expected 5 fields, got %d in %q", len(fields), spec)
	}
	var cs cronSpec
	var err error
	if cs.minute, err = parseCronField(fields[0], 0, 59); err != nil {
		return nil, fmt.Errorf("cron: minute: %w", err)
	}
	if cs.hour, err = parseCronField(fields[1], 0, 23); err != nil {
		return nil, fmt.Errorf("cron: hour: %w", err)
	}
	if cs.dom, err = parseCronField(fields[2], 1, 31); err != nil {
		return nil, fmt.Errorf("cron: day-of-month: %w", err)
	}
	if cs.month, err = parseCronField(fields[3], 1, 12); err != nil {
		return nil, fmt.Errorf("cron: month: %w", err)
	}
	// Day-of-week accepts 0-7, where both 0 and 7 mean Sunday; normalize 7→0.
	if cs.dow, err = parseCronField(fields[4], 0, 7); err != nil {
		return nil, fmt.Errorf("cron: day-of-week: %w", err)
	}
	if cs.dow&(1<<7) != 0 {
		cs.dow = (cs.dow &^ (1 << 7)) | (1 << 0)
	}
	cs.domRestricted = strings.TrimSpace(fields[2]) != "*"
	cs.dowRestricted = strings.TrimSpace(fields[4]) != "*"
	return &cs, nil
}

// parseCronField expands one field (against its [min,max] range) into a bitmask.
// It handles comma lists, "*", ranges, and steps ("*/n", "a-b/n").
func parseCronField(field string, min, max int) (uint64, error) {
	field = strings.TrimSpace(field)
	if field == "" {
		return 0, fmt.Errorf("empty field")
	}
	var mask uint64
	for _, part := range strings.Split(field, ",") {
		m, err := parseCronPart(strings.TrimSpace(part), min, max)
		if err != nil {
			return 0, err
		}
		mask |= m
	}
	if mask == 0 {
		return 0, fmt.Errorf("field %q matches nothing", field)
	}
	return mask, nil
}

// parseCronPart expands a single comma-free term.
func parseCronPart(part string, min, max int) (uint64, error) {
	if part == "" {
		return 0, fmt.Errorf("empty term")
	}
	// Split an optional step: "<range>/<step>".
	rangePart := part
	step := 1
	if slash := strings.IndexByte(part, '/'); slash >= 0 {
		rangePart = part[:slash]
		stepStr := part[slash+1:]
		n, err := strconv.Atoi(stepStr)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid step %q", stepStr)
		}
		step = n
	}

	var lo, hi int
	switch {
	case rangePart == "*":
		lo, hi = min, max
	case strings.ContainsRune(rangePart, '-'):
		bounds := strings.SplitN(rangePart, "-", 2)
		a, err1 := strconv.Atoi(strings.TrimSpace(bounds[0]))
		b, err2 := strconv.Atoi(strings.TrimSpace(bounds[1]))
		if err1 != nil || err2 != nil {
			return 0, fmt.Errorf("invalid range %q", rangePart)
		}
		lo, hi = a, b
	default:
		n, err := strconv.Atoi(rangePart)
		if err != nil {
			return 0, fmt.Errorf("invalid number %q", rangePart)
		}
		// A bare "n" with a step ("n/step") is read as "n-max/step" (crontab
		// semantics); a bare "n" with no step is just the single value n.
		lo = n
		if step > 1 && !strings.ContainsRune(part, '-') {
			hi = max
		} else {
			hi = n
		}
	}
	if lo < min || hi > max || lo > hi {
		return 0, fmt.Errorf("value out of range [%d,%d] in %q", min, max, part)
	}
	var mask uint64
	for v := lo; v <= hi; v += step {
		mask |= 1 << uint(v)
	}
	return mask, nil
}

// dayMatches applies the standard cron day quirk: when BOTH day-of-month and
// day-of-week are restricted, a day matches if EITHER field matches (OR); when
// only one is restricted, only that field is consulted; when neither is
// restricted, every day matches.
func (cs *cronSpec) dayMatches(t time.Time) bool {
	domOK := cs.dom&(1<<uint(t.Day())) != 0
	dowOK := cs.dow&(1<<uint(int(t.Weekday()))) != 0
	switch {
	case cs.domRestricted && cs.dowRestricted:
		return domOK || dowOK
	case cs.domRestricted:
		return domOK
	case cs.dowRestricted:
		return dowOK
	default:
		return true
	}
}

// Next returns the earliest instant STRICTLY AFTER `after` that the schedule
// fires, at minute granularity, in after's own location. It advances by whole
// months/days/hours/minutes (jumping past non-matching months and days rather
// than ticking minute by minute) so it converges in a few hundred iterations at
// most; the iteration cap is a safety net against an impossible schedule (e.g.
// Feb 30), for which it returns the zero time.
func (cs *cronSpec) Next(after time.Time) time.Time {
	// Start at the next whole minute after `after`.
	t := after.Truncate(time.Minute).Add(time.Minute)
	loc := t.Location()

	for i := 0; i < 500_000; i++ {
		if cs.month&(1<<uint(int(t.Month()))) == 0 {
			// Jump to 00:00 on the 1st of the next month.
			t = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, loc).AddDate(0, 1, 0)
			continue
		}
		if !cs.dayMatches(t) {
			// Jump to 00:00 of the next day.
			t = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, 1)
			continue
		}
		if cs.hour&(1<<uint(t.Hour())) == 0 {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), 0, 0, 0, loc).Add(time.Hour)
			continue
		}
		if cs.minute&(1<<uint(t.Minute())) == 0 {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}
