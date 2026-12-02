package slacksvc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	_ "time/tzdata" // embedded zone database: the tests must not depend on the host's zoneinfo

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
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

// RefreshUserTZ (PRD #4850 module 1): fetch a linked member's Slack time zone, at most once per day
// per Slack id, fenced on the link it was fetched for, single-flight per user.

// tzFakeStore stands in for the three store statements RefreshUserTZ uses, with the fence the SQL
// applies: a write lands only while the user's resolved id AND link confirmation instant are still
// the ones the caller read. The embedded NotifierStore is nil: nothing else may be called.
type tzFakeStore struct {
	NotifierStore
	mu       sync.Mutex
	noUser   bool
	resolved pgtype.Text
	confirm  pgtype.Timestamptz
	tz       pgtype.Text
	fetched  pgtype.Timestamptz
	forID    pgtype.Text

	gets int
	// getErrs fails the GetSlackNotifyContext call with that 1-based number (the leader's own read is
	// call 1; a waiter's re-read in flightServes is the next).
	getErrs   map[int]error
	sets      []store.SetUserSlackTZParams
	records   []store.RecordSlackTZAttemptParams
	writeCtxs []error // ctx.Err() seen at each write
}

func tzTime(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

// newTZUser is a user linked to Slack member "U1", confirmed a week ago, never fetched.
func newTZUser() *tzFakeStore {
	return &tzFakeStore{
		resolved: pgtype.Text{String: "U1", Valid: true},
		confirm:  tzTime(time.Now().Add(-7 * 24 * time.Hour).Truncate(time.Microsecond)),
	}
}

func (s *tzFakeStore) GetSlackNotifyContext(_ context.Context, _ uuid.UUID) (store.GetSlackNotifyContextRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets++
	if err, ok := s.getErrs[s.gets]; ok {
		return store.GetSlackNotifyContextRow{}, err
	}
	if s.noUser {
		return store.GetSlackNotifyContextRow{}, pgx.ErrNoRows
	}
	return store.GetSlackNotifyContextRow{
		SlackTzFetchedAt: s.fetched, SlackTzForID: s.forID,
		SlackResolvedID: s.resolved, SlackLinkConfirmedAt: s.confirm,
	}, nil
}

// fenced is the WHERE of both writes. The caller holds mu.
func (s *tzFakeStore) fenced(forID string, confirmedAt pgtype.Timestamptz) bool {
	return s.resolved.Valid && s.resolved.String == forID && s.confirm.Valid && confirmedAt.Valid && s.confirm.Time.Equal(confirmedAt.Time)
}

func (s *tzFakeStore) SetUserSlackTZ(ctx context.Context, arg store.SetUserSlackTZParams) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sets = append(s.sets, arg)
	s.writeCtxs = append(s.writeCtxs, ctx.Err())
	if !s.fenced(arg.ForID, arg.ConfirmedAt) {
		return 0, nil
	}
	s.tz, s.fetched, s.forID = arg.SlackTz, tzTime(time.Now()), pgtype.Text{String: arg.ForID, Valid: true}
	return 1, nil
}

func (s *tzFakeStore) RecordSlackTZAttempt(ctx context.Context, arg store.RecordSlackTZAttemptParams) (pgtype.Timestamptz, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, arg)
	s.writeCtxs = append(s.writeCtxs, ctx.Err())
	if !s.fenced(arg.ForID, arg.ConfirmedAt) {
		return pgtype.Timestamptz{}, pgx.ErrNoRows
	}
	if !s.forID.Valid || s.forID.String != arg.ForID {
		s.tz = pgtype.Text{} // a zone fetched for another id is dropped
	}
	s.fetched, s.forID = tzTime(time.Now()), pgtype.Text{String: arg.ForID, Valid: true}
	return s.fetched, nil
}

// relink changes the link under a fetch in flight: a new confirmation instant (and optionally a
// new resolved id).
func (s *tzFakeStore) relink(newID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.confirm = tzTime(time.Now().Truncate(time.Microsecond))
	if newID != "" {
		s.resolved = pgtype.Text{String: newID, Valid: true}
	}
}

func (s *tzFakeStore) counts() (sets, records int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sets), len(s.records)
}

// tzLooker is a Poster whose only working method is LookupUserTZ.
type tzLooker struct {
	Poster
	lookups atomic.Int64
	ids     []string
	fn      func(ctx context.Context, slackID string) (string, error)
}

func (p *tzLooker) LookupUserTZ(ctx context.Context, slackID string) (string, error) {
	p.lookups.Add(1)
	p.ids = append(p.ids, slackID)
	return p.fn(ctx, slackID)
}

