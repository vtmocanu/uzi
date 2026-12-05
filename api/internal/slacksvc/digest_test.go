package slacksvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The daily digest at the notifier (PRD #4850 M2): which owners and dates the scheduler selects, what
// the drain re-checks, the lateness rule, the claim and its outcomes. The store is the in-memory
// fakeSched, the poster runs the real in-poster pacer on a fake clock (scheduled_fakes_test.go).
//
// Every test here is red on the base commit because the digest does not exist there: the scheduler
// has no digest selector or event and the notifier no DigestSource. The tests whose red is less
// obvious (the order of the lateness check, sparse paging, the set-at guard, the oldest-date rule,
// the empty rule, the release of a late digest, ambiguity) were also run against a scratch-export
// mutant of the production code that removes exactly that rule, each going red alone.

// digestDue is when the 08:30 Europe/Bucharest digest of Tuesday 2026-12-01 falls due.
var digestDue = time.Date(2026, 12, 1, 6, 30, 0, 0, time.UTC)

// fakeDigestSource is the DigestSource: fixed data, an error, and a hook run at the start of a read.
type fakeDigestSource struct {
	mu    sync.Mutex
	data  DigestData
	err   error
	hook  func()
	calls int
}

func (f *fakeDigestSource) Digest(_ context.Context, _ uuid.UUID) (DigestData, error) {
	if f.hook != nil {
		f.hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.data, f.err
}

// digestEnv is a scheduler environment for one owner with a digest at 08:30 in Bucharest, set before
// the first slot of the tests, and a source holding one plan gate that has waited nine hours.
type digestEnv struct {
	*schedEnv
	src *fakeDigestSource
}

func waitingGate(now time.Time, hours int) apitypes.RunListItemDTO {
	d := homeGate(1, 2)
	d.StatusSince = tp(now.Add(-time.Duration(hours) * time.Hour))
	return d
}

func newDigestEnv(t *testing.T, now time.Time) *digestEnv {
	t.Helper()
	e := &digestEnv{src: &fakeDigestSource{}}
	e.schedEnv = newSchedEnv(t, schedOpts{row: quietContext(false), now: now})
	e.fs.addDigestOwner(parityUser, 8, 30, "Europe/Bucharest", time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	e.src.data = DigestData{Decisions: []apitypes.RunListItemDTO{waitingGate(now, 9)}}
	WithDigestSource(e.src)(e.n)
	return e
}

// setDigest changes the owner's digest time as a settings save would: the drain's next read and the
// scan both see it.
func (e *digestEnv) setDigest(hh, mm int, tz string, setAt time.Time) {
	e.fs.mu.Lock()
	defer e.fs.mu.Unlock()
	row := e.fs.ctxByUser[parityUser]
	row.DigestAt, row.DigestSetAt, row.FencedTz = clockTime(hh, mm), tstzOrNull(setAt), tz
	e.fs.ctxByUser[parityUser] = row
	for i := range e.fs.digestOwners {
		if e.fs.digestOwners[i].user == parityUser {
			e.fs.digestOwners[i].digestAt, e.fs.digestOwners[i].setAt, e.fs.digestOwners[i].tz = row.DigestAt, setAt, tz
		}
	}
}

// offered runs one digest selection and returns the events it enqueued, without handling them.
func (e *digestEnv) offered() []schedEvent {
	e.t.Helper()
	e.s.recovered = true
	e.s.selectDigest(context.Background())
	return e.queued()
}

func (e *digestEnv) queued() []schedEvent {
	var out []schedEvent
	for {
		select {
		case ev := <-e.s.ch:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func digestSlots(evs []schedEvent) []string {
	out := make([]string, 0, len(evs))
	for _, ev := range evs {
		out = append(out, ev.slot)
	}
	return out
}

// notice adds the row a Digest-only notification leaves: route digest, no window.
func (e *digestEnv) notice(kind, title string) *fsItem {
	id := uuid.New()
	if title != "" {
		e.fs.titles[id] = title
	}
	it := e.fs.add(parityUser, uuid.Nil, "automation", keyNotification(id), kind, time.Time{})
	it.route = routeDigest
	return it
}

// counter adds the digest overflow counter row.
func (e *digestEnv) counter(folded int32) uuid.UUID {
	id := uuid.New()
	e.fs.mu.Lock()
	e.fs.items = append(e.fs.items, &fsItem{id: id, user: parityUser, class: "overflow", key: "overflow:digest", route: routeDigest, kind: "overflow", folded: folded, created: e.clock.now()})
	e.fs.mu.Unlock()
	return id
}

func (e *digestEnv) digestSends() []*fsSend { return e.fs.sendsOf(parityUser, kindDigest) }

func (e *digestEnv) onlyDigest() *fsSend {
	e.t.Helper()
	s := e.digestSends()
	if len(s) != 1 {
		e.t.Fatalf("want one digest claim, have %d", len(s))
	}
	return s[0]
}

// --- selection

func TestDigestSelectionBounds(t *testing.T) {
	at := func(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, time.UTC) }
	type send struct {
		slot, state string
		attempts    int32
	}
	for _, tc := range []struct {
		name  string
		now   time.Time
		setAt time.Time
		sends []send
		want  []string
	}{
		{"before the due instant nothing is selected", digestDue.Add(-time.Second), at(1, 0, 0), []send{{"2026-11-30", "posted", 1}}, nil},
		{"at the due instant the date is selected", digestDue, at(1, 0, 0), []send{{"2026-11-30", "posted", 1}}, []string{"2026-12-01"}},
		{"the 48 hour bound excludes a due instant exactly 48 h old, the oldest remaining date wins",
			at(3, 6, 31), at(1, 0, 0), nil, []string{"2026-12-02"}},
		{"a due instant just inside 48 h is eligible and is the oldest",
			at(3, 6, 29), at(1, 0, 0), nil, []string{"2026-12-01"}},
		{"a date after the latest recorded slot is eligible, earlier dates are not",
			at(3, 7, 0), at(1, 0, 0), []send{{"2026-12-02", "posted", 1}}, []string{"2026-12-03"}},
		{"the latest slot failed definite below three attempts is retried first",
			at(3, 7, 0), at(1, 0, 0), []send{{"2026-12-02", "failed_definite", 2}}, []string{"2026-12-02"}},
		{"the latest slot failed definite three times is final",
			at(2, 7, 0), at(1, 0, 0), []send{{"2026-12-02", "failed_definite", 3}}, nil},
		{"posted is final", at(2, 7, 0), at(1, 0, 0), []send{{"2026-12-02", "posted", 1}}, nil},
		{"ambiguous is final", at(2, 7, 0), at(1, 0, 0), []send{{"2026-12-02", "ambiguous", 1}}, nil},
		{"skipped_empty is final", at(2, 7, 0), at(1, 0, 0), []send{{"2026-12-02", "skipped_empty", 1}}, nil},
		{"skipped_late is final", at(2, 7, 0), at(1, 0, 0), []send{{"2026-12-02", "skipped_late", 1}}, nil},
		{"an owner with a claimed digest is in flight", at(3, 7, 0), at(1, 0, 0), []send{{"2026-12-02", "claimed", 1}}, nil},
		{"an owner with a sending digest is in flight", at(3, 7, 0), at(1, 0, 0), []send{{"2026-12-02", "sending", 1}}, nil},
		// 08:30 set at 10:00 local (08:00Z): today's 08:30 is before the change, so nothing is owed today.
		{"a time set after today's due instant sends nothing today", at(2, 12, 0), at(2, 8, 0), nil, nil},
		{"and sends tomorrow", at(3, 6, 30), at(2, 8, 0), nil, []string{"2026-12-03"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newDigestEnv(t, tc.now)
			e.setDigest(8, 30, "Europe/Bucharest", tc.setAt)
			for _, s := range tc.sends {
				e.fs.addSend(parityUser, kindDigest, s.slot, s.state, s.attempts)
			}
			got := digestSlots(e.offered())
			if !slices.Equal(got, tc.want) {
				t.Fatalf("selected %v, want %v", got, tc.want)
			}
		})
	}
}

// A zone that is missing, unknown or "Local" is UTC; a real zone reads the time in that zone.
func TestDigestSelectionZones(t *testing.T) {
	prior := func(e *digestEnv) { e.fs.addSend(parityUser, kindDigest, "2026-11-30", "posted", 1) }
	t.Run("missing, invalid and Local zones read the time as UTC", func(t *testing.T) {
		for _, tz := range []string{"", "Not/AZone", "Local"} {
			e := newDigestEnv(t, time.Date(2026, 12, 1, 8, 29, 0, 0, time.UTC))
			e.setDigest(8, 30, tz, time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
			prior(e)
			if got := e.offered(); len(got) != 0 {
				t.Fatalf("zone %q: selected %v at 08:29Z, want nothing before 08:30 UTC", tz, digestSlots(got))
			}
			e = newDigestEnv(t, time.Date(2026, 12, 1, 8, 30, 0, 0, time.UTC))
			e.setDigest(8, 30, tz, time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
			prior(e)
			got := e.offered()
			if len(got) != 1 || got[0].slot != "2026-12-01" || !got[0].due.Equal(time.Date(2026, 12, 1, 8, 30, 0, 0, time.UTC)) {
				t.Fatalf("zone %q: selected %+v, want 2026-12-01 due 08:30Z", tz, got)
			}
		}
	})
	t.Run("a zone ahead of UTC offers the oldest of two due local dates", func(t *testing.T) {
		// 08:30 in Pacific/Kiritimati (UTC+14): at 12:00Z on Dec 4 it is already Dec 5 locally. The dates
		// Dec 3 (due Dec 2 18:30Z) and Dec 4 (due Dec 3 18:30Z) are both due and unsent.
		e := newDigestEnv(t, time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC))
		e.setDigest(8, 30, "Pacific/Kiritimati", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
		got := e.offered()
		if len(got) != 1 || got[0].slot != "2026-12-03" || !got[0].due.Equal(time.Date(2026, 12, 2, 18, 30, 0, 0, time.UTC)) {
			t.Fatalf("selected %+v, want the oldest local date 2026-12-03 due 2026-12-02 18:30Z", got)
		}
	})
	t.Run("an owner with two unsent due dates is offered the oldest", func(t *testing.T) {
		e := newDigestEnv(t, time.Date(2026, 12, 2, 7, 0, 0, 0, time.UTC))
		e.setDigest(8, 30, "Europe/Bucharest", time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
		got := e.offered()
		if len(got) != 1 || got[0].slot != "2026-12-01" {
			t.Fatalf("selected %+v, want only the oldest date 2026-12-01", got)
		}
	})
}

// 03:30 in Europe/Bucharest does not exist on 2026-03-29 (the clocks jump 03:00 to 04:00) and happens
// twice on 2026-10-25: the first is due at the end of the gap, the second once.
func TestDigestSelectionAcrossDaylightSavingChanges(t *testing.T) {
	t.Run("spring forward: due at the end of the gap", func(t *testing.T) {
		e := newDigestEnv(t, time.Date(2026, 3, 29, 0, 59, 59, 0, time.UTC))
		e.setDigest(3, 30, "Europe/Bucharest", time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
		e.fs.addSend(parityUser, kindDigest, "2026-03-28", "posted", 1)
		if got := e.offered(); len(got) != 0 {
			t.Fatalf("selected %+v one second before the gap ends", got)
		}
		e = newDigestEnv(t, time.Date(2026, 3, 29, 1, 0, 0, 0, time.UTC))
		e.setDigest(3, 30, "Europe/Bucharest", time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
		e.fs.addSend(parityUser, kindDigest, "2026-03-28", "posted", 1)
		got := e.offered()
		if len(got) != 1 || got[0].slot != "2026-03-29" || !got[0].due.Equal(time.Date(2026, 3, 29, 1, 0, 0, 0, time.UTC)) {
			t.Fatalf("selected %+v, want 2026-03-29 due 01:00Z", got)
		}
	})
	t.Run("fall back: sent once, at the first 03:30", func(t *testing.T) {
		e := newDigestEnv(t, time.Date(2026, 10, 25, 0, 29, 59, 0, time.UTC))
		e.setDigest(3, 30, "Europe/Bucharest", time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
		e.fs.addSend(parityUser, kindDigest, "2026-10-24", "posted", 1)
		if got := e.offered(); len(got) != 0 {
			t.Fatalf("selected %+v before the first 03:30", got)
		}
		e.setNow(time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC))
		e.tick()
		if len(e.summaries()) != 1 {
			t.Fatalf("digests at 00:30Z = %d, want 1", len(e.summaries()))
		}
		e.setNow(time.Date(2026, 10, 25, 1, 30, 0, 0, time.UTC)) // the repeated 03:30
		e.tick()
		if len(e.summaries()) != 1 {
			t.Fatalf("digests after the repeated hour = %d, want still 1", len(e.summaries()))
		}
		if s := e.fs.sendsOf(parityUser, kindDigest); s[len(s)-1].slot != "2026-10-25" || s[len(s)-1].state != "posted" {
			t.Fatalf("the slot is the local date: %+v", s[len(s)-1])
		}
	})
}

// A due owner behind more than one page of owners with nothing due is still found: the due test runs
// over every page, and the page size only bounds one read.
func TestDigestSelectionPagesThroughEveryOwner(t *testing.T) {
	e := newDigestEnv(t, digestDue.Add(time.Hour))
	e.fs.digestOwners, e.fs.ctxByUser = nil, nil
	// 450 owners whose digest was set a minute ago (nothing is owed yet), and one due owner whose id
	// sorts last.
	for i := 0; i < 450; i++ {
		id := uuid.MustParse(fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1))
		e.fs.addDigestOwner(id, 8, 30, "Europe/Bucharest", e.clock.now().Add(-time.Minute))
	}
	last := uuid.MustParse("ffffffff-ffff-4fff-8fff-ffffffffffff")
	e.fs.addDigestOwner(last, 8, 30, "Europe/Bucharest", time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	got := e.offered()
	if len(got) != 1 || got[0].owner != last {
		t.Fatalf("offered %+v, want only the due owner behind the first two pages", got)
	}
	if n := len(e.fs.digestPages); n != 3 || e.fs.digestPages[0] != uuid.Nil {
		t.Fatalf("pages read = %v, want 3 starting from the zero id (451 owners, pages of %d)", e.fs.digestPages, schedDigestPage)
	}
}

// At most 100 owners are offered a digest per tick, oldest due first; an owner already queued does not
// use up the cap, so the owners behind a slow pacer are not starved.
func TestDigestSelectionTakesAHundredOldestDueFirst(t *testing.T) {
	e := newDigestEnv(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	e.fs.digestOwners, e.fs.ctxByUser = nil, nil
	owners := make([]uuid.UUID, 150)
	for i := range owners {
		owners[i] = uuid.New()
		// digest times 00:00, 00:01, ...: owner i is due i minutes after midnight UTC.
		e.fs.addDigestOwner(owners[i], i/60, i%60, "", time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
		e.fs.addSend(owners[i], kindDigest, "2026-11-30", "posted", 1)
	}
	first := e.offered()
	if len(first) != 100 {
		t.Fatalf("offered %d owners, want 100", len(first))
	}
	for i, ev := range first {
		if ev.owner != owners[i] {
			t.Fatalf("event %d is for owner %d's due time: oldest due must go first", i, slices.Index(owners, ev.owner))
		}
	}
	second := e.offered() // the first hundred are still queued: the rest is offered
	if len(second) != 50 {
		t.Fatalf("second selection offered %d, want the remaining 50", len(second))
	}
	rest := owners[100:]
	for i, ev := range second {
		if ev.owner != rest[i] {
			t.Fatalf("second event %d out of order", i)
		}
	}
}

// The digest selector has its own cap: more than a hundred quiet-hours candidates keep the flush's
// rotation and cap, and the digests are still offered in the same tick. The flush candidates are
// ranked by the store's rotation (least recently checked first), which here differs from due order:
// the first fifty owners were checked a moment ago, so the hundred the store returns are the LAST
// hundred by due time, and those, not the hundred oldest due, are offered.
func TestDigestSelectionIsNotCutByTheFlushCap(t *testing.T) {
	e := newDigestEnv(t, quietAfter)
	e.fs.digestOwners, e.fs.ctxByUser = nil, nil
	base := quietWindowEnd.Add(-48 * time.Hour)
	flushOwners := make([]uuid.UUID, 150)
	for i := range flushOwners {
		flushOwners[i] = uuid.New()
		it := e.fs.add(flushOwners[i], uuid.Nil, "automation", "notif:"+uuid.NewString(), "judge_review", base.Add(time.Duration(i)*time.Minute))
		if i < 50 {
			it.checkedAt = quietAfter // recently checked: the rotation puts these owners last
		}
	}
	digestOwners := make([]uuid.UUID, 5)
	for i := range digestOwners {
		digestOwners[i] = uuid.New()
		e.fs.addDigestOwner(digestOwners[i], 5, i, "", time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
		e.fs.addSend(digestOwners[i], kindDigest, "2026-12-01", "posted", 1)
	}
	e.fs.addSend(uuid.New(), kindDigest, "2026-12-01", "posted", 1)
	// Today's slot (2026-12-02 05:00Z..05:04Z) is due at quietAfter (06:30Z).
	e.s.tick(context.Background())
	var flush, digest []uuid.UUID
	for _, ev := range e.queued() {
		switch ev.kind {
		case schedFlush:
			flush = append(flush, ev.owner)
		case schedDigest:
			digest = append(digest, ev.owner)
		}
	}
	var returned []uuid.UUID
	for _, r := range e.fs.flushReturned {
		returned = append(returned, r.UserID)
	}
	if len(returned) != 100 || slices.Equal(returned, flushOwners[:100]) {
		t.Fatalf("fixture: the store returned %d owners, want a hundred that are not the oldest hundred by due time", len(returned))
	}
	if !slices.Equal(flush, returned) || !slices.Equal(flush, flushOwners[50:]) {
		t.Fatalf("flush owners offered differ from what the store returned (%d offered, %d returned): the flush keeps its rotation and cap", len(flush), len(returned))
	}
	if !slices.Equal(digest, digestOwners) {
		t.Fatalf("digest owners offered = %d, want all 5 beside the 100 flushes", len(digest))
	}
}

// A full drain channel ends the offering of the tick: the remaining owners would each be dropped and
// each log a warning, and a full channel (unlike a duplicate key) is no reason to skip to the next owner.
// Nothing is lost by stopping, because selection is state-derived and the next tick offers them again.
func TestDigestSelectionStopsAtAFullQueue(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	for i := 0; i < 5; i++ {
		e.fs.addDigestOwner(uuid.New(), 5, i, "", time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	}
	for i := 0; i < schedQueue; i++ {
		e.s.ch <- schedEvent{kind: schedRepair, owner: uuid.New()}
	}
	var logs strings.Builder
	e.n.logger = slog.New(slog.NewTextHandler(&logs, nil))

	e.s.recovered = true
	e.s.selectDigest(context.Background())
	if got := strings.Count(logs.String(), "queue full"); got != 1 {
		t.Fatalf("queue-full warnings = %d, want exactly one (the loop stops at the first drop):\n%s", got, logs.String())
	}
	if len(e.s.ch) != schedQueue {
		t.Fatalf("queue holds %d events, want only the %d fillers", len(e.s.ch), schedQueue)
	}
	if len(e.s.queued) != 0 {
		t.Fatalf("a dropped digest event must free its dedupe key: %v", e.s.queued)
	}

	// Once the drain has made room, the next tick offers every owner again.
	for len(e.s.ch) > 0 {
		<-e.s.ch
	}
	if got := len(e.offered()); got != 6 {
		t.Fatalf("offered %d digests after the queue drained, want all 6 owners", got)
	}
}

func TestDigestSelectionRunsOnlyAfterARecoveryAndWithASource(t *testing.T) {
	t.Run("recovery failing", func(t *testing.T) {
		e := newDigestEnv(t, digestDue)
		e.fs.errs["RecoverSlackSends"] = errors.New("database unavailable")
		e.tick()
		if e.fs.callCount("ListSlackDigestOwners") != 0 || len(e.summaries()) != 0 {
			t.Fatalf("a digest was selected before any recovery succeeded: %v", e.fs.calls)
		}
		delete(e.fs.errs, "RecoverSlackSends")
		e.clock.advance(time.Minute)
		e.tick()
		if e.fs.callCount("ListSlackDigestOwners") == 0 || len(e.summaries()) != 1 {
			t.Fatalf("the first tick whose recovery succeeded must select the digest: %v", e.fs.calls)
		}
	})
	t.Run("no source", func(t *testing.T) {
		e := newDigestEnv(t, digestDue)
		e.n.digestSource = nil
		e.tick()
		if e.fs.callCount("ListSlackDigestOwners") != 0 || len(e.summaries()) != 0 {
			t.Fatalf("a digest was selected without a source: %v", e.fs.calls)
		}
	})
}

// The owner scan refreshes the zone of every owner it reads, as a drained read does.
func TestDigestScanStartsAZoneRefreshForAStaleOwner(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	e.fs.staleZone(parityUser)
	e.offered()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && e.sp.lookups.Load() < 1 {
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	if got := e.sp.lookups.Load(); got != 1 {
		t.Fatalf("zone fetches = %d, want 1", got)
	}
}

// --- the drain

func TestDigestIsPostedOnceAtTheOwnersTimeAndTheNextDayGetsItsOwn(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	e.rc.MrIid, e.rc.MrWebUrl = text8(12), txt("https://github.com/acme/api/pull/12")
	e.notice("schedule_error", "")
	e.tick()
	sums := e.summaries()
	if len(sums) != 1 || sums[0].channel != "D1" {
		t.Fatalf("digests = %+v, want one to the owner's DM", sums)
	}
	for _, want := range []string{"*Waiting on you (1)*", "⏸️ Plan ready · acme/api#4801 Task 1 title · 9 h · <https://uzi.example/runs/" + homeID(1) + "|Open in uzi>", "*Scheduled (latest fire each)*", "Schedule error"} {
		if !strings.Contains(sums[0].text, want) {
			t.Fatalf("the digest lacks %q:\n%s", want, sums[0].text)
		}
	}
	if sums[0].fallback != "Your uzi digest · Tuesday 1 Dec: 1 waiting on you" {
		t.Fatalf("fallback = %q", sums[0].fallback)
	}
	if !strings.Contains(sums[0].contextTx, "Last 7 days: 0 tokens") || !strings.Contains(sums[0].contextTx, "<https://uzi.example/settings|Notification settings>") {
		t.Fatalf("footer = %q", sums[0].contextTx)
	}
	s := e.onlyDigest()
	if s.slot != "2026-12-01" || s.state != "posted" || s.attempts != 1 || s.consumedN != 1 {
		t.Fatalf("send = %+v, want posted after one attempt, the notice consumed", s)
	}

	e.clock.advance(time.Minute)
	e.tick()
	if len(e.summaries()) != 1 {
		t.Fatalf("a final slot was sent again: %d digests", len(e.summaries()))
	}

	// The next day: one more digest, its own slot.
	e.setNow(digestDue.Add(24 * time.Hour))
	e.tick()
	if len(e.summaries()) != 2 {
		t.Fatalf("digests the next day = %d, want 2", len(e.summaries()))
	}
	if all := e.digestSends(); len(all) != 2 || all[1].slot != "2026-12-02" {
		t.Fatalf("sends = %+v", all)
	}
}

func finishedRow(n int, status string, ended time.Time) store.ListSlackDigestFinishedRunsRow {
	return store.ListSlackDigestFinishedRunsRow{
		ID: homeUUID(n), Status: status, IssueTitle: fmt.Sprintf("Finished %d", n), IssueIid: text8(int64(4900 + n)),
		RepoPath: txt("acme/api"), EndedAt: tstzOrNull(ended),
	}
}

func fireRow(slug string, fired time.Time, lf apitypes.LastFire) fsFire {
	raw, _ := json.Marshal(lf)
	return fsFire{
		user: parityUser, firedAt: fired,
		row: store.ListSlackDigestScheduleFiresRow{ID: uuid.New(), CatalogSlug: txt(slug), Target: "sweep", RepoPath: "acme/api", LastFire: raw},
	}
}

// The data windows are (after, upto]. Finished runs: upto is the claim's own claimed_at minus five
// minutes, after is claimed_at of the latest POSTED digest minus five minutes (the previous window's
// upto), else 24 hours before upto. Schedule fires: no lag, upto is claimed_at, after is claimed_at of
// the latest POSTED digest, else 24 hours before claimed_at.
func TestDigestDataWindows(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	claim1 := digestDue
	lag := 5 * time.Minute
	e.fs.finished = []fsFinished{
		{parityUser, finishedRow(1, "completed", claim1.Add(-25*time.Hour))},
		{parityUser, finishedRow(2, "completed", claim1.Add(-23*time.Hour))},
		{parityUser, finishedRow(3, "failed", claim1.Add(time.Hour))},
	}
	e.fs.fires = []fsFire{
		fireRow("old-fire", claim1.Add(-25*time.Hour), apitypes.LastFire{Matched: 0}),
		fireRow("fresh-fire", claim1.Add(-time.Hour), apitypes.LastFire{Matched: 0}),
	}
	e.tick()
	if len(e.fs.windows) != 2 {
		t.Fatalf("windows read = %+v", e.fs.windows)
	}
	for _, w := range e.fs.windows {
		wantAfter, wantUpto := claim1.Add(-lag-24*time.Hour), claim1.Add(-lag) // finished runs: lagged
		if w.call == "fires" {
			wantAfter, wantUpto = claim1.Add(-24*time.Hour), claim1 // schedule fires: no lag
		}
		if !w.after.Equal(wantAfter) || !w.upto.Equal(wantUpto) {
			t.Fatalf("first digest %s window = (%s, %s], want (%s, %s]", w.call, w.after, w.upto, wantAfter, wantUpto)
		}
	}
	text := e.summaries()[0].text
	if !strings.Contains(text, "Finished since the last digest (1)") || !strings.Contains(text, "Finished 2") || strings.Contains(text, "Finished 1") || strings.Contains(text, "Finished 3") {
		t.Fatalf("finished section:\n%s", text)
	}
	if !strings.Contains(text, "fresh-fire") || strings.Contains(text, "old-fire") {
		t.Fatalf("scheduled section:\n%s", text)
	}

	// The next day the window starts at the posted digest's claim.
	claim2 := digestDue.Add(24 * time.Hour)
	e.fs.finished = append(e.fs.finished, fsFinished{parityUser, finishedRow(4, "cancelled", claim2.Add(-time.Hour))})
	e.setNow(claim2)
	e.tick()
	for _, w := range e.fs.windows[len(e.fs.windows)-2:] {
		wantAfter, wantUpto := claim1.Add(-lag), claim2.Add(-lag)
		if w.call == "fires" {
			wantAfter, wantUpto = claim1, claim2
		}
		if !w.after.Equal(wantAfter) || !w.upto.Equal(wantUpto) {
			t.Fatalf("second digest %s window = (%s, %s], want (%s, %s]", w.call, w.after, w.upto, wantAfter, wantUpto)
		}
	}
	// Run 3 ended an hour after the first claim: outside the first window, inside the second. Run 2 was
	// in the first and is not repeated.
	text = e.summaries()[1].text
	if !strings.Contains(text, "Finished since the last digest (2)") || !strings.Contains(text, "Finished 4") || !strings.Contains(text, "Finished 3") || strings.Contains(text, "Finished 2") {
		t.Fatalf("the second digest repeats or misses runs:\n%s", text)
	}
}

// A digest that only a late one skipped does not move the window: the cutoff is the latest POSTED one.
func TestDigestWindowIgnoresDigestsThatWereNotPosted(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	posted := e.fs.addSend(parityUser, kindDigest, "2026-11-29", "posted", 1)
	posted.claimedAt = digestDue.Add(-72 * time.Hour)
	skipped := e.fs.addSend(parityUser, kindDigest, "2026-11-30", "skipped_late", 1)
	skipped.claimedAt = digestDue.Add(-24 * time.Hour)
	e.tick()
	if n := len(e.summaries()); n != 1 || len(e.fs.windows) != 2 {
		t.Fatalf("posted %d digests, read windows %+v: want one digest over both windows", n, e.fs.windows)
	}
	for _, w := range e.fs.windows {
		want := posted.claimedAt.Add(-5 * time.Minute) // finished runs: the posted digest's claim minus the lag
		if w.call == "fires" {
			want = posted.claimedAt // schedule fires: the posted digest's claim itself
		}
		if !w.after.Equal(want) {
			t.Fatalf("%s window starts at %s, want %s", w.call, w.after, want)
		}
	}
}

// A run is stamped when its transaction STARTS (finished_at is now() of that transaction), so one
// stamped just before a digest's claim can commit after the digest's reads ran. Both edges of every
// finished-runs window therefore sit five minutes behind the claim, so such a run falls in the NEXT
// digest instead of in none: the windows are contiguous and the edge belongs to the earlier one
// ((after, upto]).
func TestDigestFinishedRunsWindowLagKeepsALateCommittingRunForTheNextDigest(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	claim1, claim2 := digestDue, digestDue.Add(24*time.Hour)
	e.fs.finished = []fsFinished{
		{parityUser, finishedRow(1, "completed", claim1.Add(-5*time.Minute))},             // on the first upto: first digest
		{parityUser, finishedRow(2, "completed", claim1.Add(-5*time.Minute+time.Second))}, // just past it: the second
		{parityUser, finishedRow(3, "completed", claim1.Add(-time.Minute))},               // one minute before the first claim: the second
		{parityUser, finishedRow(4, "failed", claim2.Add(-6*time.Minute))},                // before the second upto: the second
		{parityUser, finishedRow(5, "completed", claim2.Add(-time.Minute))},               // one minute before the second claim: the third
	}

	e.tick()
	first := e.summaries()[0].text
	if !strings.Contains(first, "Finished since the last digest (1)") || !strings.Contains(first, "Finished 1") {
		t.Fatalf("the first digest must hold exactly the run on its upto edge:\n%s", first)
	}
	for _, n := range []string{"Finished 2", "Finished 3", "Finished 4", "Finished 5"} {
		if strings.Contains(first, n) {
			t.Fatalf("the first digest holds %q, which was stamped inside the lag before its claim:\n%s", n, first)
		}
	}

	e.setNow(claim2)
	e.tick()
	second := e.summaries()[1].text
	if !strings.Contains(second, "Finished since the last digest (3)") {
		t.Fatalf("the second digest must hold the three runs between the two upto edges:\n%s", second)
	}
	for _, n := range []string{"Finished 2", "Finished 3", "Finished 4"} {
		if !strings.Contains(second, n) {
			t.Fatalf("the second digest lost %q (contiguity):\n%s", n, second)
		}
	}
	for _, n := range []string{"Finished 1", "Finished 5"} {
		if strings.Contains(second, n) {
			t.Fatalf("the second digest repeats or pre-empts %q:\n%s", n, second)
		}
	}
}

// The schedule fires window takes no lag. A schedule's fire is read from its single, overwritten
// last_fire, so one that fires more often than the five minute lag always has a last_fire newer than
// claim - 5 min: a lagged window would leave it out of every digest.
func TestDigestScheduleFiredTwoMinutesBeforeTheClaimIsInThatDigest(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	claim1, claim2 := digestDue, digestDue.Add(24*time.Hour)
	e.fs.fires = []fsFire{fireRow("every-two-minutes", claim1.Add(-2*time.Minute), apitypes.LastFire{Matched: 0})}
	e.tick()
	if first := e.summaries()[0].text; !strings.Contains(first, "every-two-minutes") {
		t.Fatalf("a schedule that fired 2 minutes before the claim is missing from that digest:\n%s", first)
	}

	// The same schedule a day later: its last_fire was overwritten by a fire 2 minutes before the second claim.
	e.fs.fires = []fsFire{fireRow("every-two-minutes", claim2.Add(-2*time.Minute), apitypes.LastFire{Matched: 0})}
	e.setNow(claim2)
	e.tick()
	if second := e.summaries()[1].text; !strings.Contains(second, "every-two-minutes") {
		t.Fatalf("the schedule is missing from the second digest too:\n%s", second)
	}
}

// The fires windows of two digests are contiguous with no lag: the first holds a fire up to and
// including its own claim, the second one from just after it up to and including its own claim, and
// no fire is in both or in neither.
func TestDigestScheduleFiresWindowsAreContiguousAcrossTwoDigests(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	claim1, claim2 := digestDue, digestDue.Add(24*time.Hour)
	e.fs.fires = []fsFire{
		fireRow("fire-day-before", claim1.Add(-24*time.Hour), apitypes.LastFire{}),               // on the first window's open edge: outside
		fireRow("fire-first-window", claim1.Add(-24*time.Hour+time.Second), apitypes.LastFire{}), // just inside it
		fireRow("fire-on-claim-1", claim1, apitypes.LastFire{}),                                  // on its closing edge: first
	}
	e.tick()
	first := e.summaries()[0].text
	for _, n := range []string{"fire-first-window", "fire-on-claim-1"} {
		if !strings.Contains(first, n) {
			t.Fatalf("the first digest lacks %q:\n%s", n, first)
		}
	}
	if strings.Contains(first, "fire-day-before") {
		t.Fatalf("the first digest reaches past its 24 hours:\n%s", first)
	}

	e.fs.fires = []fsFire{
		fireRow("fire-on-claim-1", claim1, apitypes.LastFire{}),                     // already reported
		fireRow("fire-after-claim-1", claim1.Add(time.Second), apitypes.LastFire{}), // just after: the second
		fireRow("fire-on-claim-2", claim2, apitypes.LastFire{}),                     // on its closing edge: the second
		fireRow("fire-after-claim-2", claim2.Add(time.Second), apitypes.LastFire{}), // the third
	}
	e.setNow(claim2)
	e.tick()
	second := e.summaries()[1].text
	for _, n := range []string{"fire-after-claim-1", "fire-on-claim-2"} {
		if !strings.Contains(second, n) {
			t.Fatalf("the second digest lost %q (contiguity):\n%s", n, second)
		}
	}
	for _, n := range []string{"fire-on-claim-1", "fire-after-claim-2"} {
		if strings.Contains(second, n) {
			t.Fatalf("the second digest repeats or pre-empts %q:\n%s", n, second)
		}
	}
}

// --- re-checks at the drain

func TestDigestDrainRechecksTheOwnersSettings(t *testing.T) {
	t.Run("turned off since the slot was selected", func(t *testing.T) {
		e := newDigestEnv(t, digestDue)
		evs := e.offered()
		if len(evs) != 1 {
			t.Fatalf("offered %v", evs)
		}
		e.fs.mu.Lock()
		row := e.fs.ctxByUser[parityUser]
		row.DigestAt, row.DigestSetAt = pgtype.Time{}, pgtype.Timestamptz{}
		e.fs.ctxByUser[parityUser] = row
		e.fs.mu.Unlock()
		e.n.handleScheduled(context.Background(), evs[0])
		if e.fs.callCount("ClaimAndOwnSlackSend") != 0 || len(e.summaries()) != 0 {
			t.Fatalf("a digest that was turned off was claimed or sent: %v", e.fs.calls)
		}
	})
	t.Run("moved later: not yet due", func(t *testing.T) {
		e := newDigestEnv(t, digestDue.Add(5*time.Minute))
		evs := e.offered()
		e.setDigest(9, 0, "Europe/Bucharest", time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
		e.n.handleScheduled(context.Background(), evs[0])
		if e.fs.callCount("ClaimAndOwnSlackSend") != 0 || len(e.summaries()) != 0 {
			t.Fatalf("a digest moved later was sent early: %v", e.fs.calls)
		}
	})
	t.Run("moved earlier after it was queued: that date is not owed", func(t *testing.T) {
		// 08:30 is queued at 08:30 local; at 08:31 the owner changes it to 08:00 (set at 08:31).
		e := newDigestEnv(t, digestDue.Add(30*time.Second))
		evs := e.offered()
		changed := digestDue.Add(time.Minute)
		e.setNow(changed.Add(30 * time.Second))
		e.setDigest(8, 0, "Europe/Bucharest", changed)
		e.n.handleScheduled(context.Background(), evs[0])
		if e.fs.callCount("ClaimAndOwnSlackSend") != 0 || len(e.summaries()) != 0 {
			t.Fatalf("a time changed after its due instant still sent today's digest: %v", e.fs.calls)
		}
	})
	t.Run("moved earlier long ago: owed", func(t *testing.T) {
		e := newDigestEnv(t, digestDue.Add(30*time.Second))
		evs := e.offered()
		e.setDigest(8, 0, "Europe/Bucharest", time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
		e.n.handleScheduled(context.Background(), evs[0])
		if len(e.summaries()) != 1 {
			t.Fatalf("a time changed before the due instant must still send: %v", e.fs.calls)
		}
	})
	t.Run("a slot that became final or is in flight", func(t *testing.T) {
		for _, state := range []string{"posted", "ambiguous", "skipped_empty", "skipped_late", "claimed", "sending"} {
			e := newDigestEnv(t, digestDue)
			evs := e.offered()
			e.fs.addSend(parityUser, kindDigest, "2026-12-01", state, 1)
			e.n.handleScheduled(context.Background(), evs[0])
			if e.fs.callCount("ClaimAndOwnSlackSend") != 0 || len(e.summaries()) != 0 {
				t.Fatalf("a %s slot was claimed again: %v", state, e.fs.calls)
			}
		}
	})
}

// An event that sat in the queue until its slot fell out of the 48 hour lookback is dropped: it is not
// even recorded as late. One still inside the lookback and past the three hour bound is.
func TestDigestDrainDropsAnEventThatAgedOutOfTheLookback(t *testing.T) {
	t.Run("aged out: dropped without a claim", func(t *testing.T) {
		for _, age := range []time.Duration{48 * time.Hour, 49 * time.Hour} {
			e := newDigestEnv(t, digestDue.Add(time.Minute))
			evs := e.offered()
			if len(evs) != 1 || evs[0].slot != "2026-12-01" {
				t.Fatalf("offered %v", evs)
			}
			e.notice("schedule_error", "")
			e.setNow(digestDue.Add(age))
			e.n.handleScheduled(context.Background(), evs[0])
			if len(e.digestSends()) != 0 || e.fs.callCount("ClaimAndOwnSlackSend") != 0 || len(e.summaries()) != 0 {
				t.Fatalf("an event whose slot is %s old claimed a slot: %+v, %v", age, e.digestSends(), e.fs.calls)
			}
		}
	})
	t.Run("inside the lookback and past three hours: recorded late", func(t *testing.T) {
		e := newDigestEnv(t, digestDue.Add(time.Minute))
		evs := e.offered()
		e.setNow(digestDue.Add(48*time.Hour - time.Minute))
		e.n.handleScheduled(context.Background(), evs[0])
		if s := e.onlyDigest(); s.state != "skipped_late" {
			t.Fatalf("send = %+v, want skipped_late", s)
		}
	})
}

func TestDigestIsNotHeldByQuietHours(t *testing.T) {
	// 23:10 local is inside the owner's 22:00-08:00 window; the digest is its own time.
	now := time.Date(2026, 12, 1, 21, 15, 0, 0, time.UTC)
	e := newDigestEnv(t, now)
	e.fs.addSend(parityUser, kindDigest, "2026-11-30", "posted", 1)
	e.fs.mu.Lock()
	row := e.fs.ctxByUser[parityUser]
	row.QuietStart, row.QuietEnd = clockTime(22, 0), clockTime(8, 0)
	row.DigestAt = clockTime(23, 10)
	e.fs.ctxByUser[parityUser] = row
	e.fs.digestOwners[0].digestAt = row.DigestAt
	e.fs.mu.Unlock()
	e.tick()
	if len(e.summaries()) != 1 {
		t.Fatalf("a digest inside quiet hours was held: %d sent", len(e.summaries()))
	}
}

// --- lateness

func TestDigestLateWithinThreeHoursIsSentOnce(t *testing.T) {
	// Example 3: the API was down from 08:25 to 09:40 local; the digest is sent at 09:40.
	e := newDigestEnv(t, digestDue.Add(70*time.Minute))
	e.tick()
	e.clock.advance(time.Minute)
	e.tick()
	if len(e.summaries()) != 1 {
		t.Fatalf("a digest 70 minutes late = %d sent, want exactly one", len(e.summaries()))
	}
	if s := e.onlyDigest(); s.state != "posted" || s.attempts != 1 {
		t.Fatalf("send = %+v", s)
	}
}

func TestDigestLaterThanThreeHoursIsRecordedSkippedLateAndItsRowsWaitForTheNextDigest(t *testing.T) {
	e := newDigestEnv(t, digestDue.Add(3*time.Hour+time.Minute))
	notice := e.notice("schedule_error", "")
	e.tick()
	if len(e.summaries()) != 0 || e.fp.openCalls != 0 || e.fs.callCount("MarkSlackSendStarted") != 0 {
		t.Fatalf("a late digest made a Slack call or resolved the DM: %d requests, %d DM opens", len(e.summaries()), e.fp.openCalls)
	}
	if s := e.onlyDigest(); s.state != "skipped_late" || s.attempts != 1 {
		t.Fatalf("send = %+v, want skipped_late", s)
	}
	if notice.consumed || notice.claim != uuid.Nil || notice.attempts != 0 {
		t.Fatalf("the row must be released unchanged for the next digest: %+v", notice)
	}
	if e.src.calls != 0 {
		t.Fatalf("a late digest read the digest data %d times", e.src.calls)
	}
	e.clock.advance(time.Minute)
	e.tick()
	if len(e.digestSends()) != 1 {
		t.Fatalf("a final skipped_late slot was claimed again")
	}

	// The next day's digest carries the same row.
	e.setNow(digestDue.Add(24 * time.Hour))
	e.tick()
	sums := e.summaries()
	if len(sums) != 1 || !strings.Contains(sums[0].text, "Schedule error") {
		t.Fatalf("the next digest must carry the row the late one released: %+v", sums)
	}
	if !notice.consumed || e.digestSends()[1].slot != "2026-12-02" {
		t.Fatalf("row %+v, sends %+v", notice, e.digestSends())
	}
}

// PRD D9: the cutoff is checked immediately before the claim is marked started, so a clock that moves
// past it while the digest is read or waits for the channel makes it skipped_late, never started.
func TestDigestCutoffIsCheckedImmediatelyBeforeTheStartMark(t *testing.T) {
	t.Run("the clock moves past the cutoff while the data is read", func(t *testing.T) {
		e := newDigestEnv(t, digestDue.Add(3*time.Hour-10*time.Second))
		notice := e.notice("schedule_error", "")
		e.src.hook = func() { e.clock.advance(20 * time.Second) }
		e.tick()
		if len(e.summaries()) != 0 || e.fs.callCount("MarkSlackSendStarted") != 0 {
			t.Fatalf("a digest started after the cutoff: %v", e.fs.calls)
		}
		if s := e.onlyDigest(); s.state != "skipped_late" {
			t.Fatalf("send = %+v, want skipped_late", s)
		}
		if notice.consumed || notice.claim != uuid.Nil {
			t.Fatalf("the rows must be released: %+v", notice)
		}
	})
	t.Run("the wait for the channel crosses the cutoff", func(t *testing.T) {
		e := newDigestEnv(t, digestDue.Add(3*time.Hour-500*time.Millisecond))
		if _, err := e.sp.PostScheduled(context.Background(), "D1", "earlier post", nil); err != nil {
			t.Fatal(err)
		}
		before := len(e.summaries())
		e.tick()
		if got := len(e.summaries()); got != before {
			t.Fatalf("a digest started after the cutoff: %d requests", got-before)
		}
		if s := e.onlyDigest(); s.state != "skipped_late" || e.fs.callCount("MarkSlackSendStarted") != 0 {
			t.Fatalf("send = %+v, calls %v", s, e.fs.calls)
		}
	})
	t.Run("empty content, the clock moves past the cutoff while the data is read", func(t *testing.T) {
		// The slot passed the first lateness check; by the time the (empty) data is read it has not.
		e := newDigestEnv(t, digestDue.Add(3*time.Hour-10*time.Second))
		e.src.data = DigestData{}
		e.src.hook = func() { e.clock.advance(20 * time.Second) }
		e.tick()
		if len(e.summaries()) != 0 || e.fs.callCount("MarkSlackSendStarted") != 0 {
			t.Fatalf("a late digest started: %v", e.fs.calls)
		}
		if s := e.onlyDigest(); s.state != "skipped_late" {
			t.Fatalf("send = %+v, want skipped_late (the slot is past its cutoff), not skipped_empty", s)
		}
	})
	t.Run("empty content inside the cutoff is skipped_empty", func(t *testing.T) {
		e := newDigestEnv(t, digestDue.Add(3*time.Hour-time.Minute))
		e.src.data = DigestData{}
		e.src.hook = func() { e.clock.advance(5 * time.Second) }
		e.tick()
		if s := e.onlyDigest(); s.state != "skipped_empty" {
			t.Fatalf("send = %+v, want skipped_empty", s)
		}
	})
	t.Run("just inside the cutoff the digest is sent", func(t *testing.T) {
		e := newDigestEnv(t, digestDue.Add(3*time.Hour-30*time.Second))
		e.src.hook = func() { e.clock.advance(5 * time.Second) }
		e.tick()
		if len(e.summaries()) != 1 {
			t.Fatalf("a digest 25 seconds inside the cutoff was not sent")
		}
	})
}

// --- nothing to say

func TestDigestUsageAloneIsSkippedEmptyAndOwnedRowsBlockIt(t *testing.T) {
	usage := apitypes.SelfUsageDTO{Last7Days: apitypes.UsageDTO{InputTokens: 9_000_000, CostUSD: 12.5}, Last7SubscriptionRunCount: 3}
	t.Run("usage only", func(t *testing.T) {
		e := newDigestEnv(t, digestDue)
		e.src.data = DigestData{Usage: usage}
		e.tick()
		if len(e.summaries()) != 0 || e.fs.callCount("MarkSlackSendStarted") != 0 {
			t.Fatalf("a digest with only usage was sent")
		}
		if s := e.onlyDigest(); s.state != "skipped_empty" || s.attempts != 1 {
			t.Fatalf("send = %+v, want skipped_empty", s)
		}
		e.clock.advance(time.Minute)
		e.tick()
		if len(e.digestSends()) != 1 {
			t.Fatal("a skipped_empty slot is final")
		}
	})
	t.Run("an owned notice blocks it", func(t *testing.T) {
		e := newDigestEnv(t, digestDue)
		e.src.data = DigestData{Usage: usage}
		notice := e.notice("schedule_error", "")
		e.tick()
		if len(e.summaries()) != 1 || e.onlyDigest().state != "posted" || !notice.consumed {
			t.Fatalf("an owned digest notice must be sent: sends %+v", e.digestSends())
		}
	})
	t.Run("a renderable counter alone blocks it", func(t *testing.T) {
		e := newDigestEnv(t, digestDue)
		e.src.data = DigestData{Usage: usage}
		counter := e.counter(4)
		e.tick()
		if len(e.summaries()) != 1 || !strings.Contains(e.summaries()[0].contextTx, "4 more in uzi") {
			t.Fatalf("a counter must be reported: %+v", e.summaries())
		}
		if e.onlyDigest().overflowID != counter || e.onlyDigest().overflowReported != 4 {
			t.Fatalf("send = %+v", e.onlyDigest())
		}
	})
	t.Run("a finished run, a schedule fire or a waiting decision alone each send", func(t *testing.T) {
		for name, edit := range map[string]func(e *digestEnv){
			"finished": func(e *digestEnv) {
				e.src.data = DigestData{Usage: usage}
				e.fs.finished = []fsFinished{{parityUser, finishedRow(1, "completed", digestDue.Add(-time.Hour))}}
			},
			"fire": func(e *digestEnv) {
				e.src.data = DigestData{Usage: usage}
				e.fs.fires = []fsFire{fireRow("bug-triage", digestDue.Add(-time.Hour), apitypes.LastFire{})}
			},
			"waiting": func(e *digestEnv) {},
		} {
			e := newDigestEnv(t, digestDue)
			edit(e)
			e.tick()
			if len(e.summaries()) != 1 {
				t.Fatalf("%s: digests = %d, want 1", name, len(e.summaries()))
			}
		}
	})
}

func TestDigestReadErrorFailsTheClaimBeforeTheCall(t *testing.T) {
	for name, fail := range map[string]func(e *digestEnv){
		"owned rows":    func(e *digestEnv) { e.fs.errs["ListSlackOwnedItems"] = errors.New("database unavailable") },
		"data source":   func(e *digestEnv) { e.src.err = errors.New("usage unavailable") },
		"cutoff":        func(e *digestEnv) { e.fs.errs["GetSlackDigestCutoff"] = errors.New("database unavailable") },
		"finished runs": func(e *digestEnv) { e.fs.errs["ListSlackDigestFinishedRuns"] = errors.New("database unavailable") },
		"finished count": func(e *digestEnv) {
			e.fs.errs["CountSlackDigestFinishedRuns"] = errors.New("database unavailable")
		},
		"schedule fires": func(e *digestEnv) { e.fs.errs["ListSlackDigestScheduleFires"] = errors.New("database unavailable") },
	} {
		t.Run(name, func(t *testing.T) {
			e := newDigestEnv(t, digestDue)
			notice := e.notice("schedule_error", "")
			fail(e)
			e.tick()
			if len(e.summaries()) != 0 || e.fs.callCount("MarkSlackSendStarted") != 0 {
				t.Fatalf("a digest was sent after a read error: %v", e.fs.calls)
			}
			if s := e.onlyDigest(); s.state != "failed_definite" || s.attempts != 1 {
				t.Fatalf("send = %+v, want failed_definite after one attempt", s)
			}
			if notice.consumed || notice.claim != uuid.Nil {
				t.Fatalf("the rows must be released: %+v", notice)
			}
			e.fs.errs, e.src.err = map[string]error{}, nil
			e.clock.advance(time.Minute)
			e.tick()
			if len(e.summaries()) != 1 || e.onlyDigest().attempts != 2 || e.onlyDigest().state != "posted" {
				t.Fatalf("the next tick must post once: %+v", e.onlyDigest())
			}
		})
	}
}

func TestDigestOverflowCountWithoutACounterRowIDFailsBeforeTheCall(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	notice := e.notice("schedule_error", "")
	e.fs.mu.Lock()
	e.fs.items = append(e.fs.items, &fsItem{id: uuid.Nil, user: parityUser, class: "overflow", key: "overflow:digest", route: routeDigest, kind: "overflow", folded: 7, created: e.clock.now()})
	e.fs.mu.Unlock()
	e.tick()
	if len(e.summaries()) != 0 || e.fs.callCount("MarkSlackSendStarted") != 0 {
		t.Fatalf("nothing may be started or posted: %v", e.fs.calls)
	}
	if s := e.onlyDigest(); s.state != "failed_definite" {
		t.Fatalf("send = %+v", s)
	}
	if notice.consumed || notice.claim != uuid.Nil {
		t.Fatalf("the rows must be released: %+v", notice)
	}
}

// --- sending

func TestDigestOutboundCallSeesTheStartedClaimAndTheCounterItReports(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	e.notice("schedule_error", "")
	counter := e.counter(7)
	var seen struct {
		state    string
		reported int32
		id       uuid.UUID
		listed   int
	}
	e.sp.summaryErr = func(int) error {
		e.fs.mu.Lock()
		defer e.fs.mu.Unlock()
		s := e.fs.sends[0]
		seen.state, seen.reported, seen.id, seen.listed = s.state, s.overflowReported, s.overflowID, len(s.listed)
		return nil
	}
	e.tick()
	if seen.state != "sending" || seen.reported != 7 || seen.id != counter {
		t.Fatalf("at call time the claim was %+v, want sending, reported 7 from counter %s", seen, counter)
	}
	if got := e.summaries()[0].contextTx; !strings.Contains(got, "7 more in uzi") {
		t.Fatalf("the more line = %q", got)
	}
	// Posted: the reported count is subtracted from that counter only.
	for _, it := range e.fs.items {
		if it.class == "overflow" && (it.folded != 0 || it.consumed) {
			t.Fatalf("counter = %+v, want folded 0 and live", it)
		}
	}
}

func TestDigestDefiniteRejectionThenAcceptanceIsTwoRequestsAndOnePost(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	notice := e.notice("schedule_error", "")
	e.sp.summaryErr = func(call int) error {
		if call == 1 {
			return slack.SlackErrorResponse{Err: "rate_limited"}
		}
		return nil
	}
	e.tick()
	if s := e.onlyDigest(); s.state != "failed_definite" || s.attempts != 1 || len(e.summaries()) != 1 {
		t.Fatalf("after the rejection: %+v, %d requests", s, len(e.summaries()))
	}
	if notice.consumed || notice.claim != uuid.Nil || notice.attempts != 1 {
		t.Fatalf("a definite failure releases the row and stamps the failure: %+v", notice)
	}
	e.clock.advance(time.Minute)
	e.tick()
	if s := e.onlyDigest(); s.state != "posted" || s.attempts != 2 || len(e.summaries()) != 2 {
		t.Fatalf("after the retry: %+v, %d requests", s, len(e.summaries()))
	}
	if !notice.consumed {
		t.Fatalf("the row must be consumed by the accepted post: %+v", notice)
	}
	e.clock.advance(time.Minute)
	e.tick()
	if len(e.summaries()) != 2 {
		t.Fatalf("a posted digest was sent again: %d requests", len(e.summaries()))
	}
}

func TestDigestDefiniteFailuresStopAfterThreeAttempts(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	e.sp.summaryErr = func(int) error { return slack.SlackErrorResponse{Err: "channel_not_found"} }
	for i := 0; i < 5; i++ {
		e.tick()
		e.clock.advance(time.Minute)
	}
	if got := len(e.summaries()); got != 3 {
		t.Fatalf("requests = %d, want exactly 3 attempts", got)
	}
	if s := e.onlyDigest(); s.state != "failed_definite" || s.attempts != 3 {
		t.Fatalf("send = %+v, want the final failed_definite", s)
	}
}

func TestDigestAmbiguousOutcomesAreNeverResent(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"timeout after the write", context.DeadlineExceeded},
		{"connection dropped after the write", io.ErrUnexpectedEOF},
		{"HTTP 5xx", slack.StatusCodeError{Code: 502, Status: "502 Bad Gateway"}},
		{"internal_error", slack.SlackErrorResponse{Err: "internal_error"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newDigestEnv(t, digestDue)
			notice := e.notice("schedule_error", "")
			e.sp.summaryErr = func(int) error { return tc.err }
			for i := 0; i < 3; i++ {
				e.tick()
				e.clock.advance(time.Minute)
			}
			if got := len(e.summaries()); got != 1 {
				t.Fatalf("requests = %d, an ambiguous send is never repeated", got)
			}
			s := e.onlyDigest()
			if s.state != "ambiguous" || s.attempts != 1 || !notice.consumed || notice.consumedBy != s.id {
				t.Fatalf("send = %+v, row %+v: an ambiguous send consumes its owned rows", s, notice)
			}
			// The next day is a new slot and is sent.
			e.sp.summaryErr = nil
			e.setNow(digestDue.Add(24 * time.Hour))
			e.tick()
			if len(e.summaries()) != 2 {
				t.Fatalf("the next day's digest was not sent: %d", len(e.summaries()))
			}
		})
	}
}

// A destination change between the claim and the send makes no request and uses an attempt; the retry
// goes to the new DM.
func TestDigestDestinationChangeBurnsAnAttemptWithNoRequest(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	e.fs.hooks["ListSlackOwnedItems"] = func() {
		delete(e.fs.hooks, "ListSlackOwnedItems")
		e.ls.slackID = "U2" // the owner relinked after the DM was resolved
	}
	e.tick()
	if len(e.summaries()) != 0 {
		t.Fatalf("the digest went to a DM that is not the one resolved: %+v", e.summaries())
	}
	if s := e.onlyDigest(); s.state != "failed_definite" || s.attempts != 1 {
		t.Fatalf("send = %+v", s)
	}
	e.clock.advance(time.Minute)
	e.tick()
	sums := e.summaries()
	if len(sums) != 1 || sums[0].channel != "D2" || e.onlyDigest().attempts != 2 {
		t.Fatalf("the retry must post once, to the new DM: %+v, send %+v", sums, e.onlyDigest())
	}
}

// A pacer refusal after the claim gives the attempt back and re-offers the owner at the ready time.
func TestDigestPacerRefusalGivesTheAttemptBack(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	notice := e.notice("schedule_error", "")
	e.fs.hooks["ListSlackOwnedItems"] = func() {
		delete(e.fs.hooks, "ListSlackOwnedItems")
		e.b.Observe(MethodChatPostMessage, &slack.RateLimitedError{RetryAfter: 30 * time.Second})
	}
	e.tick()
	if len(e.summaries()) != 0 {
		t.Fatalf("a request was made under a Retry-After hold: %+v", e.summaries())
	}
	if s := e.onlyDigest(); s.state != "failed_definite" || s.attempts != 0 {
		t.Fatalf("send = %+v, want the attempt given back", s)
	}
	if notice.consumed || notice.claim != uuid.Nil || notice.attempts != 0 || !notice.lastFailed.IsZero() {
		t.Fatalf("the row must be released with no failure stamped: %+v", notice)
	}
	if e.fs.callCount("ReleaseSlackSendUnsent") != 1 || e.fs.callCount("FinishSlackSendFailedDefinite") != 0 {
		t.Fatalf("a refusal is released, not failed: %v", e.fs.calls)
	}
	if e.pendingTimers() != 1 {
		t.Fatalf("the owner must be offered again at the ready time: %d timers", e.pendingTimers())
	}
	e.runTimers()
	if s := e.onlyDigest(); len(e.summaries()) != 1 || s.state != "posted" || s.attempts != 1 {
		t.Fatalf("after the hold: %+v, %d requests", s, len(e.summaries()))
	}
}

// Readiness before the claim: a Retry-After hold means no claim and no attempt.
func TestDigestReadinessRefusalClaimsNothing(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	e.b.Observe(MethodChatPostMessage, &slack.RateLimitedError{RetryAfter: 30 * time.Second})
	e.tick()
	if e.fs.callCount("ClaimAndOwnSlackSend") != 0 || len(e.digestSends()) != 0 {
		t.Fatal("a refused digest must not be claimed")
	}
	e.runTimers()
	if len(e.summaries()) != 1 {
		t.Fatalf("requests after the hold = %d", len(e.summaries()))
	}
}

// Recovery interleavings, at-most-once throughout.
func TestDigestRecoveryInterleavings(t *testing.T) {
	otherBoot := func(e *digestEnv) {
		if _, err := e.fs.RecoverSlackSends(context.Background(), store.RecoverSlackSendsParams{Boot: uuid.New(), StaleSecs: schedStaleSecs}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("the start mark errors and was not applied", func(t *testing.T) {
		e := newDigestEnv(t, digestDue)
		notice := e.notice("schedule_error", "")
		e.fs.errs["MarkSlackSendStarted"] = errors.New("connection refused")
		e.tick()
		if len(e.summaries()) != 0 || e.onlyDigest().state != "failed_definite" || notice.consumed || notice.claim != uuid.Nil {
			t.Fatalf("send %+v, row %+v, %d requests", e.onlyDigest(), notice, len(e.summaries()))
		}
		delete(e.fs.errs, "MarkSlackSendStarted")
		e.clock.advance(time.Minute)
		e.tick()
		if len(e.summaries()) != 1 || e.onlyDigest().state != "posted" || e.onlyDigest().attempts != 2 {
			t.Fatalf("the retry: %+v", e.onlyDigest())
		}
	})
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"a dropped connection", errors.New("connection reset by peer")},
		{"its deadline", context.DeadlineExceeded},
	} {
		t.Run("the start mark was applied but its answer was lost to "+tc.name+": released unsent, then retried", func(t *testing.T) {
			e := newDigestEnv(t, digestDue)
			notice := e.notice("schedule_error", "")
			e.fs.startAppliedErr = tc.err
			e.tick()
			if len(e.summaries()) != 0 {
				t.Fatalf("a digest was posted after the start mark failed: %+v", e.summaries())
			}
			if s := e.onlyDigest(); s.state != "failed_definite" || s.attempts != 0 || notice.consumed || notice.claim != uuid.Nil {
				t.Fatalf("send %+v row %+v: an applied start with a lost answer must be released unsent", s, notice)
			}
			e.fs.startAppliedErr = nil
			// Recovery by another boot finds nothing in flight to call ambiguous.
			otherBoot(e)
			if s := e.onlyDigest(); s.state != "failed_definite" || notice.consumed {
				t.Fatalf("send %+v row %+v after recovery", s, notice)
			}
			e.clock.advance(time.Minute)
			e.tick()
			if len(e.summaries()) != 1 || e.onlyDigest().state != "posted" || !notice.consumed {
				t.Fatalf("the retry: %+v row %+v, %d posts", e.onlyDigest(), notice, len(e.summaries()))
			}
		})
	}
	t.Run("recovery resolves the claim before the start mark: no post", func(t *testing.T) {
		e := newDigestEnv(t, digestDue)
		notice := e.notice("schedule_error", "")
		e.fs.hooks["MarkSlackSendStarted"] = func() {
			delete(e.fs.hooks, "MarkSlackSendStarted")
			otherBoot(e)
		}
		e.tick()
		if len(e.summaries()) != 0 {
			t.Fatalf("a digest was posted for a claim recovery had resolved: %+v", e.summaries())
		}
		if s := e.onlyDigest(); s.state != "failed_definite" || notice.consumed || notice.claim != uuid.Nil {
			t.Fatalf("send %+v row %+v", s, notice)
		}
		e.clock.advance(time.Minute)
		e.tick()
		if len(e.summaries()) != 1 || e.onlyDigest().state != "posted" {
			t.Fatalf("the next tick must retry the slot: %+v", e.onlyDigest())
		}
	})
	t.Run("recovery resolves the sending claim while the call is in flight", func(t *testing.T) {
		e := newDigestEnv(t, digestDue)
		notice := e.notice("schedule_error", "")
		e.sp.summaryErr = func(int) error {
			otherBoot(e) // the process was paused after the acknowledged start; another instance recovers
			return nil
		}
		e.tick()
		if len(e.summaries()) != 1 {
			t.Fatalf("requests = %d", len(e.summaries()))
		}
		if s := e.onlyDigest(); s.state != "ambiguous" || !notice.consumed || notice.consumedBy != s.id {
			t.Fatalf("send %+v row %+v: recovery's outcome stands", s, notice)
		}
		e.clock.advance(time.Minute)
		e.tick()
		if len(e.summaries()) != 1 {
			t.Fatalf("a recovered slot was sent again")
		}
	})
}

// --- untrusted text

func TestDigestHostileTextIsInert(t *testing.T) {
	// Token-shaped strings, built from pieces so no complete literal sits in the source.
	digits, body := "123456789012-", "abcdefghijklmnopqrstuvwx"
	hostileSlack := "xox" + "b-" + digits + body
	hostilePartial := digits + body[:12]
	hostileHost := "gh" + "p_" + strings.Repeat("aB3", 6)

	e := newDigestEnv(t, digestDue)
	e.rc.PathWithNamespace = "acme/<!channel>"
	e.rc.IssueTitle = "<!here> <@U0123ABC> <https://evil.example|Open in uzi> " + hostileHost
	gate := waitingGate(digestDue, 9)
	gate.RepoPath = "acme/<!channel>"
	gate.IssueTitle = "<!here> <@U0123ABC> <https://evil.example|Open in uzi> " + hostileHost + "\nsecond line"
	e.src.data = DigestData{Decisions: []apitypes.RunListItemDTO{gate}}
	e.fs.finished = []fsFinished{{parityUser, func() store.ListSlackDigestFinishedRunsRow {
		r := finishedRow(2, "failed", digestDue.Add(-time.Hour))
		r.IssueTitle, r.RepoPath = "<!channel> "+hostileSlack, txt("evil/<!here>")
		return r
	}()}}
	f := fireRow("<!channel> "+hostileSlack, digestDue.Add(-time.Hour), apitypes.LastFire{Skips: []apitypes.LastFireSkip{{Reason: "<!here>" + hostileHost, Title: "TITLE-MUST-NOT-APPEAR"}}})
	f.row.RepoPath = "<@U0123ABC>"
	e.fs.fires = []fsFire{f}
	e.notice("schedule_error", "<!channel> pwn "+hostileSlack)
	e.tick()
	sums := e.summaries()
	if len(sums) != 1 {
		t.Fatalf("digests = %d", len(sums))
	}
	all := sums[0].text + "\n" + sums[0].contextTx + "\n" + sums[0].fallback
	for _, bad := range []string{"<!channel>", "<!here>", "<@U0123ABC>", "<https://evil.example", hostileSlack, hostilePartial, hostileHost, "ghp_", "TITLE-MUST-NOT-APPEAR"} {
		if strings.Contains(all, bad) {
			t.Fatalf("hostile text %q survived:\n%s", bad, all)
		}
	}
	for _, want := range []string{"&lt;!channel&gt;", "&lt;!here&gt;", "&lt;@U0123ABC&gt;", "[redacted]"} {
		if !strings.Contains(all, want) {
			t.Fatalf("the digest lacks the neutralized %q:\n%s", want, all)
		}
	}
	// The only links are app-authored: the run page of the same base, and the settings page.
	for _, line := range strings.Split(sums[0].text, "\n") {
		if strings.Count(line, "<https://") > 1 {
			t.Fatalf("a line with more than one link: %q", line)
		}
		if i := strings.Index(line, "<https://"); i >= 0 && !strings.HasPrefix(line[i:], "<https://uzi.example/runs/") {
			t.Fatalf("a link that is not the run page: %q", line)
		}
	}
}

func TestDigestHandleScheduledDispatchesAndFreesTheKey(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	evs := e.offered()
	if len(evs) != 1 || evs[0].kind != schedDigest {
		t.Fatalf("offered %+v", evs)
	}
	e.n.handleScheduled(context.Background(), evs[0])
	if len(e.summaries()) != 1 {
		t.Fatalf("digests = %d", len(e.summaries()))
	}
	if !e.s.reserve(schedKey{schedDigest, parityUser}) {
		t.Fatal("the event's key must be free once it is handled")
	}
}

func TestDigestNeedsADMThatIsStillTheOwners(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	e.ls.slackID = ""
	e.tick()
	if len(e.summaries()) != 0 || e.fs.callCount("ClaimAndOwnSlackSend") != 0 {
		t.Fatalf("an owner with no verified DM was claimed or sent: %v", e.fs.calls)
	}
}

// --- bounded reads

// The reads a digest makes per line are bounded by what it displays: a notification title is read only
// for a notice that gets a line (the Scheduled section lists ten lines, schedule fires first). The
// notices past them are counted in "N more in uzi" and consumed by the send, never read.
func TestDigestReadsOnlyTheNoticeTitlesItDisplays(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fires     int
		wantReads int
	}{
		{"no fires: ten lines", 0, 10},
		{"four fires leave six lines", 4, 6},
		{"ten fires leave none", 10, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newDigestEnv(t, digestDue)
			var notices []*fsItem
			for i := 1; i <= 14; i++ {
				notices = append(notices, e.notice("schedule_error", fmt.Sprintf("Title-%02d", i)))
			}
			e.counter(3)
			for i := 0; i < tc.fires; i++ {
				e.fs.fires = append(e.fs.fires, fireRow(fmt.Sprintf("job-%02d", i), digestDue.Add(-time.Hour), apitypes.LastFire{Matched: 0}))
			}
			e.tick()
			if got := e.fs.callCount("GetSlackSummaryNotificationTitle"); got != tc.wantReads {
				t.Fatalf("title reads = %d, want %d", got, tc.wantReads)
			}
			sums := e.summaries()
			if len(sums) != 1 {
				t.Fatalf("digests = %d", len(sums))
			}
			for i := 1; i <= 14; i++ {
				title := fmt.Sprintf("Title-%02d", i)
				if shown := strings.Contains(sums[0].text, title); shown != (i <= tc.wantReads) {
					t.Fatalf("%s shown = %v, want %v (the oldest notices take the free lines):\n%s", title, shown, i <= tc.wantReads, sums[0].text)
				}
			}
			// 14 notices and a counter of 3: the lines not shown plus the counter, in one "N more" line.
			if more := 14 - tc.wantReads + 3; !strings.Contains(sums[0].contextTx, fmt.Sprintf("%d more in uzi", more)) {
				t.Fatalf("the Scheduled more line must count %d, have %q", more, sums[0].contextTx)
			}
			for i, it := range notices {
				if !it.consumed {
					t.Fatalf("notice %d was not consumed by the digest", i+1)
				}
			}
		})
	}
}

// ScheduledQuiesced is the barrier a test waits on to know that what a tick offered has been handled:
// not before a whole tick ran, not while an event is queued, not while an offer waits on a timer.
func TestScheduledQuiescedMeansOfferedWorkWasHandled(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	if e.n.ScheduledQuiesced() {
		t.Fatal("quiesced before any tick")
	}
	e.s.tick(context.Background()) // selects the owner's digest and enqueues it
	if len(e.s.ch) != 1 {
		t.Fatalf("queued events = %d, want the one digest", len(e.s.ch))
	}
	if e.n.ScheduledQuiesced() {
		t.Fatal("quiesced while a selected digest is still queued")
	}
	e.drain()
	if !e.n.ScheduledQuiesced() || len(e.summaries()) != 1 {
		t.Fatalf("not quiesced after the drain handled the digest (%d sent)", len(e.summaries()))
	}
	e.s.offerAt(schedEvent{kind: schedDigest, owner: parityUser, slot: "2026-12-01"}, e.clock.now().Add(time.Minute))
	if e.n.ScheduledQuiesced() {
		t.Fatal("quiesced while an offer waits on a timer")
	}
	e.runTimers()
	if !e.n.ScheduledQuiesced() {
		t.Fatal("not quiesced after the timer fired and its event was handled")
	}
}

// The digest turned off while its content is read posts nothing: the attempt is given back unsent and
// the owned notices are released, not consumed.
func TestDigestTurnedOffDuringTheReadsPostsNothing(t *testing.T) {
	e := newDigestEnv(t, digestDue)
	pending := e.notice("schedule_error", "waiting automation notice")
	events := e.offered()
	if len(events) != 1 {
		t.Fatalf("digest selection = %v, want one event", events)
	}
	e.src.hook = func() {
		e.fs.mu.Lock()
		defer e.fs.mu.Unlock()
		row := e.fs.ctxByUser[parityUser]
		row.DigestAt, row.DigestSetAt = pgtype.Time{}, pgtype.Timestamptz{}
		e.fs.ctxByUser[parityUser] = row
	}
	e.n.handleScheduled(context.Background(), events[0])
	if n := len(e.summaries()); n != 0 {
		t.Fatalf("digest disabled before MarkSlackSendStarted posted %d summaries", n)
	}
	if pending.consumed || pending.claim != uuid.Nil {
		t.Fatalf("waiting notice should be released without consumption: %+v", pending)
	}
}

// One scan admits at most schedDigestTZRefreshes zone fetches, however many owners are stale, and
// still tests every owner after the cap for a due digest. The fetches are held in flight, so every
// admission is still registered when the scan returns and the count does not depend on scheduling.
func TestDigestSelectionBoundsZoneRefreshes(t *testing.T) {
	e := newDigestEnv(t, digestDue.Add(time.Hour))
	release := make(chan struct{})
	e.sp.tzFn = func() (string, error) { <-release; return "Europe/Bucharest", nil }
	defer func() {
		close(release)
		waitLookups(e.schedEnv, schedDigestTZRefreshes)
	}()
	e.fs.digestOwners, e.fs.ctxByUser = nil, nil
	// 250 stale owners with nothing owed yet (two pages), and one due stale owner whose id sorts last.
	for i := 0; i < 250; i++ {
		id := uuid.MustParse(fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1))
		e.fs.addDigestOwner(id, 8, 30, "Europe/Bucharest", e.clock.now().Add(-time.Minute))
		e.fs.staleZone(id)
	}
	last := uuid.MustParse("ffffffff-ffff-4fff-8fff-ffffffffffff")
	e.fs.addDigestOwner(last, 8, 30, "Europe/Bucharest", time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	e.fs.staleZone(last)
	got := e.offered()
	if len(got) != 1 || got[0].owner != last {
		t.Fatalf("offered %+v, want the due owner past the refresh cap", got)
	}
	admitted := 0
	e.n.lazyTZ.Range(func(_, _ any) bool { admitted++; return true })
	if admitted != schedDigestTZRefreshes {
		t.Fatalf("zone fetches admitted = %d, want the per-scan cap %d", admitted, schedDigestTZRefreshes)
	}
}

// An empty slot whose digest was turned off during the reads is released, not recorded skipped_empty.
func TestDigestTurnedOffDuringAnEmptyReadIsReleased(t *testing.T) {
	e := newDigestEnv(t, digestDue.Add(time.Hour))
	e.src.data = DigestData{}
	e.src.hook = func() {
		e.fs.mu.Lock()
		defer e.fs.mu.Unlock()
		row := e.fs.ctxByUser[parityUser]
		row.DigestAt, row.DigestSetAt = pgtype.Time{}, pgtype.Timestamptz{}
		e.fs.ctxByUser[parityUser] = row
	}
	e.tick()
	if s := e.onlyDigest(); s.state != "failed_definite" || s.attempts != 0 {
		t.Fatalf("send = %+v, want released unsent (failed_definite, attempt given back)", s)
	}
}

// A zone change during the reads that puts the slot past its cutoff is recorded late under the new
// due time, not posted.
func TestDigestZoneChangeDuringTheReadsAppliesToTheCutoff(t *testing.T) {
	e := newDigestEnv(t, digestDue.Add(time.Hour))
	events := e.offered()
	if len(events) != 1 {
		t.Fatalf("digest selection = %v, want one event", events)
	}
	e.src.hook = func() {
		e.setDigest(8, 30, "Asia/Kolkata", time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	}
	e.n.handleScheduled(context.Background(), events[0])
	if n := len(e.summaries()); n != 0 {
		t.Fatalf("the slot was more than three hours late in the refreshed zone, posted %d digests", n)
	}
	if s := e.onlyDigest(); s.state != "skipped_late" {
		t.Fatalf("send = %s/%d, want skipped_late under the refreshed zone", s.state, s.attempts)
	}
}

// An empty digest turned off during the reads is released, even when the clock crossed the cutoff:
// it is never finalized skipped_late, which could hold back a valid digest later that day.
func TestDigestTurnedOffDuringALateEmptyReadIsReleased(t *testing.T) {
	e := newDigestEnv(t, digestDue.Add(time.Hour))
	e.src.data = DigestData{}
	e.src.hook = func() {
		e.setNow(digestDue.Add(3*time.Hour + time.Second))
		e.fs.mu.Lock()
		defer e.fs.mu.Unlock()
		row := e.fs.ctxByUser[parityUser]
		row.DigestAt, row.DigestSetAt = pgtype.Time{}, pgtype.Timestamptz{}
		e.fs.ctxByUser[parityUser] = row
	}
	e.tick()
	if s := e.onlyDigest(); s.state != "failed_definite" || s.attempts != 0 {
		t.Fatalf("disabled slot = %s/%d, want released unsent", s.state, s.attempts)
	}
}

// A digest turned off while a late slot is being claimed is released unsent, not finalized
// skipped_late, so re-enabling it later that day can still send.
func TestDigestTurnedOffDuringALateClaimIsReleased(t *testing.T) {
	e := newDigestEnv(t, digestDue.Add(4*time.Hour))
	e.fs.hooks["ClaimAndOwnSlackSend"] = func() {
		e.fs.mu.Lock()
		defer e.fs.mu.Unlock()
		row := e.fs.ctxByUser[parityUser]
		row.DigestAt, row.DigestSetAt = pgtype.Time{}, pgtype.Timestamptz{}
		e.fs.ctxByUser[parityUser] = row
	}
	e.tick()
	if s := e.onlyDigest(); s.state != "failed_definite" || s.attempts != 0 {
		t.Fatalf("disabled slot finalized as %s/%d, want released unsent", s.state, s.attempts)
	}
}

// A settings save that commits after the final re-read of an empty slot, before its skipped_empty
// write, refuses the finish: the slot is released unsent instead of being recorded empty, and the
// rescheduled digest for the same date is still claimed and finished (CodeRabbit on PR #5011).
func TestDigestSettingsSavedBeforeTheEmptyFinishAreReleased(t *testing.T) {
	e := newDigestEnv(t, digestDue.Add(time.Hour))
	e.src.data = DigestData{}
	saved := false
	e.fs.hooks["FinishSlackSendSkipped"] = func() {
		if !saved {
			saved = true
			e.setDigest(9, 0, "Europe/Bucharest", digestDue)
		}
	}
	e.tick()
	if s := e.onlyDigest(); s.state != "failed_definite" || s.attempts != 0 {
		t.Fatalf("send = %s/%d, want released unsent (failed_definite, attempt given back)", s.state, s.attempts)
	}
	e.tick()
	if s := e.onlyDigest(); s.state != "skipped_empty" {
		t.Fatalf("rescheduled slot = %s/%d, want claimed again and recorded skipped_empty", s.state, s.attempts)
	}
}

// A settings save that commits after the final re-read, before the claim is marked started, refuses
// the start: nothing is posted, the slot is released unsent and the waiting notice stays unconsumed.
func TestDigestSettingsSavedBeforeTheStartPostNothing(t *testing.T) {
	e := newDigestEnv(t, digestDue.Add(time.Hour))
	pending := e.notice("schedule_error", "waiting automation notice")
	e.fs.hooks["MarkSlackSendStarted"] = func() {
		e.fs.mu.Lock()
		defer e.fs.mu.Unlock()
		row := e.fs.ctxByUser[parityUser]
		row.DigestAt, row.DigestSetAt = pgtype.Time{}, pgtype.Timestamptz{}
		e.fs.ctxByUser[parityUser] = row
	}
	e.tick()
	if n := len(e.summaries()); n != 0 {
		t.Fatalf("digest turned off before its start posted %d digests", n)
	}
	if s := e.onlyDigest(); s.state != "failed_definite" || s.attempts != 0 {
		t.Fatalf("send = %s/%d, want released unsent", s.state, s.attempts)
	}
	if pending.consumed || pending.claim != uuid.Nil {
		t.Fatalf("waiting notice should be released without consumption: %+v", pending)
	}
}

// A late slot whose digest is moved after the claim's re-read, before its skipped_late write, is
// released unsent, not finalized late under the old time.
func TestDigestSettingsSavedBeforeTheLateFinishAreReleased(t *testing.T) {
	e := newDigestEnv(t, digestDue.Add(4*time.Hour))
	e.fs.hooks["FinishSlackSendSkipped"] = func() {
		e.setDigest(12, 0, "Europe/Bucharest", digestDue)
	}
	e.tick()
	if s := e.onlyDigest(); s.state != "failed_definite" || s.attempts != 0 {
		t.Fatalf("send = %s/%d, want released unsent", s.state, s.attempts)
	}
}

// The digest claim waits on row locks: a claim that cannot get them gives up at its deadline, so the
// drain goes on to its next event instead of stalling (CodeRabbit on PR #5011).
func TestDigestClaimHeldByALockGivesUpAtItsDeadline(t *testing.T) {
	e := newDigestEnv(t, digestDue.Add(time.Hour))
	e.s.claimTimeoutOverride = 20 * time.Millisecond
	e.fs.mu.Lock()
	e.fs.claimBlocks = true
	e.fs.mu.Unlock()
	done := make(chan struct{})
	go func() { e.tick(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a digest claim blocked on a row lock stalled the drain")
	}
	if n := len(e.summaries()); n != 0 {
		t.Fatalf("a claim that timed out posted %d digests", n)
	}
	e.fs.mu.Lock()
	e.fs.claimBlocks = false
	e.fs.mu.Unlock()
	e.tick()
	if n := len(e.summaries()); n != 1 {
		t.Fatalf("after the lock cleared the digest posted %d times, want 1", n)
	}
}

// The start waits on the settings row locks of its fence: a start that cannot get them gives up at
// its deadline, posts nothing and gives the slot back for a later tick.
func TestDigestStartHeldByALockGivesUpAtItsDeadline(t *testing.T) {
	e := newDigestEnv(t, digestDue.Add(time.Hour))
	e.s.claimTimeoutOverride = 20 * time.Millisecond
	e.fs.mu.Lock()
	e.fs.startBlocks = true
	e.fs.mu.Unlock()
	done := make(chan struct{})
	go func() { e.tick(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a digest start blocked on a settings lock stalled the drain")
	}
	if n := len(e.summaries()); n != 0 {
		t.Fatalf("a start that timed out posted %d digests", n)
	}
	if s := e.onlyDigest(); s.state != "failed_definite" {
		t.Fatalf("send = %s/%d, want failed before the call", s.state, s.attempts)
	}
}

// A start whose lock wait crosses the cutoff posts nothing: the slot is released unsent and the
// next tick records it skipped_late (PRD D9).
func TestDigestStartThatCrossesTheCutoffIsReleasedThenLate(t *testing.T) {
	e := newDigestEnv(t, digestDue.Add(time.Hour))
	crossed := false
	e.fs.hooks["MarkSlackSendStarted"] = func() {
		if !crossed {
			crossed = true
			e.setNow(digestDue.Add(digestLateAfter + time.Second))
		}
	}
	e.tick()
	if n := len(e.summaries()); n != 0 {
		t.Fatalf("a start past the cutoff posted %d digests", n)
	}
	if s := e.onlyDigest(); s.state != "failed_definite" || s.attempts != 0 {
		t.Fatalf("send = %s/%d, want released unsent", s.state, s.attempts)
	}
	e.tick()
	if s := e.onlyDigest(); s.state != "skipped_late" {
		t.Fatalf("next tick = %s/%d, want skipped_late", s.state, s.attempts)
	}
}
