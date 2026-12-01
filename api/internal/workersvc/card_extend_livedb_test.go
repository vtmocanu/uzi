package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/settings"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4846 live-DB coverage of the Slack run card's Extend (ExtendFromCard): the press applies
// only to the run state the card was drawn against, decided under the settings, run, anchor and
// users locks in one transaction, with the cap read from the committed settings rows. Skipped
// unless UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh); a package
// that prints ok with PASS=0 is INVALID, not green.

const (
	cardExtendActiveBody = "extend +1h (3600s, from Slack; max 16h per extension)"
	cardExtendParkBody   = "extend and resume +1h (3600s, from Slack; max 16h per extension)"
	// The audit bodies the web and CLI path (SubmitInput) writes for the same one-hour step: the
	// generic arm on a run that is not parked, the wall-park arm on a budget_exhausted park.
	webExtendActiveBody = "extend +1h (max 16h per extension)"
	webExtendParkBody   = "extend and resume +1h (max 16h per extension)"
)

// extFix is the card fixture with the real settings cache wired as the run-health settings reader,
// the way production wires it.
type extFix struct {
	*cardFix
	cache *settings.Cache
}

func newExtFix(t *testing.T) *extFix {
	t.Helper()
	f := newCardFix(t)
	x := &extFix{cardFix: f, cache: settings.New(f.q, time.Hour)}
	x.clearCap()
	// Registered after the pool's own cleanup, so it runs while the pool is still open. The row is
	// shared database state: leave none behind for the next test or package.
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM app_settings WHERE key = $1`, settings.KeyRunExtensionCapSeconds)
	})
	f.svc.SetHealthSettings(x.cache)
	return x
}

func (x *extFix) clearCap() {
	x.t.Helper()
	x.exec(`DELETE FROM app_settings WHERE key = $1`, settings.KeyRunExtensionCapSeconds)
}

func (x *extFix) setCap(value string) {
	x.t.Helper()
	if _, err := x.q.UpsertAppSetting(x.ctx, store.UpsertAppSettingParams{Key: settings.KeyRunExtensionCapSeconds, Value: value}); err != nil {
		x.t.Fatalf("set run_extension_cap_seconds: %v", err)
	}
}

// extendRun seeds a running issue run with its anchor and a started_at startedAgo ago; wall nil is a
// NULL budget_wall_seconds, so the deadline is started_at plus the service's RUN_TIMEOUT.
func (x *extFix) extendRun(wall *int32, startedAgo time.Duration) uuid.UUID {
	x.t.Helper()
	run := x.run(false)
	x.exec(`UPDATE runs SET started_at = $2, budget_wall_seconds = $3 WHERE id = $1`, run, time.Now().Add(-startedAgo), wall)
	return run
}

// parkedRun seeds an issue run parked at its wall budget (paused, hold budget_exhausted) with an
// extension of ext seconds, started 5h ago and parked 30m ago.
func (x *extFix) parkedRun(ext int32) uuid.UUID {
	x.t.Helper()
	run := x.run(false)
	x.exec(`UPDATE runs SET status = 'paused', hold_reason = 'budget_exhausted', budget_wall_seconds = 3600, budget_extension_seconds = $2,
		started_at = now() - interval '5 hours', status_since = now() - interval '30 minutes' WHERE id = $1`, run, ext)
	return run
}

// draw is the card's value for run as the renderer builds it and the interaction handler decodes
// it: the production snapshot builder, the codec both ways.
func (x *extFix) draw(run uuid.UUID, secs int) CardExtendSnapshot {
	x.t.Helper()
	r, err := x.q.GetRunByID(x.ctx, run)
	if err != nil {
		x.t.Fatalf("read run: %v", err)
	}
	snap, ok := CardExtendSnapshotFor(r, x.svc.p.RunTimeout, secs)
	if !ok {
		x.t.Fatalf("run %s (status %s) has no card snapshot", run, r.Status)
	}
	v, ok := EncodeCardExtendValue(run, snap)
	if !ok {
		x.t.Fatalf("snapshot %+v does not encode", snap)
	}
	id, decoded, err := DecodeCardExtendValue(v)
	if err != nil || id != run {
		x.t.Fatalf("decode %q = %v, %v", v, id, err)
	}
	return decoded
}

func (x *extFix) pressExtend(run uuid.UUID, snap CardExtendSnapshot) (SubmitInputResult, error) {
	x.t.Helper()
	return x.svc.ExtendFromCard(x.ctx, x.userID, run, snap, x.anchorOf(run))
}

func (x *extFix) pressExtendWith(run uuid.UUID, snap CardExtendSnapshot, a CardAnchor) (SubmitInputResult, error) {
	x.t.Helper()
	return x.svc.ExtendFromCard(x.ctx, x.userID, run, snap, a)
}

// extendUnit is the committed unit of an Extend press as another session reads it: the run's status,
// extension total and banked paused seconds, its extend audit bodies and the number of resume rows.
type extendUnit struct {
	Status  string   `json:"status"`
	Ext     int32    `json:"ext"`
	Paused  int32    `json:"paused"`
	Extends []string `json:"extends"`
	Resumes int      `json:"resumes"`
	// PausedSlack is set on an expectation only, never decoded: the banked paused seconds may exceed
	// Paused by up to this many (see unitMatches).
	PausedSlack int32 `json:"-"`
}

const (
	// bankedWallParkSeconds is what a wall-park Extend banks into budget_paused_seconds on a run
	// seeded by parkedRun(0): the run parked at 4h30m of active time (started 5h ago, parked 30m ago)
	// against a 1h budget, an overrun of 3h30m (12600s), and it then sat parked for 30m (1800s).
	bankedWallParkSeconds int32 = 14400
	// bankedWaitSlackSeconds is how far the stored value may exceed it: the parked wait is measured
	// to the press's own now(), so it grows with the seconds between the seed and the press.
	bankedWaitSlackSeconds int32 = 60
)

// resumedWallParkUnit is the unit a wall-park Extend of parkedRun(0) commits: queued, one hour of
// extension, the banked paused seconds, one extend audit row with body and the resume row.
func resumedWallParkUnit(body string) extendUnit {
	return extendUnit{Status: "queued", Ext: 3600, Paused: bankedWallParkSeconds, PausedSlack: bankedWaitSlackSeconds,
		Extends: []string{body}, Resumes: 1}
}

// unitMatches compares exactly, except that a want with PausedSlack accepts banked paused seconds in
// [want.Paused, want.Paused+want.PausedSlack].
func unitMatches(got, want extendUnit) bool {
	if want.PausedSlack > 0 && got.Paused >= want.Paused && got.Paused <= want.Paused+want.PausedSlack {
		got.Paused = want.Paused
	}
	got.PausedSlack = want.PausedSlack
	return reflect.DeepEqual(got, want)
}

// visibleExtendUnit reads the whole unit in ONE statement on the dedicated probe connection, a
// session other than the press's.
func (x *extFix) visibleExtendUnit(run uuid.UUID) extendUnit {
	x.t.Helper()
	var raw string
	err := x.probe.QueryRow(x.ctx, `SELECT jsonb_build_object('status', r.status, 'ext', r.budget_extension_seconds,
		'paused', r.budget_paused_seconds,
		'extends', (SELECT coalesce(jsonb_agg(coalesce(i.body, '') ORDER BY i.id), '[]'::jsonb) FROM run_user_inputs i WHERE i.run_id = r.id AND i.kind = 'extend'),
		'resumes', (SELECT count(*) FROM run_user_inputs i WHERE i.run_id = r.id AND i.kind = 'resume'))::text
		FROM runs r WHERE r.id = $1`, run).Scan(&raw)
	if err != nil {
		x.t.Fatalf("read the unit: %v", err)
	}
	var u extendUnit
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		x.t.Fatalf("decode %s: %v", raw, err)
	}
	return u
}

func (x *extFix) requireUnit(label string, run uuid.UUID, want extendUnit) {
	x.t.Helper()
	if got := x.visibleExtendUnit(run); !unitMatches(got, want) {
		x.t.Fatalf("%s: the unit is %+v, want %+v", label, got, want)
	}
}

// requireRefused fails unless err is want (and not a transaction failure) and the press wrote and
// published nothing.
func (x *extFix) requireRefused(label string, run uuid.UUID, before string, err, want error) {
	x.t.Helper()
	if !errors.Is(err, want) || errors.Is(err, ErrGateTxNotStarted) || errors.Is(err, ErrCommitUncertain) {
		x.t.Fatalf("%s: press = %v, want %v", label, err, want)
	}
	x.requireUnchanged(run, before)
}

// The happy path of an active Extend: the press adds the step and one audit row naming the exact
// seconds, publishes nothing (the run keeps running), reports OnCommitted after COMMIT, takes no
// worker lock and reads the fresh-resume guard and the settings rows under the run lock.
func TestCardExtendActiveLiveDB(t *testing.T) {
	x := newExtFix(t)
	tap := x.tap()
	run := x.extendRun(wallPtr(3600), 50*time.Minute)
	snap := x.draw(run, 3600)
	startedAt := x.mustRunRow(run).StartedAt.Time

	var atCommit extendUnit
	calls := 0
	a := x.anchorOf(run)
	a.OnCommitted = func() { calls++; atCommit = x.visibleExtendUnit(run) }
	res, err := x.pressExtendWith(run, snap, a)
	if err != nil || res.ExtensionSeconds == nil || *res.ExtensionSeconds != 3600 || res.Resumed || res.ServerSide {
		t.Fatalf("press = %+v, %v; want a 3600s extension of a running run", res, err)
	}
	if res.DeadlineAt == nil || !res.DeadlineAt.Equal(startedAt.Add(2*time.Hour)) {
		t.Fatalf("deadline = %v, want started_at + 3600s wall + 3600s extension = %v", res.DeadlineAt, startedAt.Add(2*time.Hour))
	}
	want := extendUnit{Status: "running", Ext: 3600, Extends: []string{cardExtendActiveBody}, Resumes: 0}
	x.requireUnit("after the press", run, want)
	if calls != 1 || !reflect.DeepEqual(atCommit, want) {
		t.Fatalf("OnCommitted ran %d times and saw %+v, want once, after COMMIT, seeing %+v", calls, atCommit, want)
	}
	if got := x.bc.seen(); len(got) != 0 {
		t.Fatalf("an active extend published states %v", got)
	}
	wantSeq := cardSeq(cardAuthority, []string{"GetActiveFreshResumeForRun", "ListAppSettings", "CreateExtendInput"})
	if got := tap.sequence(); !reflect.DeepEqual(got, wantSeq) {
		t.Fatalf("query sequence = %v, want %v (no worker lock)", got, wantSeq)
	}
	x.requireAllFree(run, x.wkr.ID)
}

// The happy path of a wall-park Extend: the run resumes (queued) with the extension, an extend and a
// resume audit row, and the queued publication runs after OnCommitted, on the real service.
func TestCardExtendWallParkLiveDB(t *testing.T) {
	x := newExtFix(t)
	ev := x.recordEvents()
	tap := x.tap()
	run := x.parkedRun(0)
	snap := x.draw(run, 3600)

	a := x.anchorOf(run)
	a.OnCommitted = func() { ev.add("OnCommitted(" + x.visibleExtendUnit(run).Status + ")") }
	res, err := x.pressExtendWith(run, snap, a)
	if err != nil || !res.Resumed || res.ExtensionSeconds == nil || *res.ExtensionSeconds != 3600 || res.DeadlineAt == nil {
		t.Fatalf("press = %+v, %v; want a resumed run with a 3600s extension and a deadline", res, err)
	}
	x.requireUnit("after the press", run, resumedWallParkUnit(cardExtendParkBody))
	if got, want := ev.all(), []string{"OnCommitted(queued)", "PublishState:queued"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v (the queued publication after OnCommitted)", got, want)
	}
	wantSeq := cardSeq(cardAuthority, []string{"GetActiveFreshResumeForRun", "ListAppSettings", "ExtendAndResumeWallPark"})
	if got := tap.sequence(); !reflect.DeepEqual(got, wantSeq) {
		t.Fatalf("query sequence = %v, want %v", got, wantSeq)
	}
	x.requireAllFree(run, x.wkr.ID)
}

// The same card press is applied once: the second finds the extension total moved. Concurrent
// presses of one snapshot serialize on the run lock and exactly one wins.
func TestCardExtendReplayLiveDB(t *testing.T) {
	t.Run("the same snapshot twice", func(t *testing.T) {
		x := newExtFix(t)
		run := x.extendRun(wallPtr(3600), 50*time.Minute)
		snap := x.draw(run, 3600)
		if _, err := x.pressExtend(run, snap); err != nil {
			t.Fatalf("first press = %v", err)
		}
		before := x.snapshot(run)
		_, err := x.pressExtend(run, snap)
		x.requireRefused("second press", run, before, err, ErrExtendStale)
		x.requireUnit("after both presses", run, extendUnit{Status: "running", Ext: 3600, Extends: []string{cardExtendActiveBody}})
	})

	t.Run("a wall-park snapshot twice", func(t *testing.T) {
		x := newExtFix(t)
		run := x.parkedRun(0)
		snap := x.draw(run, 3600)
		if _, err := x.pressExtend(run, snap); err != nil {
			t.Fatalf("first press = %v", err)
		}
		before := x.snapshot(run)
		_, err := x.pressExtend(run, snap)
		if !errors.Is(err, ErrExtendStale) || errors.Is(err, ErrGateTxNotStarted) {
			t.Fatalf("second press = %v, want ErrExtendStale", err)
		}
		if after := x.snapshot(run); after != before {
			t.Fatalf("the second press wrote:\nbefore %s\nafter  %s", before, after)
		}
		// The first press's own resume is the one publication; the replay published nothing.
		if got := x.bc.seen(); !reflect.DeepEqual(got, []string{"queued"}) {
			t.Fatalf("published states = %v, want exactly the first press's queued", got)
		}
		x.requireUnit("after both presses", run, resumedWallParkUnit(cardExtendParkBody))
	})

	t.Run("concurrent presses", func(t *testing.T) {
		x := newExtFix(t)
		run := x.extendRun(wallPtr(3600), 50*time.Minute)
		snap := x.draw(run, 3600)
		const n = 5
		errs := make(chan error, n)
		var start sync.WaitGroup
		start.Add(1)
		for range n {
			go func() {
				start.Wait()
				_, err := x.pressExtend(run, snap)
				errs <- err
			}()
		}
		start.Done()
		var ok, stale int
		for range n {
			switch err := <-errs; {
			case err == nil:
				ok++
			case errors.Is(err, ErrExtendStale) && !errors.Is(err, ErrGateTxNotStarted):
				stale++
			default:
				t.Fatalf("press = %v, want success or ErrExtendStale", err)
			}
		}
		if ok != 1 || stale != n-1 {
			t.Fatalf("%d presses won and %d were stale, want 1 and %d", ok, stale, n-1)
		}
		x.requireUnit("after the race", run, extendUnit{Status: "running", Ext: 3600, Extends: []string{cardExtendActiveBody}})
	})
}

// A card drawn on a running run whose run has since parked at its time budget is not replayed as a
// resuming extend: ErrExtendModeChanged, nothing written. A card drawn on a park whose run has been
// resumed is stale.
func TestCardExtendModeChangedLiveDB(t *testing.T) {
	t.Run("running to wall park", func(t *testing.T) {
		x := newExtFix(t)
		run := x.extendRun(wallPtr(3600), 50*time.Minute)
		snap := x.draw(run, 3600)
		x.exec(`UPDATE runs SET status = 'paused', hold_reason = 'budget_exhausted', status_since = now() WHERE id = $1`, run)
		before := x.snapshot(run)
		_, err := x.pressExtend(run, snap)
		x.requireRefused("press", run, before, err, ErrExtendModeChanged)
		x.requireUnit("after the press", run, extendUnit{Status: "paused", Ext: 0, Extends: []string{}})
	})
	t.Run("wall park to running", func(t *testing.T) {
		x := newExtFix(t)
		run := x.parkedRun(0)
		snap := x.draw(run, 3600)
		x.exec(`UPDATE runs SET status = 'running', hold_reason = NULL WHERE id = $1`, run)
		before := x.snapshot(run)
		_, err := x.pressExtend(run, snap)
		x.requireRefused("press", run, before, err, ErrExtendStale)
	})
}

// Every way the run can have moved since the card was drawn is stale and writes nothing.
func TestCardExtendStaleLiveDB(t *testing.T) {
	type tc struct {
		name   string
		wall   *int32
		ago    time.Duration
		secs   int
		parked bool
		mutate string
	}
	for _, c := range []tc{
		{name: "another extension landed", wall: wallPtr(3600), ago: 50 * time.Minute, secs: 3600, mutate: `budget_extension_seconds = 600`},
		{name: "paused seconds moved", wall: wallPtr(3600), ago: 50 * time.Minute, secs: 3600, mutate: `budget_paused_seconds = 10`},
		{name: "finalize seconds moved", wall: wallPtr(3600), ago: 50 * time.Minute, secs: 3600, mutate: `budget_finalize_seconds = 1800`},
		{name: "the wall moved", wall: wallPtr(3600), ago: 50 * time.Minute, secs: 3600, mutate: `budget_wall_seconds = 3601`},
		{name: "the wall was frozen", wall: nil, ago: 110 * time.Minute, secs: 3600, mutate: `budget_wall_seconds = 7200`},
		{name: "started_at moved by a microsecond", wall: wallPtr(3600), ago: 50 * time.Minute, secs: 3600, mutate: `started_at = started_at + interval '1 microsecond'`},
		{name: "the run is awaiting input", wall: wallPtr(3600), ago: 50 * time.Minute, secs: 3600, mutate: `status = 'awaiting_input'`},
		{name: "the run is queued", wall: wallPtr(3600), ago: 50 * time.Minute, secs: 3600, mutate: `status = 'queued'`},
		{name: "the card offered another step", wall: wallPtr(3600), ago: 50 * time.Minute, secs: 1800, mutate: `updated_at = updated_at`},
		{name: "a later park", parked: true, secs: 3600, mutate: `status_since = status_since + interval '1 minute'`},
		{name: "the park's extension moved", parked: true, secs: 3600, mutate: `budget_extension_seconds = 60`},
		{name: "the park holds for another reason", parked: true, secs: 3600, mutate: `hold_reason = 'iteration_budget_exhausted'`},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newExtFix(t)
			var run uuid.UUID
			if c.parked {
				run = x.parkedRun(0)
			} else {
				run = x.extendRun(c.wall, c.ago)
			}
			snap := x.draw(run, c.secs)
			x.exec(`UPDATE runs SET `+c.mutate+` WHERE id = $1`, run)
			before := x.snapshot(run)
			_, err := x.pressExtend(run, snap)
			x.requireRefused("press", run, before, err, ErrExtendStale)
			x.requireAllFree(run, x.wkr.ID)
		})
	}
}

// A running run is extended only inside the minutes before its deadline (the 15 the card offers it
// in, plus the minute a press takes): one microsecond past the window is stale, the window's edge
// and an overdue run apply.
func TestCardExtendWindowLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name string
		// untilDeadline is how far the service clock is from the run's deadline.
		untilDeadline time.Duration
		want          error
	}{
		{"the edge of the window", 16 * time.Minute, nil},
		{"one microsecond outside", 16*time.Minute + time.Microsecond, ErrExtendStale},
		{"an hour out", time.Hour, ErrExtendStale},
		{"overdue", -10 * time.Minute, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newExtFix(t)
			run := x.extendRun(wallPtr(3600), 50*time.Minute)
			deadline := x.mustRunRow(run).StartedAt.Time.Add(time.Hour)
			x.svc.SetClock(func() time.Time { return deadline.Add(-tc.untilDeadline) })
			snap := x.draw(run, 3600)
			before := x.snapshot(run)
			_, err := x.pressExtend(run, snap)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("press = %v, want it applied", err)
				}
				x.requireUnit("after the press", run, extendUnit{Status: "running", Ext: 3600, Extends: []string{cardExtendActiveBody}})
				return
			}
			x.requireRefused("press", run, before, err, tc.want)
		})
	}
}

// A running run with no start time has no deadline: the press is stale and writes nothing.
func TestCardExtendNoDeadlineLiveDB(t *testing.T) {
	x := newExtFix(t)
	run := x.run(false) // started_at is NULL
	snap := CardExtendSnapshot{Mode: CardExtendModeActive, RunTimeoutNanos: int64(x.svc.p.RunTimeout), Secs: 3600}
	before := x.snapshot(run)
	_, err := x.pressExtend(run, snap)
	x.requireRefused("press", run, before, err, ErrExtendStale)
	x.requireUnit("after the press", run, extendUnit{Status: "running", Extends: []string{}})
}

// A started_at with non-zero microseconds survives the codec and the press.
func TestCardExtendMicrosecondStartLiveDB(t *testing.T) {
	x := newExtFix(t)
	run := x.run(false)
	started := time.Now().Add(-50 * time.Minute).Truncate(time.Second).Add(123457 * time.Microsecond)
	x.exec(`UPDATE runs SET started_at = $2, budget_wall_seconds = 3600 WHERE id = $1`, run, started)
	snap := x.draw(run, 3600)
	if snap.StartedAt.Nanosecond() != 123457000 {
		t.Fatalf("decoded started_at = %v, want .123457", snap.StartedAt)
	}
	if _, err := x.pressExtend(run, snap); err != nil {
		t.Fatalf("press = %v, want a started_at with microseconds accepted", err)
	}
	x.requireUnit("after the press", run, extendUnit{Status: "running", Ext: 3600, Extends: []string{cardExtendActiveBody}})
}

// The fence comes first: a press on a replaced card is answered by the fence even when the snapshot
// is also stale, and writes nothing.
func TestCardExtendFenceFirstLiveDB(t *testing.T) {
	t.Run("invalidated delivery and a stale token", func(t *testing.T) {
		x := newExtFix(t)
		run := x.extendRun(wallPtr(3600), 50*time.Minute)
		snap := x.draw(run, 3600)
		x.exec(`UPDATE runs SET budget_extension_seconds = 600 WHERE id = $1`, run)
		x.gfInvalidate(run)
		before := x.snapshot(run)
		_, err := x.pressExtend(run, snap)
		x.requireRefused("press", run, before, err, ErrCardDeliveryInvalidated)
		if errors.Is(err, ErrExtendStale) {
			t.Fatalf("press = %v, want the fence, not stale", err)
		}
	})
	t.Run("another message and a stale token", func(t *testing.T) {
		x := newExtFix(t)
		run := x.parkedRun(0)
		snap := x.draw(run, 3600)
		x.exec(`UPDATE runs SET status_since = status_since + interval '1 minute' WHERE id = $1`, run)
		before := x.snapshot(run)
		a := x.anchorOf(run)
		a.RootTS = "root-other"
		_, err := x.pressExtendWith(run, snap, a)
		x.requireRefused("press", run, before, err, ErrCardAnchorMoved)
	})
}

// A NULL wall's deadline falls back to the service's RUN_TIMEOUT, so the token carries it at full
// precision and a press under another RUN_TIMEOUT is stale.
func TestCardExtendNullWallRunTimeoutLiveDB(t *testing.T) {
	const ago = 5*time.Hour + 50*time.Minute
	t.Run("the same RUN_TIMEOUT applies", func(t *testing.T) {
		x := newExtFix(t)
		x.svc.p.RunTimeout = 6 * time.Hour
		run := x.extendRun(nil, ago)
		if _, err := x.pressExtend(run, x.draw(run, 3600)); err != nil {
			t.Fatalf("press = %v, want it applied", err)
		}
		x.requireUnit("after the press", run, extendUnit{Status: "running", Ext: 3600, Extends: []string{cardExtendActiveBody}})
	})
	t.Run("a token drawn under 6h05m against a 6h service", func(t *testing.T) {
		x := newExtFix(t)
		x.svc.p.RunTimeout = 6 * time.Hour
		run := x.extendRun(nil, ago)
		r := x.mustRunRow(run)
		snap, ok := CardExtendSnapshotFor(r, 6*time.Hour+5*time.Minute, 3600)
		if !ok {
			t.Fatal("no snapshot")
		}
		before := x.snapshot(run)
		_, err := x.pressExtend(run, snap)
		x.requireRefused("press", run, before, err, ErrExtendStale)
	})
	t.Run("a token drawn under 6h against a service 500ms longer", func(t *testing.T) {
		x := newExtFix(t)
		x.svc.p.RunTimeout = 6*time.Hour + 500*time.Millisecond
		run := x.extendRun(nil, ago)
		r := x.mustRunRow(run)
		snap, ok := CardExtendSnapshotFor(r, 6*time.Hour, 3600)
		if !ok {
			t.Fatal("no snapshot")
		}
		before := x.snapshot(run)
		_, err := x.pressExtend(run, snap)
		x.requireRefused("press", run, before, err, ErrExtendStale)
	})
}

// The cap is read from the committed settings rows under the settings lock, never from the cache:
// a smaller cap makes the offered step stale, a cap of 0 disables the press even while the cache
// still serves the old value, and a service without the rows reader is disabled.
func TestCardExtendCapLiveDB(t *testing.T) {
	t.Run("a cap of 1800 against a token for 3600", func(t *testing.T) {
		x := newExtFix(t)
		x.setCap("1800")
		run := x.extendRun(wallPtr(3600), 50*time.Minute)
		snap := x.draw(run, 3600)
		before := x.snapshot(run)
		_, err := x.pressExtend(run, snap)
		x.requireRefused("press", run, before, err, ErrExtendStale)
	})
	t.Run("a cap of 1800 against a token for 1800", func(t *testing.T) {
		x := newExtFix(t)
		x.setCap("1800")
		run := x.extendRun(wallPtr(3600), 50*time.Minute)
		if _, err := x.pressExtend(run, x.draw(run, 1800)); err != nil {
			t.Fatalf("press = %v, want it applied", err)
		}
		x.requireUnit("after the press", run, extendUnit{Status: "running", Ext: 1800, Extends: []string{"extend +30m (1800s, from Slack; max 30m per extension)"}})
	})
	t.Run("a cap under a minute leaves no step", func(t *testing.T) {
		x := newExtFix(t)
		x.setCap("30")
		run := x.extendRun(wallPtr(3600), 50*time.Minute)
		snap := x.draw(run, 3600)
		before := x.snapshot(run)
		_, err := x.pressExtend(run, snap)
		x.requireRefused("press", run, before, err, ErrExtensionLimitReached)
	})
	t.Run("a cap of 0 written after the cache was warmed at 3600", func(t *testing.T) {
		x := newExtFix(t)
		x.setCap("3600")
		if got, err := x.cache.RunExtensionCapSeconds(x.ctx); err != nil || got != 3600 {
			t.Fatalf("warm cache = %d, %v; want 3600", got, err)
		}
		run := x.extendRun(wallPtr(3600), 50*time.Minute)
		snap := x.draw(run, 3600)
		x.setCap("0")
		if got, _ := x.cache.RunExtensionCapSeconds(x.ctx); got != 3600 {
			t.Fatalf("the cache already serves %d: the test would not show the press ignoring it", got)
		}
		before := x.snapshot(run)
		_, err := x.pressExtend(run, snap)
		x.requireRefused("press", run, before, err, ErrExtendDisabled)
	})
	t.Run("no settings reader", func(t *testing.T) {
		x := newExtFix(t)
		x.svc.SetHealthSettings(nil)
		run := x.extendRun(wallPtr(3600), 50*time.Minute)
		snap := x.draw(run, 3600)
		before := x.snapshot(run)
		_, err := x.pressExtend(run, snap)
		x.requireRefused("press", run, before, err, ErrExtendDisabled)
	})
	t.Run("a reader without the rows accessor", func(t *testing.T) {
		x := newExtFix(t)
		x.svc.SetHealthSettings(fakeHealthSettings{enabled: true, runExtensionCap: 57600})
		run := x.extendRun(wallPtr(3600), 50*time.Minute)
		snap := x.draw(run, 3600)
		before := x.snapshot(run)
		_, err := x.pressExtend(run, snap)
		x.requireRefused("press", run, before, err, ErrExtendDisabled)
	})
}

// The step is the room left under the total-time limit when that is smaller than an hour, and the
// audit row names the exact seconds. Room 1559: a whole-minute label would have rounded it away.
func TestCardExtendExactStepLiveDB(t *testing.T) {
	// room = MaxRunWallSeconds - 72h reserve - 1800 finalize allowance - extension.
	const ext = MaxRunWallSeconds - 72*3600 - 1800 - 1559
	x := newExtFix(t)
	run := x.extendRun(wallPtr(3600), 50*time.Minute)
	// Move the deadline back inside the window of the large extension: deadline = started + 3600 + ext.
	x.exec(`UPDATE runs SET budget_extension_seconds = $2, started_at = now() - ($3::bigint * interval '1 second') WHERE id = $1`, run, ext, 3600+ext-600)

	t.Run("a token for an hour is stale", func(t *testing.T) {
		snap := x.draw(run, 3600)
		before := x.snapshot(run)
		_, err := x.pressExtend(run, snap)
		x.requireRefused("press", run, before, err, ErrExtendStale)
	})
	t.Run("a token for the room applies exactly the room", func(t *testing.T) {
		snap := x.draw(run, 1559)
		res, err := x.pressExtend(run, snap)
		if err != nil || res.ExtensionSeconds == nil || *res.ExtensionSeconds != ext+1559 {
			t.Fatalf("press = %+v, %v; want a total of %d", res, err, ext+1559)
		}
		u := x.visibleExtendUnit(run)
		if u.Ext != ext+1559 || len(u.Extends) != 1 || !strings.Contains(u.Extends[0], "+25m 59s") || !strings.Contains(u.Extends[0], "(1559s") {
			t.Fatalf("unit = %+v, want the counter at %d and one extend row naming +25m 59s and (1559s", u, ext+1559)
		}
	})
	t.Run("no room is refused", func(t *testing.T) {
		before := x.snapshot(run)
		_, err := x.pressExtend(run, CardExtendSnapshot{Mode: CardExtendModeActive, Ext: ext + 1559, StartedAt: x.mustRunRow(run).StartedAt.Time,
			WallSeconds: wallPtr(3600), Secs: 60})
		x.requireRefused("press", run, before, err, ErrExtensionLimitReached)
	})
}

// Runs and states a card Extend refuses outright, in the order the transaction decides them, each
// writing nothing.
func TestCardExtendRefusalsLiveDB(t *testing.T) {
	freshResume := func(x *extFix, run uuid.UUID) {
		x.exec(`INSERT INTO run_fresh_resumes (run_id, user_id, request_id, evidence_generation, evidence_kind, checkpoint_ref, sha, candidate_token)
			VALUES ($1, $2, $3, 2, 'checkpoint_ref', 'refs/uzi-checkpoints/x', $4, 'tok')`, run, x.userID, uuid.New(), strings.Repeat("a", 40))
	}
	for _, c := range []struct {
		name string
		// setup returns the run and the snapshot to press with.
		setup func(x *extFix) (uuid.UUID, CardExtendSnapshot)
		want  error
	}{
		{"an active fresh resume on an admissible active run", func(x *extFix) (uuid.UUID, CardExtendSnapshot) {
			run := x.extendRun(wallPtr(3600), 50*time.Minute)
			snap := x.draw(run, 3600)
			freshResume(x, run)
			return run, snap
		}, ErrExtendFreshResume},
		{"an active fresh resume on a wall park", func(x *extFix) (uuid.UUID, CardExtendSnapshot) {
			run := x.parkedRun(0)
			snap := x.draw(run, 3600)
			freshResume(x, run)
			return run, snap
		}, ErrExtendFreshResume},
		{"a job", func(x *extFix) (uuid.UUID, CardExtendSnapshot) {
			run := x.extendRun(wallPtr(3600), 50*time.Minute)
			snap := x.draw(run, 3600)
			x.exec(`UPDATE runs SET kind = 'job', repo_id = NULL, issue_iid = NULL, branch = NULL, job_type = 'research' WHERE id = $1`, run)
			return run, snap
		}, ErrExtendNotTimed},
		{"an interactive task", func(x *extFix) (uuid.UUID, CardExtendSnapshot) {
			run := x.extendRun(wallPtr(3600), 50*time.Minute)
			snap := x.draw(run, 3600)
			x.exec(`UPDATE runs SET kind = 'task', issue_iid = NULL, interactive = true, branch = 'uzi/interactive-test' WHERE id = $1`, run)
			return run, snap
		}, ErrExtendNotTimed},
		{"an eval grade", func(x *extFix) (uuid.UUID, CardExtendSnapshot) {
			run := x.extendRun(wallPtr(3600), 50*time.Minute)
			snap := x.draw(run, 3600)
			x.exec(`UPDATE runs SET kind = 'eval_grade', issue_iid = NULL, harness = 'claude', report_only = true WHERE id = $1`, run)
			return run, snap
		}, ErrExtendNotTimed},
		{"an eval trial wall park", func(x *extFix) (uuid.UUID, CardExtendSnapshot) {
			run := x.parkedRun(0)
			snap := x.draw(run, 3600)
			x.exec(`UPDATE runs SET kind = 'eval_trial', issue_iid = NULL, report_only = true WHERE id = $1`, run)
			return run, snap
		}, ErrEvalInputNotAllowed},
		{"a base-attestation hold", func(x *extFix) (uuid.UUID, CardExtendSnapshot) {
			run := x.extendRun(wallPtr(3600), 50*time.Minute)
			snap := x.draw(run, 3600)
			x.exec(`UPDATE runs SET status = 'paused', hold_reason = 'base_attestation_missing', status_since = now() WHERE id = $1`, run)
			return run, snap
		}, ErrBaseAttestationHeld},
		{"a terminal run", func(x *extFix) (uuid.UUID, CardExtendSnapshot) {
			run := x.extendRun(wallPtr(3600), 50*time.Minute)
			snap := x.draw(run, 3600)
			x.exec(`UPDATE runs SET status = 'completed', finished_at = now() WHERE id = $1`, run)
			return run, snap
		}, ErrRunTerminal},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newExtFix(t)
			run, snap := c.setup(x)
			before := x.snapshot(run)
			_, err := x.pressExtend(run, snap)
			x.requireRefused("press", run, before, err, c.want)
			x.requireAllFree(run, x.wkr.ID)
		})
	}
}

// Another owner's run, another Slack member's press and an absent run are ErrRunNotFound, with nothing
// written.
func TestCardExtendOwnershipLiveDB(t *testing.T) {
	t.Run("foreign owner", func(t *testing.T) {
		x := newExtFix(t)
		run := x.extendRun(wallPtr(3600), 50*time.Minute)
		snap := x.draw(run, 3600)
		other, otherSlack := x.otherOwner()
		before := x.snapshot(run)
		_, err := x.svc.ExtendFromCard(x.ctx, other, run, snap, CardAnchor{ChannelID: "D-" + run.String(), RootTS: "root-" + run.String(), PresserSlackID: otherSlack})
		x.requireRefused("press", run, before, err, ErrRunNotFound)
	})
	t.Run("another Slack member presses the owner's card", func(t *testing.T) {
		x := newExtFix(t)
		run := x.extendRun(wallPtr(3600), 50*time.Minute)
		snap := x.draw(run, 3600)
		_, otherSlack := x.otherOwner()
		a := x.anchorOf(run)
		a.PresserSlackID = otherSlack
		before := x.snapshot(run)
		_, err := x.pressExtendWith(run, snap, a)
		x.requireRefused("press", run, before, err, ErrRunNotFound)
	})
	t.Run("absent run", func(t *testing.T) {
		x := newExtFix(t)
		run := x.extendRun(wallPtr(3600), 50*time.Minute)
		snap := x.draw(run, 3600)
		if _, err := x.svc.ExtendFromCard(x.ctx, x.userID, uuid.New(), snap, x.anchorOf(run)); !errors.Is(err, ErrRunNotFound) {
			t.Fatalf("press = %v, want ErrRunNotFound", err)
		}
	})
}

// The transaction boundary of an Extend press, for the active and the wall-park arm: through the
// beforeCommit hook, which runs after every write and immediately before COMMIT, another session
// sees none of the unit; after COMMIT it sees all of it in one statement (for the wall park: the
// queued status, the extension, the banked paused seconds, the extend and the resume audit row); a
// hook error and a request cancelled after the writes leave nothing and no lock.
func TestCardExtendTransactionBoundaryLiveDB(t *testing.T) {
	for _, mode := range []struct {
		name      string
		seed      func(x *extFix) uuid.UUID
		unchanged extendUnit
		committed extendUnit
		inTx      func(store.Run) bool
	}{
		{"active", func(x *extFix) uuid.UUID { return x.extendRun(wallPtr(3600), 50*time.Minute) },
			extendUnit{Status: "running", Extends: []string{}},
			extendUnit{Status: "running", Ext: 3600, Extends: []string{cardExtendActiveBody}},
			func(r store.Run) bool { return r.Status == "running" && r.BudgetExtensionSeconds == 3600 }},
		{"wall park", func(x *extFix) uuid.UUID { return x.parkedRun(0) },
			extendUnit{Status: "paused", Extends: []string{}},
			resumedWallParkUnit(cardExtendParkBody),
			func(r store.Run) bool {
				return r.Status == "queued" && r.BudgetExtensionSeconds == 3600 && r.BudgetPausedSeconds >= bankedWallParkSeconds
			}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Run("invisible until COMMIT, then visible together", func(t *testing.T) {
				x := newExtFix(t)
				run := mode.seed(x)
				snap := x.draw(run, 3600)
				x.requireUnit("before the press", run, mode.unchanged)
				var (
					hookRan   int
					duringTx  extendUnit
					ownerView store.Run
				)
				x.svc.cardTx.beforeCommit = func(ctx context.Context, q *store.Queries) error {
					hookRan++
					var err error
					if ownerView, err = q.GetRunByID(ctx, run); err != nil {
						return err
					}
					duringTx = x.visibleExtendUnit(run)
					return nil
				}
				if _, err := x.pressExtend(run, snap); err != nil {
					t.Fatalf("press = %v", err)
				}
				if hookRan != 1 {
					t.Fatalf("beforeCommit ran %d times, want 1", hookRan)
				}
				if !mode.inTx(ownerView) {
					t.Fatalf("at the hook the press's own session sees %+v, want its writes in place", ownerView)
				}
				if !reflect.DeepEqual(duringTx, mode.unchanged) {
					t.Fatalf("at the hook another session sees %+v, want none of the unit (%+v)", duringTx, mode.unchanged)
				}
				x.requireUnit("after COMMIT", run, mode.committed)
			})

			t.Run("a hook error leaves nothing", func(t *testing.T) {
				x := newExtFix(t)
				run := mode.seed(x)
				snap := x.draw(run, 3600)
				before := x.snapshot(run)
				boom := errors.New("hook failed after the writes")
				x.svc.cardTx.beforeCommit = func(context.Context, *store.Queries) error { return boom }
				committed := 0
				a := x.anchorOf(run)
				a.OnCommitted = func() { committed++ }
				_, err := x.pressExtendWith(run, snap, a)
				if !errors.Is(err, ErrGateTxNotStarted) || !errors.Is(err, boom) || errors.Is(err, ErrCommitUncertain) {
					t.Fatalf("press = %v, want ErrGateTxNotStarted wrapping the hook error", err)
				}
				x.requireUnit("after the aborted press", run, mode.unchanged)
				x.requireUnchanged(run, before)
				x.requireAllFree(run, x.wkr.ID)
				if committed != 0 {
					t.Fatalf("OnCommitted ran %d times for a press that did not commit", committed)
				}
			})

			t.Run("a request cancelled after the writes leaves nothing and no lock", func(t *testing.T) {
				x := newExtFix(t)
				run := mode.seed(x)
				snap := x.draw(run, 3600)
				before := x.snapshot(run)
				ctx, cancel := context.WithCancel(x.ctx)
				defer cancel()
				x.svc.cardTx.beforeCommit = func(context.Context, *store.Queries) error { cancel(); return nil }
				committed := 0
				a := x.anchorOf(run)
				a.OnCommitted = func() { committed++ }
				_, err := x.svc.ExtendFromCard(ctx, x.userID, run, snap, a)
				if err == nil || !errors.Is(err, context.Canceled) || !errors.Is(err, ErrGateTxNotStarted) {
					t.Fatalf("press = %v, want ErrGateTxNotStarted wrapping context.Canceled", err)
				}
				x.requireUnit("after the cancelled press", run, mode.unchanged)
				x.requireUnchanged(run, before)
				x.requireAllFree(run, x.wkr.ID)
				if committed != 0 {
					t.Fatalf("OnCommitted ran %d times for a cancelled press", committed)
				}
			})
		})
	}
}

// commitFailBeginner begins real transactions whose COMMIT rolls the transaction back and reports an
// error, the way a COMMIT whose outcome the client cannot know looks to the caller.
type commitFailBeginner struct{ inner TxBeginner }

func (b commitFailBeginner) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := b.inner.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return commitFailTx{tx}, nil
}

type commitFailTx struct{ pgx.Tx }

func (t commitFailTx) Commit(ctx context.Context) error {
	_ = t.Rollback(ctx)
	return errors.New("connection lost during COMMIT")
}

// A COMMIT that fails is ErrCommitUncertain: OnCommitted does not run and nothing is published, for
// the Extend press and for the Cancel press that shares its transaction.
func TestCardCommitFailureLiveDB(t *testing.T) {
	t.Run("extend, active", func(t *testing.T) {
		x := newExtFix(t)
		x.svc.SetTxBeginner(commitFailBeginner{x.pool})
		run := x.extendRun(wallPtr(3600), 50*time.Minute)
		snap := x.draw(run, 3600)
		before := x.snapshot(run)
		calls := 0
		a := x.anchorOf(run)
		a.OnCommitted = func() { calls++ }
		_, err := x.pressExtendWith(run, snap, a)
		if !errors.Is(err, ErrCommitUncertain) || errors.Is(err, ErrGateTxNotStarted) {
			t.Fatalf("press = %v, want ErrCommitUncertain", err)
		}
		if calls != 0 {
			t.Fatalf("OnCommitted ran %d times for a press whose COMMIT failed", calls)
		}
		x.requireUnchanged(run, before)
	})
	t.Run("extend, wall park", func(t *testing.T) {
		x := newExtFix(t)
		ev := x.recordEvents()
		x.svc.SetTxBeginner(commitFailBeginner{x.pool})
		run := x.parkedRun(0)
		snap := x.draw(run, 3600)
		before := x.snapshot(run)
		a := x.anchorOf(run)
		a.OnCommitted = func() { ev.add("OnCommitted") }
		_, err := x.pressExtendWith(run, snap, a)
		if !errors.Is(err, ErrCommitUncertain) || errors.Is(err, ErrGateTxNotStarted) {
			t.Fatalf("press = %v, want ErrCommitUncertain", err)
		}
		if got := ev.all(); len(got) != 0 {
			t.Fatalf("events = %v, want no OnCommitted and no queued publication", got)
		}
		x.requireUnchanged(run, before)
	})
	for _, live := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel, live poller %v", live), func(t *testing.T) {
			f := newCardFix(t)
			ev := f.recordEvents()
			f.svc.SetTxBeginner(commitFailBeginner{f.pool})
			run := f.run(live)
			before := f.snapshot(run)
			a := f.anchorOf(run)
			a.OnCommitted = func() { ev.add("OnCommitted") }
			_, err := f.pressWith(run, a)
			if !errors.Is(err, ErrCommitUncertain) || errors.Is(err, ErrGateTxNotStarted) {
				t.Fatalf("press = %v, want ErrCommitUncertain", err)
			}
			if got := ev.all(); len(got) != 0 {
				t.Fatalf("events = %v, want no OnCommitted and no terminal publication", got)
			}
			f.requireUnchanged(run, before)
		})
	}
}

// The web and CLI path is unchanged: no expectations, so the same extend applies twice, with the
// bodies it has always written; a wall-park extend resumes and publishes inline.
func TestCardExtendWebPathUnchangedLiveDB(t *testing.T) {
	t.Run("an active extend adds twice", func(t *testing.T) {
		x := newExtFix(t)
		run := x.extendRun(wallPtr(3600), 50*time.Minute)
		for i := range 2 {
			if _, err := x.svc.SubmitInput(x.ctx, x.userID, run, "extend", "3600", nil); err != nil {
				t.Fatalf("extend %d = %v", i+1, err)
			}
		}
		x.requireUnit("after two extends", run, extendUnit{Status: "running", Ext: 7200, Extends: []string{webExtendActiveBody, webExtendActiveBody}})
	})
	t.Run("a wall-park extend resumes and publishes inline", func(t *testing.T) {
		x := newExtFix(t)
		run := x.parkedRun(0)
		res, err := x.svc.SubmitInput(x.ctx, x.userID, run, "extend", "3600", nil)
		if err != nil || !res.Resumed {
			t.Fatalf("extend = %+v, %v; want a resume", res, err)
		}
		x.requireUnit("after the extend", run, resumedWallParkUnit(webExtendParkBody))
		if got := x.bc.seen(); !reflect.DeepEqual(got, []string{"queued"}) {
			t.Fatalf("published states = %v, want exactly one queued", got)
		}
	})
}

// Deterministic: an uncommitted settings writer holding the exclusive settings lock blocks the press
// BEFORE any row lock. While it waits the run row is free; once the writer commits cap 0 (within the
// press's lock_timeout) the press reads that committed cap and is refused as disabled.
func TestCardExtendWaitsForSettingsWriterLiveDB(t *testing.T) {
	x := newExtFix(t)
	run := x.extendRun(wallPtr(3600), 50*time.Minute)
	snap := x.draw(run, 3600)
	before := x.snapshot(run)

	writer, err := x.pool.Begin(x.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Rollback(context.Background()) })
	// The settings writer's own first statement and write (handler/settings.go).
	if _, err := writer.Exec(x.ctx, "SELECT pg_advisory_xact_lock($1)", store.SettingsMutationLockKey); err != nil {
		t.Fatal(err)
	}
	if _, err := store.New(writer).UpsertAppSetting(x.ctx, store.UpsertAppSettingParams{Key: settings.KeyRunExtensionCapSeconds, Value: "0"}); err != nil {
		t.Fatal(err)
	}
	var writerPid int32
	if err := writer.QueryRow(x.ctx, `SELECT pg_backend_pid()`).Scan(&writerPid); err != nil {
		t.Fatal(err)
	}

	committed := 0
	a := x.anchorOf(run)
	a.OnCommitted = func() { committed++ }
	start := time.Now()
	done := make(chan pressOutcome, 1)
	go func() {
		res, err := x.svc.ExtendFromCard(x.ctx, x.userID, run, snap, a)
		done <- pressOutcome{res, err, time.Now()}
	}()
	x.waitBlockedBy(writerPid, done)
	// The press waits on the settings lock and holds no row lock yet.
	x.requireAllFree(run, x.wkr.ID)
	if err := writer.Commit(x.ctx); err != nil {
		t.Fatal(err)
	}
	r := awaitPress(t, done)
	if !errors.Is(r.err, ErrExtendDisabled) || errors.Is(r.err, ErrGateTxNotStarted) {
		t.Fatalf("press = %v, want ErrExtendDisabled once the writer's cap of 0 committed", r.err)
	}
	if elapsed := r.at.Sub(start); elapsed > 2*time.Second {
		t.Fatalf("the press waited %v, want it within the 2s lock_timeout", elapsed)
	}
	if committed != 0 {
		t.Fatalf("OnCommitted ran %d times for a refused press", committed)
	}
	x.requireUnchanged(run, before)
	x.requireAllFree(run, x.wkr.ID)
}

// SMOKE, not proof: card presses of one snapshot raced against a web extend of the same run never
// surface a deadlock (40P01), a lock-wait timeout (55P03) or a statement timeout (57014), and the
// deltas that land are exactly the web extend's plus at most one card press's. A parked run is
// resumed exactly once, by whichever wall-park extend commits first; when a card press commits that
// resume before the web extend reads the run, the web extend finds a queued run and applies its
// generic arm, a second legitimate extension. The deterministic tests above are the proofs.
func TestCardExtendRaceSmokeLiveDB(t *testing.T) {
	const iterations = 15
	x := newExtFix(t)
	badSQLState := func(err error) bool {
		var pgErr *pgconn.PgError
		return errors.As(err, &pgErr) && (pgErr.Code == "40P01" || pgErr.Code == "55P03" || pgErr.Code == "57014")
	}
	for i := range iterations {
		var (
			run      uuid.UUID
			cardBody string
		)
		parked := i%2 == 1
		if parked {
			run, cardBody = x.parkedRun(0), cardExtendParkBody
		} else {
			run, cardBody = x.extendRun(wallPtr(3600), 50*time.Minute), cardExtendActiveBody
		}
		snap := x.draw(run, 3600)
		const presses = 3
		errs := make([]error, presses+1)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for j := range presses {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[j] = x.pressExtend(run, snap)
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[presses] = x.svc.SubmitInput(x.ctx, x.userID, run, "extend", "3600", nil)
		}()
		close(start)
		wg.Wait()

		won := 0
		for j, err := range errs[:presses] {
			switch {
			case err == nil:
				won++
			case badSQLState(err):
				t.Fatalf("iteration %d: press %d hit %v", i, j, err)
			case !errors.Is(err, ErrExtendStale) && !errors.Is(err, ErrExtendModeChanged):
				t.Fatalf("iteration %d: press %d = %v, want success, ErrExtendStale or ErrExtendModeChanged", i, j, err)
			}
		}
		if badSQLState(errs[presses]) || (errs[presses] != nil && !errors.Is(errs[presses], ErrWallParkChanged)) {
			t.Fatalf("iteration %d: web extend = %v, want success (or the wall park having already resumed)", i, errs[presses])
		}
		web := 0
		if errs[presses] == nil {
			web = 1
		}
		u := x.visibleExtendUnit(run)
		cardRows, webParkRows, webActiveRows := 0, 0, 0
		for _, b := range u.Extends {
			switch b {
			case cardBody:
				cardRows++
			case webExtendParkBody:
				webParkRows++
			case webExtendActiveBody:
				webActiveRows++
			default:
				t.Fatalf("iteration %d: unexpected audit body %q", i, b)
			}
		}
		webRows := webParkRows + webActiveRows
		if won > 1 || cardRows != won || webRows != web || int(u.Ext) != 3600*(won+web) {
			t.Fatalf("iteration %d: %d card presses won and the web extend %d, but the unit is %+v", i, won, web, u)
		}
		if parked {
			// Exactly one wall-park extend (the card's or the web's) resumed the run; a web extend that
			// came after it is the generic arm on the queued run.
			if cardRows+webParkRows != 1 || u.Resumes != 1 || u.Status != "queued" {
				t.Fatalf("iteration %d: a wall park was resumed by %d card and %d web wall-park extends with %d resume rows, want exactly one extend and one resume (unit %+v)",
					i, cardRows, webParkRows, u.Resumes, u)
			}
		} else if web != 1 || webParkRows != 0 || u.Resumes != 0 {
			t.Fatalf("iteration %d: the web extend of a running run did not apply as the generic arm (%v, unit %+v)", i, errs[presses], u)
		}
	}
}

func (x *extFix) mustRunRow(run uuid.UUID) store.Run {
	x.t.Helper()
	r, err := x.q.GetRunByID(x.ctx, run)
	if err != nil {
		x.t.Fatalf("read run %s: %v", run, err)
	}
	return r
}