func answerTZ(tz string) func(context.Context, string) (string, error) {
	return func(context.Context, string) (string, error) { return tz, nil }
}

func TestRefreshUserTZStoresTheAnswerAsGivenAndFencedOnTheLink(t *testing.T) {
	for _, tz := range []string{"Europe/Bucharest", "", "Mars/Phobos"} {
		st := newTZUser()
		p := &tzLooker{fn: answerTZ(tz)}
		n := &Notifier{store: st, poster: p}
		user := uuid.New()
		if err := n.RefreshUserTZ(context.Background(), user, false); err != nil {
			t.Fatalf("tz %q: %v", tz, err)
		}
		if p.lookups.Load() != 1 || p.ids[0] != "U1" {
			t.Fatalf("tz %q: lookups %d ids %v", tz, p.lookups.Load(), p.ids)
		}
		if len(st.sets) != 1 || len(st.records) != 0 {
			t.Fatalf("tz %q: sets %d records %d", tz, len(st.sets), len(st.records))
		}
		got := st.sets[0]
		if got.SlackTz != (pgtype.Text{String: tz, Valid: true}) || got.ForID != "U1" || got.ID != user || !got.ConfirmedAt.Time.Equal(st.confirm.Time) {
			t.Fatalf("tz %q: write %+v", tz, got)
		}
		// The attempt is persisted: the same user is not fetched again within the day.
		if err := n.RefreshUserTZ(context.Background(), user, false); err != nil || p.lookups.Load() != 1 {
			t.Fatalf("tz %q: a second call fetched again (lookups %d, err %v)", tz, p.lookups.Load(), err)
		}
	}
}

func TestRefreshUserTZCadence(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name    string
		fetched pgtype.Timestamptz
		forID   pgtype.Text
		force   bool
		fetch   bool
	}{
		{"never attempted", pgtype.Timestamptz{}, pgtype.Text{}, false, true},
		{"attempt 23h ago for this id", tzTime(now.Add(-23 * time.Hour)), pgtype.Text{String: "U1", Valid: true}, false, false},
		{"attempt 25h ago for this id", tzTime(now.Add(-25 * time.Hour)), pgtype.Text{String: "U1", Valid: true}, false, true},
		{"a fresh attempt for another id", tzTime(now.Add(-time.Minute)), pgtype.Text{String: "U0", Valid: true}, false, true},
		{"a fresh attempt with no id recorded", tzTime(now.Add(-time.Minute)), pgtype.Text{}, false, true},
		{"force over a fresh attempt for this id", tzTime(now.Add(-time.Minute)), pgtype.Text{String: "U1", Valid: true}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newTZUser()
			st.fetched, st.forID = tc.fetched, tc.forID
			p := &tzLooker{fn: answerTZ("Europe/Bucharest")}
			n := &Notifier{store: st, poster: p}
			if err := n.RefreshUserTZ(context.Background(), uuid.New(), tc.force); err != nil {
				t.Fatal(err)
			}
			if got := p.lookups.Load() == 1; got != tc.fetch {
				t.Fatalf("fetched=%v, want %v", got, tc.fetch)
			}
		})
	}
}

func TestRefreshUserTZSkipsAnUnlinkedOrUnconfirmedUser(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*tzFakeStore)
	}{
		{"no resolved id", func(s *tzFakeStore) { s.resolved = pgtype.Text{} }},
		{"empty resolved id", func(s *tzFakeStore) { s.resolved = pgtype.Text{Valid: true} }},
		{"link not confirmed", func(s *tzFakeStore) { s.confirm = pgtype.Timestamptz{} }},
		{"no such user", func(s *tzFakeStore) { s.noUser = true }},
	} {
		for _, force := range []bool{false, true} {
			st := newTZUser()
			tc.mutate(st)
			p := &tzLooker{fn: answerTZ("Europe/Bucharest")}
			n := &Notifier{store: st, poster: p}
			if err := n.RefreshUserTZ(context.Background(), uuid.New(), force); err != nil {
				t.Fatalf("%s force=%v: %v", tc.name, force, err)
			}
			if sets, records := st.counts(); p.lookups.Load() != 0 || sets != 0 || records != 0 {
				t.Fatalf("%s force=%v: lookups %d sets %d records %d", tc.name, force, p.lookups.Load(), sets, records)
			}
		}
	}
}

