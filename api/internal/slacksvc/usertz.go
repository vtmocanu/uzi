package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Time zone and quiet-window arithmetic for the Slack quiet hours (PRD #4850 modules 1 and 4).
// The arithmetic is pure: a time zone comes in as a name, a clock comes in as an argument, and a
// result is an instant. The one impure part is the bottom of the file: the fetch of a member's zone
// from Slack (RefreshUserTZ). The notifier's use of these windows lives elsewhere.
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

// tzRefreshEvery is how long an attempt to fetch a member's zone, successful or not, keeps the next
// one away for the same Slack id.
const tzRefreshEvery = 24 * time.Hour

// tzWriteTimeout bounds the write that persists a fetch outcome. The write is detached from the
// caller's context (see refreshUserTZ), so it needs its own bound.
const tzWriteTimeout = 5 * time.Second

// userTZLooker is the optional Poster capability that reads a Slack member's time zone
// (users.info, scope users:read). A Poster without it makes RefreshUserTZ a no-op. It is not part
// of Poster.
type userTZLooker interface {
	// LookupUserTZ returns the "tz" Slack reports for slackID: an IANA name, possibly empty or not
	// a name this host knows. An error is a failed call (transport, 5xx, ok:false).
	LookupUserTZ(ctx context.Context, slackID string) (string, error)
}

var _ userTZLooker = (*slackPoster)(nil)

// LookupUserTZ implements userTZLooker through users.info.
func (p *slackPoster) LookupUserTZ(ctx context.Context, slackID string) (string, error) {
	c, err := p.api(ctx)
	if err != nil {
		return "", err
	}
	u, err := c.GetUserInfoContext(ctx, slackID)
	if err != nil {
		return "", err
	}
	return u.TZ, nil
}

// SlackTZStore is the slice of the store the zone fetch needs. *store.Queries satisfies it. It is
// not part of NotifierStore: RefreshUserTZ finds it on the notifier's store, then on its
// preferences store (the way the card writer finds CardStore), and does nothing without it.
type SlackTZStore interface {
	GetSlackNotifyContext(ctx context.Context, userID uuid.UUID) (store.GetSlackNotifyContextRow, error)
	SetUserSlackTZ(ctx context.Context, arg store.SetUserSlackTZParams) (int64, error)
	RecordSlackTZAttempt(ctx context.Context, arg store.RecordSlackTZAttemptParams) (int64, error)
}

var _ SlackTZStore = (*store.Queries)(nil)

func (n *Notifier) tzStore() SlackTZStore {
	if s, ok := n.store.(SlackTZStore); ok {
		return s
	}
	if s, ok := n.prefs.(SlackTZStore); ok {
		return s
	}
	return nil
}

// tzFlights is the in-flight set of RefreshUserTZ calls, one per (notifier, user). Entries live
// only while a fetch runs, so the map never grows past the fetches in progress.
var tzFlights = struct {
	mu sync.Mutex
	m  map[tzFlightKey]*tzFlight
}{m: map[tzFlightKey]*tzFlight{}}

type tzFlightKey struct {
	n    *Notifier
	user uuid.UUID
}

type tzFlight struct {
	done chan struct{}
	err  error
}

// RefreshUserTZ fetches the user's Slack time zone and persists the outcome. It is single-flight
// per user: a caller that finds a fetch in progress waits for its result (or for its own context)
// instead of fetching again.
//
// It skips, with no Slack call and a nil error, when the user is not linked or the link is not
// confirmed, when the store or the poster cannot do the fetch, and, unless force is set, when an
// attempt for the CURRENT Slack id is younger than 24 hours (so repeated triggers add no fetches;
// force is for a trigger that knows the id is new, such as a link confirmation).
//
// The Slack id and the link confirmation instant are read BEFORE the call, and both fence the
// write: a relink, or an unlink and re-confirm of the same id, while the call was in flight writes
// nothing (the fence miss is not an error). A Slack answer stores its zone as given, possibly empty
// or not a valid IANA name (EffectiveTZ then falls back to UTC); a failed call stores only the
// attempt, keeping the previous zone, and returns the lookup error. A caller that went away
// (context.Canceled) records nothing. The writes are detached from ctx, bounded by tzWriteTimeout,
// so a handler whose 5 s bound expired mid-call still records the attempt.
func (n *Notifier) RefreshUserTZ(ctx context.Context, userID uuid.UUID, force bool) error {
	key := tzFlightKey{n: n, user: userID}
	tzFlights.mu.Lock()
	if f, ok := tzFlights.m[key]; ok {
		tzFlights.mu.Unlock()
		select {
		case <-f.done:
			return f.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f := &tzFlight{done: make(chan struct{})}
	tzFlights.m[key] = f
	tzFlights.mu.Unlock()
	defer func() {
		tzFlights.mu.Lock()
		delete(tzFlights.m, key)
		tzFlights.mu.Unlock()
		close(f.done)
	}()
	f.err = n.refreshUserTZ(ctx, userID, force)
	return f.err
}

func (n *Notifier) refreshUserTZ(ctx context.Context, userID uuid.UUID, force bool) error {
	st := n.tzStore()
	looker, _ := n.poster.(userTZLooker)
	if st == nil || looker == nil {
		return nil
	}
	row, err := st.GetSlackNotifyContext(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read slack time zone context: %w", err)
	}
	if !row.SlackResolvedID.Valid || row.SlackResolvedID.String == "" || !row.SlackLinkConfirmedAt.Valid {
		return nil
	}
	slackID := row.SlackResolvedID.String
	if !force && row.SlackTzFetchedAt.Valid && row.SlackTzForID.Valid && row.SlackTzForID.String == slackID &&
		time.Since(row.SlackTzFetchedAt.Time) < tzRefreshEvery {
		return nil
	}

	tz, lerr := looker.LookupUserTZ(ctx, slackID)
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tzWriteTimeout)
	defer cancel()
	if lerr != nil {
		if errors.Is(lerr, context.Canceled) {
			return lerr
		}
		if _, err := st.RecordSlackTZAttempt(wctx, store.RecordSlackTZAttemptParams{
			ForID: slackID, ID: userID, ConfirmedAt: row.SlackLinkConfirmedAt,
		}); err != nil {
			return errors.Join(fmt.Errorf("slack time zone lookup: %w", lerr), fmt.Errorf("record slack time zone attempt: %w", err))
		}
		return fmt.Errorf("slack time zone lookup: %w", lerr)
	}
	if _, err := st.SetUserSlackTZ(wctx, store.SetUserSlackTZParams{
		SlackTz: pgtype.Text{String: tz, Valid: true}, ForID: slackID, ID: userID, ConfirmedAt: row.SlackLinkConfirmedAt,
	}); err != nil {
		return fmt.Errorf("store slack time zone: %w", err)
	}
	return nil
}
