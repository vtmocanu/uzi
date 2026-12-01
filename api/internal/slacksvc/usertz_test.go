package slacksvc

import (
	"testing"
	"time"
	_ "time/tzdata" // embedded zone database: the tests must not depend on the host's zoneinfo

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// Europe/Bucharest in 2026: EET (UTC+2) until Sunday 2026-03-29 03:00 local, which jumps to 04:00
// EEST (UTC+3) at 01:00 UTC; EEST ends on Sunday 2026-10-25, when 04:00 EEST falls back to 03:00
// EET at 01:00 UTC. The expected instants below are written in UTC so no test recomputes a zone
// offset the way the code does.

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%q): %v", name, err)
	}
	return loc
}

func utc(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return v
}

func TestEffectiveTZ(t *testing.T) {
	cases := []struct {
		name, in   string
		wantName   string
		wantSource string
	}{
		{"a Slack zone", "Europe/Bucharest", "Europe/Bucharest", apitypes.SlackTZSourceSlack},
		{"UTC itself is a Slack answer", "UTC", "UTC", apitypes.SlackTZSourceSlack},
		{"empty means none fetched", "", "UTC", apitypes.SlackTZSourceUTCFallback},
		{"Local is refused", "Local", "UTC", apitypes.SlackTZSourceUTCFallback},
		{"not a zone", "Mars/Olympus_Mons", "UTC", apitypes.SlackTZSourceUTCFallback},
		{"a path is not a zone name", "../../etc/localtime", "UTC", apitypes.SlackTZSourceUTCFallback},
		{"an absolute path is not a zone name", "/etc/localtime", "UTC", apitypes.SlackTZSourceUTCFallback},
		{"whitespace is not a zone", " ", "UTC", apitypes.SlackTZSourceUTCFallback},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loc, name, source := EffectiveTZ(tc.in)
			if name != tc.wantName || source != tc.wantSource {
				t.Fatalf("EffectiveTZ(%q) = (%q, %q), want (%q, %q)", tc.in, name, source, tc.wantName, tc.wantSource)
			}
			if loc == nil || loc == time.Local || loc.String() != tc.wantName {
				t.Fatalf("EffectiveTZ(%q) location = %v, want %q and never time.Local", tc.in, loc, tc.wantName)
			}
		})
	}
}

func TestLocalInstant(t *testing.T) {
	bucharest := mustLoc(t, "Europe/Bucharest")
	lordHowe := mustLoc(t, "Australia/Lord_Howe")
	cases := []struct {
		name   string
		loc    *time.Location
		date   civilDate
		hh, mm int
		want   string
	}{
		{"an ordinary winter time", bucharest, civilDate{2026, time.January, 14}, 22, 0, "2026-01-14T20:00:00Z"},
		{"an ordinary summer time", bucharest, civilDate{2026, time.July, 14}, 22, 0, "2026-07-14T19:00:00Z"},
		// 2026-03-29: 03:00-03:59 does not exist; the clock goes 02:59 EET -> 04:00 EEST at 01:00 UTC.
		{"just before the gap", bucharest, civilDate{2026, time.March, 29}, 2, 59, "2026-03-29T00:59:00Z"},
		{"the first missing minute is due at the transition", bucharest, civilDate{2026, time.March, 29}, 3, 0, "2026-03-29T01:00:00Z"},
		{"a time inside the gap is due at the transition (04:00 EEST)", bucharest, civilDate{2026, time.March, 29}, 3, 30, "2026-03-29T01:00:00Z"},
		{"the last missing minute", bucharest, civilDate{2026, time.March, 29}, 3, 59, "2026-03-29T01:00:00Z"},
		{"the first minute after the gap", bucharest, civilDate{2026, time.March, 29}, 4, 0, "2026-03-29T01:00:00Z"},
		{"after the gap", bucharest, civilDate{2026, time.March, 29}, 8, 0, "2026-03-29T05:00:00Z"},
		// 2026-10-25: 03:00-03:59 happens twice (EEST at 00:00-00:59 UTC, then EET at 01:00-01:59 UTC).
		{"before the repeated hour", bucharest, civilDate{2026, time.October, 25}, 2, 59, "2026-10-24T23:59:00Z"},
		{"the repeated hour's first minute is its earliest occurrence", bucharest, civilDate{2026, time.October, 25}, 3, 0, "2026-10-25T00:00:00Z"},
		{"a repeated time is its earliest occurrence (03:30 EEST, not EET)", bucharest, civilDate{2026, time.October, 25}, 3, 30, "2026-10-25T00:30:00Z"},
		{"the repeated hour's last minute", bucharest, civilDate{2026, time.October, 25}, 3, 59, "2026-10-25T00:59:00Z"},
		{"after the repeated hour", bucharest, civilDate{2026, time.October, 25}, 4, 0, "2026-10-25T02:00:00Z"},
		{"the morning after fall-back", bucharest, civilDate{2026, time.October, 25}, 8, 0, "2026-10-25T06:00:00Z"},
		// A half-hour transition: Lord Howe goes 02:00 LHST (UTC+10:30) -> 02:30 LHDT (UTC+11) on 2026-10-04.
		{"a half-hour gap is due at its transition", lordHowe, civilDate{2026, time.October, 4}, 2, 15, "2026-10-03T15:30:00Z"},
		{"a half-hour repeat is its earliest occurrence", lordHowe, civilDate{2026, time.April, 5}, 1, 45, "2026-04-04T14:45:00Z"},
		{"UTC has no transitions", time.UTC, civilDate{2026, time.March, 29}, 3, 30, "2026-03-29T03:30:00Z"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := localInstant(tc.date, tc.hh, tc.mm, tc.loc)
			if want := utc(t, tc.want); !got.Equal(want) {
				t.Fatalf("localInstant(%v, %02d:%02d) = %s, want %s", tc.date, tc.hh, tc.mm, got.UTC().Format(time.RFC3339), want.UTC().Format(time.RFC3339))
			}
		})
	}
}