// A failed call stamps the attempt only, keeps the previous zone while it was fetched for the same
// id, and the next trigger within the day fetches nothing.
func TestRefreshUserTZFailureRecordsTheAttemptOnly(t *testing.T) {
	boom := errors.New("slack is down")
	st := newTZUser()
	st.tz = pgtype.Text{String: "Europe/Bucharest", Valid: true}
	st.forID = pgtype.Text{String: "U1", Valid: true}
	st.fetched = tzTime(time.Now().Add(-48 * time.Hour))
	p := &tzLooker{fn: func(context.Context, string) (string, error) { return "", boom }}
	n := &Notifier{store: st, poster: p}
	user := uuid.New()

	err := n.RefreshUserTZ(context.Background(), user, false)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the lookup error", err)
	}
	if len(st.sets) != 0 || len(st.records) != 1 {
		t.Fatalf("sets %d records %d, want only the attempt", len(st.sets), len(st.records))
	}
	if r := st.records[0]; r.ForID != "U1" || r.ID != user || !r.ConfirmedAt.Time.Equal(st.confirm.Time) {
		t.Fatalf("record %+v", r)
	}
	if st.tz.String != "Europe/Bucharest" {
		t.Fatalf("the previous zone was lost: %+v", st.tz)
	}
	if time.Since(st.fetched.Time) > time.Minute {
		t.Fatalf("the attempt time was not stamped: %v", st.fetched.Time)
	}
	if err := n.RefreshUserTZ(context.Background(), user, false); err != nil || p.lookups.Load() != 1 {
		t.Fatalf("a failed attempt must hold the next one off for a day (lookups %d, err %v)", p.lookups.Load(), err)
	}

	// A zone fetched for another id does not survive a failed attempt for the new one.
	st2 := newTZUser()
	st2.tz = pgtype.Text{String: "Europe/Bucharest", Valid: true}
	st2.forID = pgtype.Text{String: "U0", Valid: true}
	st2.fetched = tzTime(time.Now().Add(-time.Minute))
	n2 := &Notifier{store: st2, poster: p}
	if err := n2.RefreshUserTZ(context.Background(), uuid.New(), true); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if st2.tz.Valid || st2.forID.String != "U1" {
		t.Fatalf("stale zone kept across ids: tz=%+v for=%+v", st2.tz, st2.forID)
	}
}

// A caller that went away records nothing (no verdict about Slack); one whose deadline expired
// during the call still records the attempt, on a write that is not tied to its expired context.
func TestRefreshUserTZCallerContextEnding(t *testing.T) {
	st := newTZUser()
	p := &tzLooker{fn: func(ctx context.Context, _ string) (string, error) { <-ctx.Done(); return "", ctx.Err() }}
	n := &Notifier{store: st, poster: p}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := n.RefreshUserTZ(canceled, uuid.New(), false); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if sets, records := st.counts(); sets != 0 || records != 0 {
		t.Fatalf("a cancelled caller wrote: sets %d records %d", sets, records)
	}

	expired, cancel2 := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel2()
	if err := n.RefreshUserTZ(expired, uuid.New(), false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if sets, records := st.counts(); sets != 0 || records != 1 {
		t.Fatalf("an expired deadline must record the attempt: sets %d records %d", sets, records)
	}
	if st.writeCtxs[0] != nil {
		t.Fatalf("the attempt was written on the expired context: %v", st.writeCtxs[0])
	}
}

// A relink, or an unlink and re-confirm of the same id, while the call is in flight writes nothing:
// neither the answer nor the attempt.
func TestRefreshUserTZFenceMissWritesNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		newID  string
		lookup error
	}{
		{"re-confirmed the same id, answer", "", nil},
		{"relinked to another id, answer", "U2", nil},
		{"re-confirmed the same id, failure", "", errors.New("down")},
		{"relinked to another id, failure", "U2", errors.New("down")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newTZUser()
			st.tz = pgtype.Text{String: "Asia/Tokyo", Valid: true}
			st.forID = pgtype.Text{String: "U1", Valid: true}
			st.fetched = tzTime(time.Now().Add(-48 * time.Hour))
			wantTZ, wantFetched, wantFor := st.tz, st.fetched, st.forID
			p := &tzLooker{fn: func(context.Context, string) (string, error) {
				st.relink(tc.newID)
				return "Europe/Bucharest", tc.lookup
			}}
			n := &Notifier{store: st, poster: p}
			err := n.RefreshUserTZ(context.Background(), uuid.New(), false)
			if tc.lookup != nil && !errors.Is(err, tc.lookup) || tc.lookup == nil && err != nil {
				t.Fatalf("err = %v", err)
			}
			if st.tz != wantTZ || st.fetched != wantFetched || st.forID != wantFor {
				t.Fatalf("the fence let a write through: tz=%+v fetched=%+v for=%+v", st.tz, st.fetched, st.forID)
			}
			if sets, records := st.counts(); sets+records != 1 {
				t.Fatalf("expected exactly one (fenced out) write attempt, got sets %d records %d", sets, records)
			}
		})
	}
}

