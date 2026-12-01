package slacksvc

import (
	"time"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// Time zone and quiet-window arithmetic for the Slack quiet hours (PRD #4850 modules 1 and 4).
// Everything here is pure: a time zone comes in as a name, a clock comes in as an argument, and a
// result is an instant. The Slack fetch of a member's zone and the notifier's use of these windows
// live elsewhere.
//
// The quiet window is stored as two wall-clock times (minutes of the day) read in the owner's
// zone. Wall-clock times are mapped to instants once, here, and the window's end instant is what
// a deferred row and a flush slot carry, so a daylight-saving transition can neither reopen a
// closed window nor leave one open.

// EffectiveTZ resolves the zone a member's quiet hours are read in from the Slack-reported name the
// store hands back (the fenced zone: empty when none was fetched for the current Slack id). A
// non-empty name that is not "Local" and loads as an IANA zone is the member's zone
// (apitypes.SlackTZSourceSlack); anything else, including a name the host's zone database does
// not know, is UTC (apitypes.SlackTZSourceUTCFallback). "Local" is refused so a stored value can
// never make a result depend on the server's own zone.
func EffectiveTZ(fenced string) (loc *time.Location, name, source string) {
	if fenced == "" || fenced == "Local" {
		return time.UTC, "UTC", apitypes.SlackTZSourceUTCFallback
	}
	l, err := time.LoadLocation(fenced)
	if err != nil || l == nil || l == time.Local {
		return time.UTC, "UTC", apitypes.SlackTZSourceUTCFallback
	}
	return l, l.String(), apitypes.SlackTZSourceSlack
}

// civilDate is a calendar date with no zone: the local date a wall-clock time belongs to.
type civilDate struct {
	year  int
	month time.Month
	day   int
}

// civilDateOf is the date of t as read on a wall clock in loc.
func civilDateOf(t time.Time, loc *time.Location) civilDate {
	y, m, d := t.In(loc).Date()
	return civilDate{year: y, month: m, day: d}
}

// addDays moves a date by n calendar days (negative goes back). It normalises through UTC noon, so
// no zone's transitions can move it.
func (c civilDate) addDays(n int) civilDate {
	y, m, d := time.Date(c.year, c.month, c.day+n, 12, 0, 0, 0, time.UTC).Date()
	return civilDate{year: y, month: m, day: d}
}

// localInstant is the instant the wall-clock time hh:mm on date reads in loc, decided the same way
// every call:
//
//   - a wall time that occurs once is that instant;
//   - a wall time that never occurs (a spring-forward gap) is the transition instant that ends the
//     gap, the first moment the wall clock has passed it;
//   - a wall time that occurs twice (a fall-back repeated hour) is its EARLIEST occurrence.
//
// It does not lean on which of the two readings time.Date happens to return. Each UTC offset the
// zone has around the date is tried explicitly (the offset in effect at noon the day before, the
// day itself and the day after covers the day of any transition), a candidate counts only when the
// zone really reads hh:mm on that date at the candidate instant, and the earliest valid candidate
// wins.
func localInstant(date civilDate, hh, mm int, loc *time.Location) time.Time {
	wallUTC := time.Date(date.year, date.month, date.day, hh, mm, 0, 0, time.UTC)
	var offsets []int
	for _, shift := range []int{-1, 0, 1} {
		probe := time.Date(date.year, date.month, date.day+shift, 12, 0, 0, 0, loc)
		_, off := probe.Zone()
		if !hasOffset(offsets, off) {
			offsets = append(offsets, off)
		}
	}
	var best time.Time
	found := false
	for _, off := range offsets {
		cand := wallUTC.Add(-time.Duration(off) * time.Second)
		if !readsWall(cand, date, hh, mm, loc) {
			continue
		}
		if !found || cand.Before(best) {
			best, found = cand, true
		}
	}
	if found {
		return best
	}
	// The wall time does not exist. Take the candidate from the smallest offset (the latest
	// instant, which falls after the transition, in the zone that is ahead) and return the start
	// of the zone period it lies in: the transition that ends the gap.
	smallest := offsets[0]
	for _, off := range offsets[1:] {
		if off < smallest {
			smallest = off
		}
	}
	cand := wallUTC.Add(-time.Duration(smallest) * time.Second)
	if start, _ := cand.In(loc).ZoneBounds(); !start.IsZero() {
		return start
	}
	return cand
}

func hasOffset(offsets []int, off int) bool {
	for _, o := range offsets {
		if o == off {
			return true
		}
	}
	return false
}

// readsWall reports whether the zone's wall clock at instant t shows hh:mm on date.
func readsWall(t time.Time, date civilDate, hh, mm int, loc *time.Location) bool {
	lt := t.In(loc)
	y, m, d := lt.Date()
	return y == date.year && m == date.month && d == date.day && lt.Hour() == hh && lt.Minute() == mm
}

// quietWindowOn is the quiet window that ENDS on the local date d: it runs from start to end
// (minutes of the day) and ends at localInstant(d, end). A window that crosses midnight
// (start > end) begins on the day before d. The window is half-open, [start, end): it is quiet at
// its start instant and no longer quiet at its end instant. start == end is not a window (the
// store refuses it) and returns an empty one.
func quietWindowOn(d civilDate, startMin, endMin int, loc *time.Location) (start, end time.Time) {
	if startMin == endMin {
		at := localInstant(d, endMin/60, endMin%60, loc)
		return at, at
	}
	startDate := d
	if startMin > endMin {
		startDate = d.addDays(-1)
	}
	return localInstant(startDate, startMin/60, startMin%60, loc), localInstant(d, endMin/60, endMin%60, loc)
}

// inQuiet reports whether now falls inside the owner's quiet window and, when it does, the instant
// that window ends (the slot a deferred row carries). It checks the windows that end on the local
// date before now's, on now's and on the one after: a window that crosses midnight and is open at
// 23:10 ends on the next date. Windows are computed as instants, so the answer never depends on
// which side of a daylight-saving transition a wall-clock reading falls.
func inQuiet(now time.Time, startMin, endMin int, loc *time.Location) (bool, time.Time) {
	if startMin == endMin {
		return false, time.Time{}
	}
	today := civilDateOf(now, loc)
	var end time.Time
	inside := false
	for _, shift := range []int{-1, 0, 1} {
		ws, we := quietWindowOn(today.addDays(shift), startMin, endMin, loc)
		if !now.Before(ws) && now.Before(we) && (!inside || we.After(end)) {
			inside, end = true, we
		}
	}
	return inside, end
}