// Walking the wall clock forward through a transition day never moves a due instant backward, in
// either direction of the change, at any minute of the day.
func TestLocalInstantIsMonotonicAcrossTransitionDays(t *testing.T) {
	bucharest := mustLoc(t, "Europe/Bucharest")
	for _, d := range []civilDate{{2026, time.March, 29}, {2026, time.October, 25}} {
		prev := time.Time{}
		for minute := 0; minute < 24*60; minute++ {
			got := localInstant(d, minute/60, minute%60, bucharest)
			if got.Before(prev) {
				t.Fatalf("%v %02d:%02d is due at %s, before the previous minute's %s", d, minute/60, minute%60, got.UTC(), prev.UTC())
			}
			prev = got
		}
	}
}

func hm(hh, mm int) int { return hh*60 + mm }

func TestInQuietCrossingMidnight(t *testing.T) {
	bucharest := mustLoc(t, "Europe/Bucharest")
	start, end := hm(22, 0), hm(8, 0)
	cases := []struct {
		name    string
		now     string // UTC; January, so Bucharest is UTC+2
		want    bool
		wantEnd string
	}{
		{"just before the window opens (21:59 local)", "2026-01-14T19:59:00Z", false, ""},
		{"the window opens (22:00 local)", "2026-01-14T20:00:00Z", true, "2026-01-15T06:00:00Z"},
		{"23:10 local is inside and ends tomorrow 08:00", "2026-01-14T21:10:00Z", true, "2026-01-15T06:00:00Z"},
		{"midnight local", "2026-01-14T22:00:00Z", true, "2026-01-15T06:00:00Z"},
		{"00:30 local is inside and ends this morning", "2026-01-14T22:30:00Z", true, "2026-01-15T06:00:00Z"},
		{"07:59 local is inside", "2026-01-15T05:59:00Z", true, "2026-01-15T06:00:00Z"},
		{"08:00 local is outside (the end is exclusive)", "2026-01-15T06:00:00Z", false, ""},
		{"midday", "2026-01-15T10:00:00Z", false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in, gotEnd := inQuiet(utc(t, tc.now), start, end, bucharest)
			if in != tc.want {
				t.Fatalf("inQuiet(%s) = %v, want %v", tc.now, in, tc.want)
			}
			if tc.want && !gotEnd.Equal(utc(t, tc.wantEnd)) {
				t.Fatalf("window end = %s, want %s", gotEnd.UTC().Format(time.RFC3339), tc.wantEnd)
			}
			if !tc.want && !gotEnd.IsZero() {
				t.Fatalf("outside a window the end must be zero, got %s", gotEnd)
			}
		})
	}
}