// Concurrent callers share one fetch: while one is in flight, another waits for it (and for its
// own context) rather than starting a lookup.
func TestRefreshUserTZIsSingleFlight(t *testing.T) {
	st := newTZUser()
	entered, release := make(chan struct{}), make(chan struct{})
	p := &tzLooker{}
	p.fn = func(context.Context, string) (string, error) {
		if p.lookups.Load() == 1 {
			close(entered)
		}
		<-release
		return "Europe/Bucharest", nil
	}
	n := &Notifier{store: st, poster: p}
	user := uuid.New()

	first := make(chan error, 1)
	go func() { first <- n.RefreshUserTZ(context.Background(), user, true) }()
	<-entered

	// A caller whose context is already done returns that error and starts nothing.
	done, cancel := context.WithCancel(context.Background())
	cancel()
	second := make(chan error, 1)
	go func() { second <- n.RefreshUserTZ(done, user, true) }()
	select {
	case err := <-second:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the second caller did not wait on the in-flight fetch: it started its own lookup")
	}
	// A live caller joins the flight (a late arrival would find the attempt recorded instead).
	third := make(chan error, 1)
	go func() { third <- n.RefreshUserTZ(context.Background(), user, false) }()
	for i := 0; i < 200; i++ {
		runtime.Gosched()
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-third; err != nil {
		t.Fatal(err)
	}
	if got := p.lookups.Load(); got != 1 {
		t.Fatalf("%d lookups for concurrent callers, want 1", got)
	}
	if sets, records := st.counts(); sets != 1 || records != 0 {
		t.Fatalf("sets %d records %d", sets, records)
	}
	// Once the flight is over, the next forced call fetches again (the flight left no residue).
	if err := n.RefreshUserTZ(context.Background(), user, true); err != nil || p.lookups.Load() != 2 {
		t.Fatalf("err=%v lookups=%d", err, p.lookups.Load())
	}
}

// doneProbeCtx closes probed the first time its Done is asked for. RefreshUserTZ asks only when a
// caller that found a flight in progress is about to block on it, so a closed probed proves the
// caller has joined that flight.
type doneProbeCtx struct {
	context.Context
	probed chan struct{}
	once   sync.Once
}

func newDoneProbeCtx() *doneProbeCtx {
	return &doneProbeCtx{Context: context.Background(), probed: make(chan struct{})}
}

func (c *doneProbeCtx) Done() <-chan struct{} {
	c.once.Do(func() { close(c.probed) })
	return c.Context.Done()
}

func awaitTZ[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// tzJoinedWaiter runs two RefreshUserTZ calls for one user: the first, under leaderCtx, leads a
// flight and parks in its lookup (the caller's looker closes entered there); the second is proven
// to have joined that flight, and then unpark runs. It returns both results.
func tzJoinedWaiter(leaderCtx context.Context, t *testing.T, n *Notifier, user uuid.UUID, entered <-chan struct{},
	leaderForce, waiterForce bool, unpark func()) (leaderErr, waiterErr error) {
	t.Helper()
	leader, waiter := make(chan error, 1), make(chan error, 1)
	go func() { leader <- n.RefreshUserTZ(leaderCtx, user, leaderForce) }()
	awaitTZ(t, entered, "the leader's lookup")
	wctx := newDoneProbeCtx()
	go func() { waiter <- n.RefreshUserTZ(wctx, user, waiterForce) }()
	awaitTZ(t, wctx.probed, "the second caller to join the flight")
	unpark()
	return awaitTZ(t, leader, "the leader"), awaitTZ(t, waiter, "the waiter")
}

// A waiter whose leader fetched for a link that is gone by the time the flight ends does not take
// the leader's result (which was fenced out and stored nothing): it fetches for the current link.
func TestRefreshUserTZWaiterRerunsWhenTheLinkChangedUnderTheLeader(t *testing.T) {
	for _, tc := range []struct {
		name  string
		newID string
	}{
		{"relinked to another Slack id", "U2"},
		{"unlinked and re-confirmed the same id", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newTZUser()
			entered, release := make(chan struct{}), make(chan struct{})
			p := &tzLooker{}
			p.fn = func(_ context.Context, id string) (string, error) {
				if p.lookups.Load() == 1 {
					close(entered)
					<-release
				}
				return map[string]string{"U1": "Asia/Tokyo", "U2": "Europe/Bucharest"}[id], nil
			}
			n := &Notifier{store: st, poster: p}
			lerr, werr := tzJoinedWaiter(context.Background(), t, n, uuid.New(), entered, false, false, func() {
				st.relink(tc.newID)
				close(release)
			})
			if lerr != nil || werr != nil {
				t.Fatalf("leader err %v, waiter err %v", lerr, werr)
			}
			wantID := "U1"
			wantTZ := "Asia/Tokyo"
			if tc.newID != "" {
				wantID, wantTZ = tc.newID, "Europe/Bucharest"
			}
			if p.lookups.Load() != 2 || p.ids[0] != "U1" || p.ids[1] != wantID {
				t.Fatalf("lookups %d for %v, want a second one for %s", p.lookups.Load(), p.ids, wantID)
			}
			if st.forID.String != wantID || st.tz.String != wantTZ || !st.fetched.Valid {
				t.Fatalf("the current link was not fetched: for=%+v tz=%+v fetched=%+v", st.forID, st.tz, st.fetched)
			}
			if sets, records := st.counts(); sets != 2 || records != 0 {
				t.Fatalf("sets %d records %d, want the leader's fenced-out write and the waiter's", sets, records)
			}
			if got := st.sets[1]; got.ForID != wantID || !got.ConfirmedAt.Time.Equal(st.confirm.Time) {
				t.Fatalf("the waiter wrote %+v, want the current link", got)
			}
		})
	}
}

// A leader whose own context ended hands a waiter with a live context no verdict about Slack: the
// waiter fetches for itself instead of returning the leader's context.Canceled.
func TestRefreshUserTZWaiterRerunsWhenTheLeaderWasCancelled(t *testing.T) {
	st := newTZUser()
	entered := make(chan struct{})
	p := &tzLooker{}
	p.fn = func(ctx context.Context, _ string) (string, error) {
		if p.lookups.Load() == 1 {
			close(entered)
			<-ctx.Done()
			return "", ctx.Err()
		}
		return "Europe/Bucharest", nil
	}
	n := &Notifier{store: st, poster: p}
	leaderCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lerr, werr := tzJoinedWaiter(leaderCtx, t, n, uuid.New(), entered, false, false, cancel)
	if !errors.Is(lerr, context.Canceled) {
		t.Fatalf("leader err = %v, want its own cancellation", lerr)
	}
	if werr != nil {
		t.Fatalf("waiter err = %v, want its own fetch to succeed", werr)
	}
	if p.lookups.Load() != 2 {
		t.Fatalf("%d lookups, want the waiter's own after the leader's", p.lookups.Load())
	}
	if sets, records := st.counts(); sets != 1 || records != 0 || st.tz.String != "Europe/Bucharest" {
		t.Fatalf("sets %d records %d tz %+v, want only the waiter's answer stored", sets, records, st.tz)
	}
}

// deadlineCtx is cancellable by the test and reports its end as a deadline, as a handler's bound
// would, without the test racing a real timer.
type deadlineCtx struct {
	context.Context
}

func (c deadlineCtx) Err() error {
	if c.Context.Err() != nil {
		return context.DeadlineExceeded
	}
	return nil
}

// A leader whose own deadline ended it records an attempt; that stamp must not stop a live,
// unforced waiter from fetching the zone (it would otherwise skip as "attempted under 24 h ago"
// and leave the owner on the UTC fallback).
func TestRefreshUserTZWaiterFetchesPastTheLeadersDeadlineStamp(t *testing.T) {
	st := newTZUser()
	entered := make(chan struct{})
	p := &tzLooker{}
	p.fn = func(ctx context.Context, _ string) (string, error) {
		if p.lookups.Load() == 1 {
			close(entered)
			<-ctx.Done()
			return "", ctx.Err()
		}
		return "Europe/Bucharest", nil
	}
	n := &Notifier{store: st, poster: p}
	inner, cancel := context.WithCancel(context.Background())
	defer cancel()
	lerr, werr := tzJoinedWaiter(deadlineCtx{inner}, t, n, uuid.New(), entered, false, false, cancel)
	if !errors.Is(lerr, context.DeadlineExceeded) {
		t.Fatalf("leader err = %v, want its own deadline", lerr)
	}
	if werr != nil {
		t.Fatalf("waiter err = %v", werr)
	}
	if p.lookups.Load() != 2 || st.tz.String != "Europe/Bucharest" {
		t.Fatalf("lookups %d tz %+v, want the waiter to fetch and store the zone", p.lookups.Load(), st.tz)
	}
	if sets, records := st.counts(); sets != 1 || records != 1 {
		t.Fatalf("sets %d records %d, want the leader's attempt and the waiter's answer", sets, records)
	}
}

// The look-past applies to the leader's own deadline stamp only: a stamp written since (a success, or
// a real Slack failure) keeps its cooldown.
func TestRefreshUserTZLooksPastOnlyTheLeadersDeadlineStamp(t *testing.T) {
	st := newTZUser()
	deadline := tzTime(time.Now().Add(-time.Minute))
	st.fetched, st.forID = deadline, pgtype.Text{String: "U1", Valid: true}
	p := &tzLooker{fn: answerTZ("Europe/Bucharest")}
	n := &Notifier{store: st, poster: p}

	other := tzTime(deadline.Time.Add(-time.Second))
	if err := n.refreshUserTZ(context.Background(), uuid.New(), false, other, &tzFlight{}); err != nil || p.lookups.Load() != 0 {
		t.Fatalf("another stamp's cooldown was bypassed: err=%v lookups=%d", err, p.lookups.Load())
	}
	if err := n.refreshUserTZ(context.Background(), uuid.New(), false, deadline, &tzFlight{}); err != nil || p.lookups.Load() != 1 {
		t.Fatalf("the leader's deadline stamp held the fetch: err=%v lookups=%d", err, p.lookups.Load())
	}
}

// A waiter whose own re-read of the link fails cannot tell that the link is unchanged, so it does
// not take the leader's result: it asks for itself. Its own read then decides: a read that works
// finds the leader's fresh attempt (no second lookup), one that fails is the waiter's own error and
// not the leader's success.
func TestRefreshUserTZWaiterDoesNotTakeTheLeadersResultWhenItsReReadFails(t *testing.T) {
	boom := errors.New("database unavailable")
	for _, tc := range []struct {
		name       string
		getErrs    map[int]error
		wantWaiter error
		wantGets   int
	}{
		// call 1 is the leader's read, call 2 the waiter's re-read in flightServes, call 3 the
		// waiter's own read after it leads a flight of its own.
		{"its own read then works", map[int]error{2: boom}, nil, 3},
		{"its own read fails too", map[int]error{2: boom, 3: boom}, boom, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newTZUser()
			st.getErrs = tc.getErrs
			entered, release := make(chan struct{}), make(chan struct{})
			p := &tzLooker{}
			p.fn = func(context.Context, string) (string, error) {
				if p.lookups.Load() == 1 {
					close(entered)
					<-release
				}
				return "Europe/Bucharest", nil
			}
			n := &Notifier{store: st, poster: p}
			lerr, werr := tzJoinedWaiter(context.Background(), t, n, uuid.New(), entered, false, false, func() { close(release) })
			if lerr != nil {
				t.Fatalf("leader err = %v, want its own fetch to succeed", lerr)
			}
			if tc.wantWaiter == nil && werr != nil || tc.wantWaiter != nil && !errors.Is(werr, tc.wantWaiter) {
				t.Fatalf("waiter err = %v, want %v", werr, tc.wantWaiter)
			}
			if st.gets != tc.wantGets {
				t.Fatalf("reads = %d, want %d (the leader's, the waiter's failed re-read and the waiter's own)", st.gets, tc.wantGets)
			}
			if sets, records := st.counts(); p.lookups.Load() != 1 || sets != 1 || records != 0 {
				t.Fatalf("lookups %d sets %d records %d, want only the leader's fetch", p.lookups.Load(), sets, records)
			}
		})
	}
}

