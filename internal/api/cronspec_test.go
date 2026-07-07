package api

// Cron parser unit tests (plan 03 Phase 4). Every case uses a FIXED reference
// time passed as a parameter — Next never calls time.Now(), so these are fully
// deterministic (the repo bans Date.now()-style nondeterminism in tests).

import (
	"testing"
	"time"
)

func mustParseCron(t *testing.T, spec string) *cronSpec {
	t.Helper()
	cs, err := parseCron(spec)
	if err != nil {
		t.Fatalf("parseCron(%q): %v", spec, err)
	}
	return cs
}

func TestCronNext(t *testing.T) {
	utc := time.UTC
	at := func(y int, mo time.Month, d, h, mi int) time.Time {
		return time.Date(y, mo, d, h, mi, 0, 0, utc)
	}
	cases := []struct {
		spec string
		from time.Time
		want time.Time
	}{
		// Daily at 03:00.
		{"0 3 * * *", at(2026, 1, 1, 0, 0), at(2026, 1, 1, 3, 0)},
		{"0 3 * * *", at(2026, 1, 1, 3, 0), at(2026, 1, 2, 3, 0)}, // strictly after
		{"0 3 * * *", at(2026, 1, 1, 4, 0), at(2026, 1, 2, 3, 0)},
		// Every 15 minutes.
		{"*/15 * * * *", at(2026, 1, 1, 0, 0), at(2026, 1, 1, 0, 15)},
		{"*/15 * * * *", at(2026, 1, 1, 0, 7), at(2026, 1, 1, 0, 15)},
		{"*/15 * * * *", at(2026, 1, 1, 0, 45), at(2026, 1, 1, 1, 0)},
		// @daily descriptor = 0 0 * * *.
		{"@daily", at(2026, 1, 1, 12, 0), at(2026, 1, 2, 0, 0)},
		// @weekly = 0 0 * * 0 (Sunday). 2026-01-01 is a Thursday → next Sunday Jan 4.
		{"@weekly", at(2026, 1, 1, 0, 1), at(2026, 1, 4, 0, 0)},
		// @monthly = 0 0 1 * *.
		{"@monthly", at(2026, 1, 15, 0, 0), at(2026, 2, 1, 0, 0)},
	}
	for _, c := range cases {
		cs := mustParseCron(t, c.spec)
		got := cs.Next(c.from)
		if !got.Equal(c.want) {
			t.Errorf("Next(%q, %s) = %s, want %s", c.spec, c.from.Format(time.RFC3339), got.Format(time.RFC3339), c.want.Format(time.RFC3339))
		}
	}
}

// TestCronDomDowOr verifies the standard quirk: when BOTH day-of-month and
// day-of-week are restricted, a day matches if EITHER matches.
func TestCronDomDowOr(t *testing.T) {
	utc := time.UTC
	// "0 0 1 * 0": midnight on the 1st OR on any Sunday.
	cs := mustParseCron(t, "0 0 1 * 0")
	if !cs.domRestricted || !cs.dowRestricted {
		t.Fatal("both dom and dow should be restricted")
	}
	// From Jan 2 (Fri) 00:01: the next Sunday (Jan 4) beats the next 1st (Feb 1).
	got := cs.Next(time.Date(2026, 1, 2, 0, 1, 0, 0, utc))
	want := time.Date(2026, 1, 4, 0, 0, 0, 0, utc)
	if !got.Equal(want) {
		t.Errorf("OR next = %s, want Sunday %s", got.Format(time.RFC3339), want.Format(time.RFC3339))
	}
	// It also fires on the 1st even when that is not a Sunday: from Dec 31 fires Jan 1.
	got = cs.Next(time.Date(2025, 12, 31, 12, 0, 0, 0, utc))
	want = time.Date(2026, 1, 1, 0, 0, 0, 0, utc)
	if !got.Equal(want) {
		t.Errorf("OR next (1st) = %s, want %s", got.Format(time.RFC3339), want.Format(time.RFC3339))
	}
}

func TestCronParseInvalid(t *testing.T) {
	bad := []string{
		"",            // empty
		"* * * *",     // 4 fields
		"* * * * * *", // 6 fields
		"60 * * * *",  // minute out of range
		"* 24 * * *",  // hour out of range
		"* * 0 * *",   // dom below range
		"* * 32 * *",  // dom above range
		"* * * 13 *",  // month out of range
		"* * * * 8",   // dow above range (0-7 allowed, 8 not)
		"*/0 * * * *", // zero step
		"a b c d e",   // non-numeric
		"5-1 * * * *", // inverted range
		"@nope",       // unknown descriptor
	}
	for _, spec := range bad {
		if _, err := parseCron(spec); err == nil {
			t.Errorf("parseCron(%q) = nil error, want an error", spec)
		}
	}
}

// TestCronDowSevenIsSunday checks that dow 7 normalizes to Sunday (0).
func TestCronDowSevenIsSunday(t *testing.T) {
	cs7 := mustParseCron(t, "0 0 * * 7")
	cs0 := mustParseCron(t, "0 0 * * 0")
	from := time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)
	if !cs7.Next(from).Equal(cs0.Next(from)) {
		t.Errorf("dow 7 and dow 0 should both mean Sunday: %s vs %s",
			cs7.Next(from).Format(time.RFC3339), cs0.Next(from).Format(time.RFC3339))
	}
}

// TestCronCommaAndRange exercises comma lists and ranges together.
func TestCronCommaAndRange(t *testing.T) {
	cs := mustParseCron(t, "0,30 9-17 * * 1-5") // :00 and :30, 9am-5pm, Mon-Fri
	// Saturday 2026-01-03 10:00 → next weekday is Monday Jan 5 at 09:00.
	got := cs.Next(time.Date(2026, 1, 3, 10, 0, 0, 0, time.UTC))
	want := time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("Next = %s, want %s", got.Format(time.RFC3339), want.Format(time.RFC3339))
	}
	// Weekday Monday 09:10 → next slot 09:30.
	got = cs.Next(time.Date(2026, 1, 5, 9, 10, 0, 0, time.UTC))
	want = time.Date(2026, 1, 5, 9, 30, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("Next = %s, want %s", got.Format(time.RFC3339), want.Format(time.RFC3339))
	}
}