func TestInQuietAcrossYearEnd(t *testing.T) {
	bucharest := mustLoc(t, "Europe/Bucharest")
	in, end := inQuiet(utc(t, "2026-12-31T21:10:00Z"), hm(22, 0), hm(8, 0), bucharest) // 23:10 local
	if !in || !end.Equal(utc(t, "2027-01-01T06:00:00Z")) {
		t.Fatalf("inQuiet at 23:10 on New Year's Eve = (%v, %s), want a window ending 2027-01-01 08:00 local", in, end.UTC())
	}
}

func TestInQuietWindowWithinOneDay(t *testing.T) {
	bucharest := mustLoc(t, "Europe/Bucharest")
	start, end := hm(9, 0), hm(17, 0)
	cases := []struct {
		now     string // January: UTC+2
		want    bool
		wantEnd string
	}{
		{"2026-01-14T06:59:00Z", false, ""}, // 08:59
		{"2026-01-14T07:00:00Z", true, "2026-01-14T15:00:00Z"},
		{"2026-01-14T14:59:00Z", true, "2026-01-14T15:00:00Z"}, // 16:59
		{"2026-01-14T15:00:00Z", false, ""},                    // 17:00
		{"2026-01-14T22:30:00Z", false, ""},                    // 00:30 next day
	}
	for _, tc := range cases {
		in, gotEnd := inQuiet(utc(t, tc.now), start, end, bucharest)
		if in != tc.want || (tc.want && !gotEnd.Equal(utc(t, tc.wantEnd))) {
			t.Errorf("inQuiet(%s) = (%v, %s), want (%v, %s)", tc.now, in, gotEnd.UTC().Format(time.RFC3339), tc.want, tc.wantEnd)
		}
	}
}

func TestInQuietEqualBoundsIsNoWindow(t *testing.T) {
	in, end := inQuiet(utc(t, "2026-01-14T21:10:00Z"), hm(22, 0), hm(22, 0), mustLoc(t, "Europe/Bucharest"))
	if in || !end.IsZero() {
		t.Fatalf("start == end is not a window, got (%v, %s)", in, end)
	}
}

// 2026-03-29, spring forward: the 22:00-08:00 night is nine hours long, not ten, and a window that
// ends at a wall time inside the gap ends at the transition.
func TestInQuietSpringForward(t *testing.T) {
	bucharest := mustLoc(t, "Europe/Bucharest")
	t.Run("the night of the change", func(t *testing.T) {
		start, end := hm(22, 0), hm(8, 0)
		for _, tc := range []struct {
			now  string
			want bool
		}{
			{"2026-03-28T19:59:00Z", false}, // 21:59 EET
			{"2026-03-28T20:00:00Z", true},  // 22:00 EET
			{"2026-03-29T00:59:00Z", true},  // 02:59 EET
			{"2026-03-29T01:00:00Z", true},  // 04:00 EEST
			{"2026-03-29T04:59:00Z", true},  // 07:59 EEST
			{"2026-03-29T05:00:00Z", false}, // 08:00 EEST
		} {
			if in, _ := inQuiet(utc(t, tc.now), start, end, bucharest); in != tc.want {
				t.Errorf("inQuiet(%s) = %v, want %v", tc.now, in, tc.want)
			}
		}
	})
	t.Run("a window ending inside the gap ends at the transition, 04:00 EEST", func(t *testing.T) {
		start, end := hm(22, 0), hm(3, 30)
		in, wend := inQuiet(utc(t, "2026-03-29T00:59:00Z"), start, end, bucharest) // 02:59 EET
		if !in || !wend.Equal(utc(t, "2026-03-29T01:00:00Z")) {
			t.Fatalf("inQuiet at 02:59 = (%v, %s), want a window ending at 01:00 UTC (04:00 EEST)", in, wend.UTC())
		}
		if in, _ := inQuiet(utc(t, "2026-03-29T01:00:00Z"), start, end, bucharest); in {
			t.Fatalf("the window is still open at the transition instant, 04:00 EEST")
		}
	})
	t.Run("a window starting inside the gap opens at the transition", func(t *testing.T) {
		start, end := hm(3, 30), hm(6, 0)
		if in, _ := inQuiet(utc(t, "2026-03-29T00:59:00Z"), start, end, bucharest); in {
			t.Fatalf("the window is open before the transition")
		}
		in, wend := inQuiet(utc(t, "2026-03-29T01:00:00Z"), start, end, bucharest)
		if !in || !wend.Equal(utc(t, "2026-03-29T03:00:00Z")) { // 06:00 EEST
			t.Fatalf("inQuiet at the transition = (%v, %s), want an open window ending 03:00 UTC", in, wend.UTC())
		}
	})
}