// A forced waiter is not served by a flight whose leader did not force (its fetch may have been
// skipped by the daily cadence, or may predate the trigger); a flight whose leader forced already
// did what the waiter asked, and an unforced waiter is served by either.
func TestRefreshUserTZForcedWaiterRerunsOnlyForAnUnforcedLeader(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		leaderForce, waiterForce bool
		lookups                  int64
	}{
		{"forced waiter, unforced leader", false, true, 2},
		{"unforced waiter, unforced leader", false, false, 1},
		{"forced waiter, forced leader", true, true, 1},
		{"unforced waiter, forced leader", true, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newTZUser()
			entered, release := make(chan struct{}), make(chan struct{})
			p := &tzLooker{}
			p.fn = func(context.Context, string) (string, error) {
				if p.lookups.Load() == 1 {
					close(entered)
					<-release
				}
				return "Europe/Bucharest", nil
			}
			n := &Notifier{store: st, poster: p}
			lerr, werr := tzJoinedWaiter(context.Background(), t, n, uuid.New(), entered, tc.leaderForce, tc.waiterForce,
				func() { close(release) })
			if lerr != nil || werr != nil {
				t.Fatalf("leader err %v, waiter err %v", lerr, werr)
			}
			if got := p.lookups.Load(); got != tc.lookups {
				t.Fatalf("%d lookups, want %d", got, tc.lookups)
			}
		})
	}
}

// A waiter on a link that did not change shares the leader's failure, and the one attempt it
// recorded: it does not look the zone up again.
func TestRefreshUserTZWaiterSharesTheLeadersFailureOnTheSameLink(t *testing.T) {
	boom := errors.New("slack is down")
	st := newTZUser()
	entered, release := make(chan struct{}), make(chan struct{})
	p := &tzLooker{}
	p.fn = func(context.Context, string) (string, error) {
		close(entered)
		<-release
		return "", boom
	}
	n := &Notifier{store: st, poster: p}
	lerr, werr := tzJoinedWaiter(context.Background(), t, n, uuid.New(), entered, false, false, func() { close(release) })
	if !errors.Is(lerr, boom) || !errors.Is(werr, boom) {
		t.Fatalf("leader err %v, waiter err %v, want both to be the lookup failure", lerr, werr)
	}
	if sets, records := st.counts(); p.lookups.Load() != 1 || sets != 0 || records != 1 {
		t.Fatalf("lookups %d sets %d records %d, want one lookup and one recorded attempt", p.lookups.Load(), sets, records)
	}
}

// Flights are per user.
func TestRefreshUserTZFlightsArePerUser(t *testing.T) {
	st := newTZUser()
	entered, release := make(chan struct{}), make(chan struct{})
	p := &tzLooker{}
	p.fn = func(context.Context, string) (string, error) {
		if p.lookups.Load() == 1 {
			close(entered)
			<-release
		}
		return "Europe/Bucharest", nil
	}
	n := &Notifier{store: st, poster: p}
	var releaseOnce sync.Once
	unpark := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unpark) // a failed assertion must not leave the first lookup parked
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- n.RefreshUserTZ(context.Background(), uuid.New(), true) }()
	awaitTZ(t, entered, "the first user's lookup")
	go func() { second <- n.RefreshUserTZ(context.Background(), uuid.New(), true) }()
	if err := awaitTZ(t, second, "another user's refresh while the first is in flight"); err != nil || p.lookups.Load() != 2 {
		t.Fatalf("another user waited on the flight: err=%v lookups=%d", err, p.lookups.Load())
	}
	unpark()
	if err := awaitTZ(t, first, "the first user's refresh"); err != nil {
		t.Fatal(err)
	}
}