// 2026-10-25, fall back: 03:00-03:59 happens twice. A window that ends in the repeated hour ends
// at the FIRST 03:30 and does not reopen for the second 03:00-03:30; the whole night is ten hours.
func TestInQuietFallBack(t *testing.T) {
	bucharest := mustLoc(t, "Europe/Bucharest")
	t.Run("a window ending 03:30 ends at the first 03:30 and never reopens", func(t *testing.T) {
		start, end := hm(22, 0), hm(3, 30)
		wantEnd := utc(t, "2026-10-25T00:30:00Z") // 03:30 EEST
		for _, tc := range []struct {
			now  string
			want bool
		}{
			{"2026-10-24T18:59:00Z", false}, // 21:59 EEST
			{"2026-10-24T19:00:00Z", true},  // 22:00 EEST
			{"2026-10-25T00:00:00Z", true},  // 03:00 EEST (first)
			{"2026-10-25T00:29:00Z", true},  // 03:29 EEST
			{"2026-10-25T00:30:00Z", false}, // 03:30 EEST: closed
			{"2026-10-25T01:00:00Z", false}, // 03:00 EET (second): the wall clock reads inside the window, the instant is past it
			{"2026-10-25T01:15:00Z", false}, // 03:15 EET (second)
			{"2026-10-25T01:30:00Z", false}, // 03:30 EET (second)
			{"2026-10-25T02:30:00Z", false}, // 04:30 EET
		} {
			in, gotEnd := inQuiet(utc(t, tc.now), start, end, bucharest)
			if in != tc.want {
				t.Errorf("inQuiet(%s) = %v, want %v", tc.now, in, tc.want)
			}
			if in && !gotEnd.Equal(wantEnd) {
				t.Errorf("inQuiet(%s) window end = %s, want %s", tc.now, gotEnd.UTC(), wantEnd.UTC())
			}
		}
	})
	t.Run("the night of the change is one continuous window", func(t *testing.T) {
		start, end := hm(22, 0), hm(8, 0)
		for _, tc := range []struct {
			now  string
			want bool
		}{
			{"2026-10-24T19:00:00Z", true},  // 22:00 EEST
			{"2026-10-25T00:59:00Z", true},  // 03:59 EEST
			{"2026-10-25T01:00:00Z", true},  // 03:00 EET (second)
			{"2026-10-25T05:59:00Z", true},  // 07:59 EET
			{"2026-10-25T06:00:00Z", false}, // 08:00 EET
		} {
			if in, _ := inQuiet(utc(t, tc.now), start, end, bucharest); in != tc.want {
				t.Errorf("inQuiet(%s) = %v, want %v", tc.now, in, tc.want)
			}
		}
	})
}

func TestInQuietUTCFallbackZone(t *testing.T) {
	loc, _, source := EffectiveTZ("")
	if source != apitypes.SlackTZSourceUTCFallback {
		t.Fatalf("source = %q, want the UTC fallback", source)
	}
	in, end := inQuiet(utc(t, "2026-03-29T23:10:00Z"), hm(22, 0), hm(8, 0), loc)
	if !in || !end.Equal(utc(t, "2026-03-30T08:00:00Z")) {
		t.Fatalf("inQuiet in UTC = (%v, %s), want a window ending 2026-03-30 08:00 UTC", in, end.UTC())
	}
}