// Without the store slice or a poster that can look a zone up, RefreshUserTZ does nothing.
func TestRefreshUserTZNeedsItsCollaborators(t *testing.T) {
	st := newTZUser()
	if err := (&Notifier{store: st, poster: &fakePoster{}}).RefreshUserTZ(context.Background(), uuid.New(), true); err != nil {
		t.Fatal(err)
	}
	if st.gets != 0 {
		t.Fatal("read the store although the poster cannot look a zone up")
	}
	p := &tzLooker{fn: answerTZ("Europe/Bucharest")}
	if err := (&Notifier{store: struct{ NotifierStore }{}, poster: p}).RefreshUserTZ(context.Background(), uuid.New(), true); err != nil || p.lookups.Load() != 0 {
		t.Fatalf("a store without the zone statements: err=%v lookups=%d", err, p.lookups.Load())
	}
}

// The store slice is found on the preferences store when the notifier's store lacks it.
type tzPrefsStore struct {
	NotifyPrefsStore
	*tzFakeStore
}

func TestRefreshUserTZFindsTheStoreOnThePrefsStore(t *testing.T) {
	st := newTZUser()
	p := &tzLooker{fn: answerTZ("Europe/Bucharest")}
	n := &Notifier{store: struct{ NotifierStore }{}, prefs: tzPrefsStore{tzFakeStore: st}, poster: p}
	if err := n.RefreshUserTZ(context.Background(), uuid.New(), false); err != nil || p.lookups.Load() != 1 {
		t.Fatalf("err=%v lookups=%d", err, p.lookups.Load())
	}
}

// The production poster's lookup: users.info for the Slack id, the tz field out.
func TestSlackPosterLookupUserTZ(t *testing.T) {
	var path, user string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		path, user = r.URL.Path, r.Form.Get("user")
		w.Header().Set("Content-Type", "application/json")
		if user == "U404" {
			_, _ = w.Write([]byte(`{"ok":false,"error":"user_not_found"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"user":{"id":"U1","tz":"Europe/Bucharest"}}`))
	}))
	t.Cleanup(srv.Close)
	p := NewPoster(func(context.Context) (string, error) { return "xoxb-test", nil }, srv.Client(), nil).(*slackPoster)
	p.apiURL = srv.URL
	tz, err := p.LookupUserTZ(context.Background(), "U1")
	if err != nil || tz != "Europe/Bucharest" || path != "/users.info" || user != "U1" {
		t.Fatalf("tz=%q err=%v path=%q user=%q", tz, err, path, user)
	}
	if _, err := p.LookupUserTZ(context.Background(), "U404"); err == nil {
		t.Fatal("an ok:false answer must be an error")
	}
	// A poster whose token cannot be read has no zone to report.
	p.botToken = func(context.Context) (string, error) { return "", errors.New("no token") }
	if _, err := p.LookupUserTZ(context.Background(), "U1"); err == nil {
		t.Fatal("expected the token error")
	}
}

// pausingWaiterCtx is a waiter's context that parks inside its first join (until release) and
// reports its second join, so a test can let another caller start a flight in between.
type pausingWaiterCtx struct {
	context.Context
	joined, release, joinedAgain chan struct{}
	calls                        int
}

func (c *pausingWaiterCtx) Done() <-chan struct{} {
	c.calls++
	switch c.calls {
	case 1:
		close(c.joined)
		<-c.release
	case 2:
		close(c.joinedAgain)
	}
	return c.Context.Done()
}

// interimReadTZStore parks the read of the caller whose context is interim, so a waiter can join
// that caller's flight before it decides anything.
type interimReadTZStore struct {
	*tzFakeStore
	interim       context.Context
	read, release chan struct{}
}

func (s *interimReadTZStore) GetSlackNotifyContext(ctx context.Context, id uuid.UUID) (store.GetSlackNotifyContextRow, error) {
	if ctx == s.interim {
		close(s.read)
		<-s.release
	}
	return s.tzFakeStore.GetSlackNotifyContext(ctx, id)
}

// After a leader's deadline, a fresh unforced caller can lead the next flight before the original
// waiter does. That caller skips the lookup on the deadline stamp; the waiter must not take its nil
// as an answer while the stamp it may look past is still the one on record.
func TestRefreshUserTZDeadlineWaiterDoesNotTakeAnInterveningCooldownSkip(t *testing.T) {
	interim, cancelInterim := context.WithCancel(context.Background())
	defer cancelInterim()
	st := &interimReadTZStore{newTZUser(), interim, make(chan struct{}), make(chan struct{})}
	p := &tzLooker{}
	lookup := make(chan struct{})
	p.fn = func(ctx context.Context, _ string) (string, error) {
		if p.lookups.Load() == 1 {
			close(lookup)
			<-ctx.Done()
			return "", ctx.Err()
		}
		return "Europe/Bucharest", nil
	}
	n := &Notifier{store: st, poster: p}
	user := uuid.New()
	leaderCtx, expire := context.WithCancel(context.Background())
	defer expire()
	leader, waiter, newcomer := make(chan error, 1), make(chan error, 1), make(chan error, 1)
	go func() { leader <- n.RefreshUserTZ(deadlineCtx{leaderCtx}, user, false) }()
	awaitTZ(t, lookup, "leader lookup")
	wctx := &pausingWaiterCtx{Context: context.Background(), joined: make(chan struct{}), release: make(chan struct{}), joinedAgain: make(chan struct{})}
	releaseWaiter, releaseRead := sync.OnceFunc(func() { close(wctx.release) }), sync.OnceFunc(func() { close(st.release) })
	t.Cleanup(releaseWaiter)
	t.Cleanup(releaseRead)
	go func() { waiter <- n.RefreshUserTZ(wctx, user, false) }()
	awaitTZ(t, wctx.joined, "waiter to join deadline leader")
	expire()
	if err := awaitTZ(t, leader, "leader deadline"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	go func() { newcomer <- n.RefreshUserTZ(interim, user, false) }()
	awaitTZ(t, st.read, "intervening flight to begin its read")
	releaseWaiter()
	awaitTZ(t, wctx.joinedAgain, "waiter to join intervening flight")
	releaseRead()
	if err := awaitTZ(t, newcomer, "intervening flight"); err != nil {
		t.Fatal(err)
	}
	if err := awaitTZ(t, waiter, "original waiter"); err != nil {
		t.Fatal(err)
	}
	if p.lookups.Load() != 2 || st.tz.String != "Europe/Bucharest" {
		t.Fatalf("waiter did not refresh after the deadline: lookups=%d zone=%q", p.lookups.Load(), st.tz.String)
	}
}
