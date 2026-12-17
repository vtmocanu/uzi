package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/notifysvc"
	"github.com/vtmocanu/uzi/api/internal/runquestion"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Quiet hours at the notifier (PRD #4850 module 4): what a quiet window defers, the key and class of
// each deferral, what stays posted, the markers that still advance, the decision opt-in, the
// outcomes of a failed deferral and the one read per drained event. All on a fake clock and
// in-memory stores; nothing here needs a database (the SQL of the statements is the store's tests).

// --- fakes

// fakeQuiet is a NotifyPrefsStore that is also a QuietStore. It keeps the live deferred rows the
// statements would have kept, with the one behaviour the notifier relies on: a repeated decision
// key writes nothing and answers pgx.ErrNoRows.
type fakeQuiet struct {
	*fakePrefs

	ctxRow   store.GetSlackNotifyContextRow
	noUser   bool
	ctxErr   error
	ctxReads int
	ctxCtxs  []context.Context // the ctx of every GetSlackNotifyContext call, in order
	// onCtxRead, when set, runs inside every GetSlackNotifyContext call right after the read is
	// recorded: the hook for changing the world while a preference read is in flight.
	onCtxRead func()

	deferCalls int
	deferErr   error
	live       map[string]store.DeferSlackItemParams // "<user>|<key>" -> the latest write of the live row
	writes     int                                   // statements that changed a row
	onDefer    func(store.DeferSlackItemParams)

	durable    []store.DeferSlackNotificationDurableParams
	durableErr error
	settled    map[uuid.UUID]bool // notifications rows that exist and were already settled by someone else
	gone       map[uuid.UUID]bool // notifications rows that no longer exist (pruned before the drain reached them)

	anchored    []store.MarkSlackDecisionAnchoredParams
	anchoredErr error
}

func (f *fakeQuiet) GetSlackNotifyContext(ctx context.Context, _ uuid.UUID) (store.GetSlackNotifyContextRow, error) {
	f.ctxReads++
	f.ctxCtxs = append(f.ctxCtxs, ctx)
	if f.onCtxRead != nil {
		f.onCtxRead()
	}
	switch {
	case f.ctxErr != nil:
		return store.GetSlackNotifyContextRow{}, f.ctxErr
	case f.noUser:
		return store.GetSlackNotifyContextRow{}, pgx.ErrNoRows
	}
	return f.ctxRow, nil
}

func liveKey(user uuid.UUID, key string) string { return user.String() + "|" + key }

// upsert is the write of both deferral statements. A new key inserts the row. A repeated key updates
// only the columns the conflict update sets: the kind and the window end (created_at and a send's
// ownership are not modelled), so the row keeps its first write's class, route and run. A repeated
// decision or overflow key writes nothing (ok = false).
func (f *fakeQuiet) upsert(a store.DeferSlackItemParams) (inserted, ok bool) {
	if f.live == nil {
		f.live = map[string]store.DeferSlackItemParams{}
	}
	k := liveKey(a.UserID, a.ItemKey)
	old, exists := f.live[k]
	switch {
	case !exists:
		f.live[k] = a
	case old.Class == "decision" || old.Class == "overflow":
		return false, false
	default:
		old.Kind, old.WindowEnd = a.Kind, a.WindowEnd
		f.live[k] = old
	}
	f.writes++
	return !exists, true
}

func (f *fakeQuiet) DeferSlackItem(_ context.Context, a store.DeferSlackItemParams) (store.DeferSlackItemRow, error) {
	f.deferCalls++
	if f.onDefer != nil {
		f.onDefer(a)
	}
	if f.deferErr != nil {
		return store.DeferSlackItemRow{}, f.deferErr
	}
	inserted, ok := f.upsert(a)
	if !ok {
		return store.DeferSlackItemRow{}, pgx.ErrNoRows // a repeated decision key writes nothing
	}
	return store.DeferSlackItemRow{ID: uuid.New(), Inserted: inserted}, nil
}

func (f *fakeQuiet) DeferSlackNotificationDurable(_ context.Context, a store.DeferSlackNotificationDurableParams) ([]store.DeferSlackNotificationDurableRow, error) {
	f.durable = append(f.durable, a)
	if f.durableErr != nil {
		return nil, f.durableErr
	}
	switch {
	case f.gone[a.NotificationID]:
		// No notifications row: there is nothing to settle, and the row is inserted all the same.
	case f.settled[a.NotificationID]:
		return nil, nil // the row exists and is already settled: nothing is inserted
	default:
		if f.settled == nil {
			f.settled = map[uuid.UUID]bool{}
		}
		f.settled[a.NotificationID] = true
	}
	inserted, ok := f.upsert(store.DeferSlackItemParams{
		UserID: a.UserID, RunID: a.RunID, Class: a.Class, ItemKey: a.ItemKey, Route: a.Route, Kind: a.Kind, WindowEnd: a.WindowEnd,
	})
	if !ok {
		return nil, nil
	}
	return []store.DeferSlackNotificationDurableRow{{ID: uuid.New(), Inserted: inserted}}, nil
}

// GetSlackDeferredItemByKey answers the live row of the user and key (a fakeQuiet keeps no consumed
// rows), else pgx.ErrNoRows.
func (f *fakeQuiet) GetSlackDeferredItemByKey(_ context.Context, a store.GetSlackDeferredItemByKeyParams) (store.SlackDeferredItem, error) {
	if w, ok := f.live[liveKey(a.UserID, a.ItemKey)]; ok {
		return store.SlackDeferredItem{UserID: w.UserID, RunID: w.RunID, Class: w.Class, ItemKey: w.ItemKey, Route: w.Route, Kind: w.Kind}, nil
	}
	return store.SlackDeferredItem{}, pgx.ErrNoRows
}

func (f *fakeQuiet) MarkSlackDecisionAnchored(_ context.Context, a store.MarkSlackDecisionAnchoredParams) (int64, error) {
	f.anchored = append(f.anchored, a)
	if f.anchoredErr != nil {
		return 0, f.anchoredErr
	}
	k := liveKey(a.UserID, a.ItemKey)
	if _, ok := f.live[k]; ok {
		delete(f.live, k)
		return 1, nil
	}
	return 0, nil
}

// --- fixtures

var (
	// 23:10 on 2026-12-01 in Europe/Bucharest (UTC+2), inside the 22:00-08:00 window.
	quietInside = time.Date(2026, 12, 1, 21, 10, 0, 0, time.UTC)
	// 08:00 local the next morning: the end of that window.
	quietWindowEnd = time.Date(2026, 12, 2, 6, 0, 0, 0, time.UTC)
	// 08:30 local: the window is over.
	quietAfter = time.Date(2026, 12, 2, 6, 30, 0, 0, time.UTC)
	// 14:00 local: far outside the window.
	quietMidday = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
)

func clockTime(hh, mm int) pgtype.Time {
	return pgtype.Time{Microseconds: int64(hh*60+mm) * int64(time.Minute/time.Microsecond), Valid: true}
}

// quietContext is an owner on Ping me for every class with quiet hours 22:00-08:00 in Bucharest.
func quietContext(decisions bool) store.GetSlackNotifyContextRow {
	return store.GetSlackNotifyContextRow{
		Outcome: "ping", Progress: "ping", Health: "ping", Automation: "ping",
		QuietStart: clockTime(22, 0), QuietEnd: clockTime(8, 0), DecisionsRespectQuiet: decisions,
		FencedTz: "Europe/Bucharest",
	}
}

// quietRun is a parity run (its own store, poster and notifier, the anchor seeded) whose
// preferences store is a fakeQuiet and whose clock the test moves.
type quietRun struct {
	*parityRun
	fq  *fakeQuiet
	now time.Time
}

func newQuietRun(t *testing.T, mode parityMode, row store.GetSlackNotifyContextRow, now time.Time) *quietRun {
	t.Helper()
	q := &quietRun{now: now}
	fp := &parityPoster{fakePoster: &fakePoster{dmFor: map[string]string{"U1": "D1", "U2": "D2"}}}
	r := newParityRun(t, mode, 0, parityRunSpec{label: "quiet", noStart: true}, fp, func(n *Notifier) {
		q.fq = &fakeQuiet{fakePrefs: &fakePrefs{live: liveOf(t, n.store), row: pingPrefsRow()}, ctxRow: row}
		WithNotifyPrefs(q.fq)(n)
		n.cards.now = func() time.Time { return q.now }
	})
	r.ls.row = &store.SlackRunMessage{RunID: r.id, ChannelID: "D1", RootTs: "root"}
	q.parityRun = r
	return q
}

func (q *quietRun) fire(status string) {
	q.t.Helper()
	q.rc.Status = status
	q.n.handle(context.Background(), stateEvent{runID: q.id, status: status})
}

func (q *quietRun) nudge(flag string) {
	q.t.Helper()
	q.rc.Health = flag
	q.n.handleHealth(context.Background(), healthEvent{runID: q.id, health: flag, reason: "quiet", nudge: true})
}

func (q *quietRun) row() *store.SlackRunMessage { return q.ls.row }

func (q *quietRun) reconcile() { q.n.handleReconcile(context.Background(), q.id) }

// threadPosts counts the posts under the run's root.
func (q *quietRun) threadPosts() int {
	n := 0
	for _, p := range q.fp.posts {
		if p.ThreadTS != "" {
			n++
		}
	}
	return n
}

func (q *quietRun) wantThreadPosts(want int, what string) {
	q.t.Helper()
	if got := q.threadPosts(); got != want {
		q.t.Fatalf("%s: %d thread posts, want %d: %v", what, got, want, postSteps(q.fp.posts))
	}
}

func (q *quietRun) key(prefix string) string { return prefix + ":" + q.id.String() }

// wantRow asserts the one live deferral row of key and returns it.
func (q *quietRun) wantRow(key, class, kind string) store.DeferSlackItemParams {
	q.t.Helper()
	row, ok := q.fq.live[liveKey(parityUser, key)]
	if !ok {
		q.t.Fatalf("no live deferral row %q; have %v", key, liveKeys(q.fq))
	}
	if row.Class != class || row.Kind != kind || row.Route != "quiet" || row.UserID != parityUser {
		q.t.Fatalf("row %q = class %q kind %q route %q user %s, want %q %q quiet %s", key, row.Class, row.Kind, row.Route, row.UserID, class, kind, parityUser)
	}
	if !row.RunID.Valid || uuid.UUID(row.RunID.Bytes) != q.id {
		q.t.Fatalf("row %q run = %+v, want %s", key, row.RunID, q.id)
	}
	if !row.WindowEnd.Valid || !row.WindowEnd.Time.Equal(quietWindowEnd) {
		q.t.Fatalf("row %q window_end = %+v, want %s (08:00 local)", key, row.WindowEnd, quietWindowEnd)
	}
	return row
}

func liveKeys(f *fakeQuiet) []string {
	out := make([]string, 0, len(f.live))
	for k := range f.live {
		out = append(out, k)
	}
	return out
}

func (q *quietRun) wantNoRows() {
	q.t.Helper()
	if len(q.fq.live) != 0 || q.fq.deferCalls != 0 {
		q.t.Fatalf("no deferral expected, have rows %v after %d calls", liveKeys(q.fq), q.fq.deferCalls)
	}
}

func milestoneStage(r *quietRun) {
	r.rc.MilestonesFrozen = parityMilestones(3)
	r.rc.MilestonesCompleted = parityIDs("M1")
	r.rc.MilestonesInProgress = parityIDs("M2")
}

func gateStage(r *quietRun) {
	r.rc.PlanMd = txt(parityPlanV1)
	r.rc.GateRevision = 3
	r.ls.planCount = 1
}

func questionStage(id string) func(r *quietRun) {
	return func(r *quietRun) {
		r.ls.question = questionJSON(r.t, id, runquestion.Item{Header: "Storage backend", Question: "Which store should the cache use?"})
	}
}

// --- the policy, pure

func TestNotifyViewDefersOnlyTheInformationalClassesInsideTheWindow(t *testing.T) {
	v := viewOfContext(quietContext(true))
	for _, tc := range []struct {
		c    notifyClass
		want bool
	}{
		{classOutcome, true}, {classProgress, true}, {classHealth, true}, {classAutomation, true}, {classAttention, true},
		{classDecision, false}, // a decision waits only through decisionDeferred, with the opt-in
		{classAccount, false},
	} {
		if got, _ := v.defers(tc.c, quietInside); got != tc.want {
			t.Errorf("%s inside the window: defers = %v, want %v", tc.c, got, tc.want)
		}
		if got, _ := v.defers(tc.c, quietMidday); got {
			t.Errorf("%s outside the window defers", tc.c)
		}
	}
	if in, end := v.defers(classOutcome, quietInside); !in || !end.Equal(quietWindowEnd) {
		t.Errorf("window end = %v (%v), want %v", end, in, quietWindowEnd)
	}
}

func TestQuietWindowEdgesAreHalfOpen(t *testing.T) {
	v := viewOfContext(quietContext(false))
	for _, tc := range []struct {
		name string
		at   time.Time
		want bool
	}{
		{"22:00 local is quiet", time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC), true},
		{"21:59 local is not", time.Date(2026, 12, 1, 19, 59, 59, 0, time.UTC), false},
		{"07:59 local is quiet", time.Date(2026, 12, 2, 5, 59, 59, 0, time.UTC), true},
		{"08:00 local is not", quietWindowEnd, false},
	} {
		if got, _ := v.defers(classOutcome, tc.at); got != tc.want {
			t.Errorf("%s: defers = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestViewOfContext(t *testing.T) {
	t.Run("no window when either time is missing or both are equal", func(t *testing.T) {
		for name, row := range map[string]store.GetSlackNotifyContextRow{
			"neither":    {},
			"start only": {QuietStart: clockTime(22, 0)},
			"end only":   {QuietEnd: clockTime(8, 0)},
			"equal":      {QuietStart: clockTime(8, 0), QuietEnd: clockTime(8, 0)},
		} {
			if v := viewOfContext(row); v.quiet.on {
				t.Errorf("%s: a window was read: %+v", name, v.quiet)
			}
		}
	})
	t.Run("the window and its opt-in", func(t *testing.T) {
		v := viewOfContext(quietContext(true))
		if !v.quiet.on || v.quiet.startMin != 22*60 || v.quiet.endMin != 8*60 || !v.quiet.decisions || v.quiet.loc.String() != "Europe/Bucharest" {
			t.Errorf("view = %+v", v.quiet)
		}
	})
	t.Run("no fenced zone falls back to UTC", func(t *testing.T) {
		row := quietContext(false)
		row.FencedTz = ""
		if loc := viewOfContext(row).quiet.loc; loc != time.UTC {
			t.Errorf("zone = %v, want UTC", loc)
		}
	})
	t.Run("the preferences travel with the window", func(t *testing.T) {
		row := quietContext(false)
		row.Progress, row.Automation = "card_only", "off"
		if p := viewOfContext(row).prefs; p.progress != "card_only" || p.automation != "off" || p.outcome != "ping" {
			t.Errorf("prefs = %+v", p)
		}
	})
}

// --- deferral outcomes

type safeToRetryErr struct{}

func (safeToRetryErr) Error() string     { return "nothing was sent" }
func (safeToRetryErr) SafeToRetry() bool { return true }

// realConnectError is the error a pool or connection returns when it cannot reach the server.
func realConnectError(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := pgconn.Connect(ctx, "postgres://u:p@127.0.0.1:1/db?sslmode=disable&connect_timeout=3")
	var ce *pgconn.ConnectError
	if !errors.As(err, &ce) {
		t.Fatalf("connecting to a closed port gave %T %v, want a *pgconn.ConnectError", err, err)
	}
	return err
}

func pgCode(code string) error { return &pgconn.PgError{Code: code, Message: "statement failed"} }

// The one helper that turns a failed deferral into "post as today" or "hold": an error proven to
// have changed nothing posts, and anything else (including every error that leaves the outcome
// unknown) holds, because a lost line is recoverable and a duplicate is not.
func TestClassifyDeferError(t *testing.T) {
	connect := realConnectError(t)
	cases := []struct {
		name string
		err  error
		want deferVerdict
	}{
		{"a row came back", nil, deferWritten},
		{"no row: already deferred or settled", pgx.ErrNoRows, deferHeld},
		{"no row, wrapped", fmt.Errorf("defer: %w", pgx.ErrNoRows), deferHeld},

		{"could not connect", connect, deferPost},
		{"could not connect, wrapped", fmt.Errorf("defer: %w", connect), deferPost},
		{"closed pool", errors.New("closed pool"), deferPost},
		{"closed pool, wrapped", fmt.Errorf("defer: %w", errors.New("closed pool")), deferPost},
		{"pgconn says nothing was sent", safeToRetryErr{}, deferPost},
		{"data exception 22P02", pgCode("22P02"), deferPost},
		{"integrity violation 23505", pgCode("23505"), deferPost},
		{"foreign key violation 23503", pgCode("23503"), deferPost},
		{"check violation 23514", pgCode("23514"), deferPost},
		{"undefined table 42P01", pgCode("42P01"), deferPost},
		{"syntax error 42601", pgCode("42601"), deferPost},
		{"serialization failure 40001", pgCode("40001"), deferPost},
		{"deadlock detected 40P01", pgCode("40P01"), deferPost},
		{"a PgError, wrapped", fmt.Errorf("defer: %w", pgCode("23505")), deferPost},

		{"statement completion unknown 40003", pgCode("40003"), deferHeld},
		{"transaction rollback 40000", pgCode("40000"), deferHeld},
		{"transaction integrity 40002", pgCode("40002"), deferHeld},
		{"connection exception 08006", pgCode("08006"), deferHeld},
		{"connection failure 08003", pgCode("08003"), deferHeld},
		{"out of memory 53200", pgCode("53200"), deferHeld},
		{"too many connections 53300", pgCode("53300"), deferHeld},
		{"query canceled 57014", pgCode("57014"), deferHeld},
		{"admin shutdown 57P01", pgCode("57P01"), deferHeld},
		{"io error 58030", pgCode("58030"), deferHeld},
		{"internal error XX000", pgCode("XX000"), deferHeld},
		{"connection lost after the send", io.ErrUnexpectedEOF, deferHeld},
		{"connection reset", errors.New("write tcp: connection reset by peer"), deferHeld},
		{"context canceled", context.Canceled, deferHeld},
		{"deadline exceeded", context.DeadlineExceeded, deferHeld},
		{"an unrecognised error", errors.New("boom"), deferHeld},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyDeferError(tc.err); got != tc.want {
				t.Fatalf("classifyDeferError(%v) = %d, want %d", tc.err, got, tc.want)
			}
			if wantHolds := tc.want != deferPost; classifyDeferError(tc.err).holds() != wantHolds {
				t.Fatalf("holds() = %v, want %v", !wantHolds, wantHolds)
			}
		})
	}
}

// The text the helper matches for a closed pool is the real pool's, and a pool that cannot reach its
// server fails with a connect error: both are proof that no statement was sent.
func TestDeferErrorsOfARealPool(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cfg, err := pgxpool.ParseConfig("postgres://u:p@127.0.0.1:1/db?sslmode=disable&connect_timeout=3")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("NewWithConfig: %v", err)
	}
	_, err = pool.Exec(ctx, "SELECT 1")
	var ce *pgconn.ConnectError
	if !errors.As(err, &ce) || classifyDeferError(err) != deferPost {
		t.Errorf("an unreachable server: %T %v, verdict %d, want a connect error that posts", err, err, classifyDeferError(err))
	}
	pool.Close()
	_, err = pool.Exec(ctx, "SELECT 1")
	if err == nil || err.Error() != closedPoolMessage || classifyDeferError(err) != deferPost {
		t.Errorf("a closed pool: %v, verdict %d, want %q that posts", err, classifyDeferError(err), closedPoolMessage)
	}
}

// Through the notifier: the verdict decides whether the thread line posts. Everything that does not
// prove "nothing changed" leaves the line unposted, and the marker still advances.
func TestQuietDeferralOutcomesDecideThePost(t *testing.T) {
	connect := realConnectError(t)
	cases := []struct {
		name     string
		err      error
		wantPost bool
	}{
		{"written", nil, false},
		{"already deferred", pgx.ErrNoRows, false},
		{"connect failure", connect, true},
		{"closed pool", errors.New("closed pool"), true},
		{"safe to retry", safeToRetryErr{}, true},
		{"check violation", pgCode("23514"), true},
		{"undefined column", pgCode("42703"), true},
		{"invalid text representation", pgCode("22P02"), true},
		{"serialization failure", pgCode("40001"), true},
		{"deadlock", pgCode("40P01"), true},
		{"statement completion unknown", pgCode("40003"), false},
		{"other transaction rollback", pgCode("40000"), false},
		{"connection exception", pgCode("08006"), false},
		{"insufficient resources", pgCode("53300"), false},
		{"operator intervention", pgCode("57014"), false},
		{"system error", pgCode("58000"), false},
		{"internal error", pgCode("XX000"), false},
		{"connection lost after send", io.ErrUnexpectedEOF, false},
		{"context ended", context.DeadlineExceeded, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := newQuietRun(t, parityCard, quietContext(false), quietInside)
			q.fq.deferErr = tc.err
			milestoneStage(q)
			q.fire("running")
			if tc.wantPost {
				q.wantThreadPosts(1, "a deferral proven to have changed nothing posts the milestone line")
			} else {
				q.wantThreadPosts(0, "a held deferral posts nothing")
			}
			if q.fq.deferCalls != 1 {
				t.Fatalf("deferral statements = %d, want 1", q.fq.deferCalls)
			}
			// Held or posted, the milestone count advances: no later event replays the line.
			if got := q.row().MilestonesNotifiedCompleted; !got.Valid || got.Int32 != 1 {
				t.Fatalf("the milestone count must advance either way: %+v", got)
			}
		})
	}
}

// --- what a quiet window defers

func TestQuietDefersAnInformationalPostInsideTheWindowAndPostsOutside(t *testing.T) {
	t.Run("a completion at 23:10", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		parityMR(q.parityRun)
		q.fire("completed")
		q.wantThreadPosts(0, "completion inside the window")
		q.wantRow(q.key("terminal"), "outcome", "completed")
		if len(q.fq.live) != 1 {
			t.Fatalf("rows = %v, want exactly one", liveKeys(q.fq))
		}
	})
	t.Run("the same completion at 14:00 posts and writes no row", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietMidday)
		parityMR(q.parityRun)
		q.fire("completed")
		q.wantThreadPosts(1, "completion outside the window")
		q.wantNoRows()
	})
	t.Run("the window ending at 08:00 sharp posts", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietWindowEnd)
		parityMR(q.parityRun)
		q.fire("completed")
		q.wantThreadPosts(1, "completion at the window's end")
		q.wantNoRows()
	})
	t.Run("an owner with no quiet hours posts at any hour", func(t *testing.T) {
		row := quietContext(false)
		row.QuietStart, row.QuietEnd = pgtype.Time{}, pgtype.Time{}
		q := newQuietRun(t, parityCard, row, quietInside)
		parityMR(q.parityRun)
		q.fire("completed")
		q.wantThreadPosts(1, "completion without quiet hours")
		q.wantNoRows()
	})
	t.Run("a failed context read reads as no window", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		q.fq.ctxErr = errors.New("database unavailable")
		parityMR(q.parityRun)
		q.fire("completed")
		q.wantThreadPosts(1, "completion when the owner's context cannot be read")
		q.wantNoRows()
	})
}

// Every class site defers under its own key, with the class the preferences know it by.
func TestQuietEachSiteDefersUnderItsKey(t *testing.T) {
	cases := []struct {
		name  string
		stage func(q *quietRun)
		key   string // prefix; ":<run>" is appended, ":<flag>" for health
		class string
		kind  string
	}{
		{"completion", func(q *quietRun) { parityMR(q.parityRun); q.fire("completed") }, "terminal", "outcome", "completed"},
		{"failure", func(q *quietRun) {
			q.rc.FailureReason = txt("tests failed")
			q.fire("failed")
		}, "terminal", "outcome", "failed"},
		{"cancellation", func(q *quietRun) { q.fire("cancelled") }, "terminal", "outcome", "cancelled"},
		{"scope-capped completion is attention", func(q *quietRun) {
			parityMR(q.parityRun)
			q.rc.StopKind = txt("scope_capped")
			q.fire("completed")
		}, "terminal", "attention", "completed"},
		{"milestone", func(q *quietRun) { milestoneStage(q); q.fire("running") }, "progress", "progress", "milestone"},
		{"timed usage-limit park", func(q *quietRun) {
			parkEdit("five_hour", 3*time.Hour, 1)(q.parityRun)
			q.fire("limit_wait")
		}, "progress", "progress", "limit_wait"},
		{"provider hold", func(q *quietRun) {
			holdEdit("provider_unavailable", nil)(q.parityRun)
			q.fire("paused")
		}, "attention", "attention", "paused"},
		{"publication hold", func(q *quietRun) {
			parityMR(q.parityRun)
			pubParkEdit(0, "publication_forge_auth_rejected")(q.parityRun)
			q.fire("recovery_wait")
		}, "attention", "attention", parkKindForgePublicationHold},
		{"timed publication park", func(q *quietRun) {
			pubParkEdit(2*time.Hour, "")(q.parityRun)
			q.fire("recovery_wait")
		}, "progress", "progress", parkKindForgePublication},
		{"resume", func(q *quietRun) {
			q.ls.row.LimitPausedAt = ts(quietInside.Add(-time.Hour))
			q.ls.row.ParkKind = txt("limit_wait")
			resumeEdit(q.parityRun)
			q.fire("running")
		}, "progress", "progress", "resumed"},
		{"resume naming a credential switch", func(q *quietRun) {
			q.ls.row.LimitPausedAt = ts(quietInside.Add(-time.Hour))
			q.ls.row.ParkKind = txt("limit_wait")
			resumeEdit(q.parityRun)
			q.ls.credSwitch = []byte(`{"label":"spare-token"}`)
			q.fire("running")
		}, "switch", "attention", "resumed"},
		{"health nudge", func(q *quietRun) { q.nudge("stalled") }, "health", "health", "stalled"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := newQuietRun(t, parityCard, quietContext(false), quietInside)
			tc.stage(q)
			q.wantThreadPosts(0, tc.name)
			key := q.key(tc.key)
			if tc.key == "health" {
				key += ":stalled"
			}
			q.wantRow(key, tc.class, tc.kind)
			if len(q.fq.live) != 1 {
				t.Fatalf("rows = %v, want exactly %s", liveKeys(q.fq), key)
			}
		})
	}
}

// The first-root branch (no anchor and no live card): the run's first event is a publication park,
// so the root is posted fresh and the park's own thread line goes under it. That line passes the same
// quiet gate as every other thread line: inside the window the root still posts, the line is
// deferred, and the marker is stamped as if it had posted.
func TestQuietFirstRootPublicationLineIsDeferred(t *testing.T) {
	for _, tc := range []struct {
		name  string
		park  func(r *parityRun)
		key   string
		class string
		kind  string
	}{
		{"owner hold", pubParkEdit(0, "publication_forge_auth_rejected"), "attention", "attention", parkKindForgePublicationHold},
		{"timed wait", pubParkEdit(2*time.Hour, ""), "progress", "progress", parkKindForgePublication},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := newQuietRun(t, parityLegacy, quietContext(false), quietInside)
			q.ls.row = nil // no anchor yet: this park is the run's first event
			parityMR(q.parityRun)
			tc.park(q.parityRun)
			q.fire("recovery_wait")
			if roots := len(q.fp.posts) - q.threadPosts(); roots != 1 {
				t.Fatalf("root posts = %d, want the fresh root: %v", roots, postSteps(q.fp.posts))
			}
			q.wantThreadPosts(0, "first-root publication line inside the window")
			q.wantRow(q.key(tc.key), tc.class, tc.kind)
			if len(q.fq.live) != 1 {
				t.Fatalf("rows = %v, want exactly one", liveKeys(q.fq))
			}
			if q.row() == nil || q.row().ParkKind.String != tc.kind || !q.row().LimitPausedAt.Valid {
				t.Fatalf("the publication marker must be stamped though the line was deferred: %+v", q.row())
			}
		})
	}
}

// Within one run the informational keys coalesce: the latest write wins, and a different key is a
// different row.
func TestQuietProgressKeysCoalescePerRun(t *testing.T) {
	q := newQuietRun(t, parityCard, quietContext(false), quietInside)
	milestoneStage(q)
	q.fire("running") // milestone line
	parkEdit("five_hour", 3*time.Hour, 1)(q.parityRun)
	q.fire("limit_wait")
	q.wantRow(q.key("progress"), "progress", "limit_wait")
	if len(q.fq.live) != 1 || q.fq.writes != 2 {
		t.Fatalf("rows %v after %d writes, want one progress row written twice", liveKeys(q.fq), q.fq.writes)
	}
	q.nudge("stalled")
	q.nudge("approval_idle")
	if len(q.fq.live) != 3 {
		t.Fatalf("rows = %v, want the progress row and one row per health flag", liveKeys(q.fq))
	}
}

// An account notice is never deferred, nor is the root or the live card; a decision is not an
// informational class.
func TestQuietNeverDefersTheAccountClass(t *testing.T) {
	q := newQuietRun(t, parityCard, quietContext(true), quietInside)
	if got, _ := (notifyView{quiet: viewOfContext(quietContext(true)).quiet}).defers(classAccount, quietInside); got {
		t.Fatal("the account class must never defer")
	}
	q.fq.settled = map[uuid.UUID]bool{}
	id := uuid.New()
	q.n.handleNotify(context.Background(), notifyEvent{userID: parityUser, title: "Weekly limit", kind: "weekly_limit_warning", notificationID: id, deliveryID: id})
	if len(q.fp.blocks) != 1 {
		t.Fatalf("an account notification must post inside the window: %d posts", len(q.fp.blocks))
	}
	if q.fq.deferCalls != 0 || len(q.fq.durable) != 0 || len(q.fq.live) != 0 {
		t.Fatalf("an account notification was deferred: %d calls, %d durable", q.fq.deferCalls, len(q.fq.durable))
	}
	if q.fq.ctxReads != 0 {
		t.Fatalf("an account notification reads no preferences, read %d times", q.fq.ctxReads)
	}
	if len(q.ls.marked) != 1 {
		t.Fatalf("the durable account notification must be settled as delivered: %v", q.ls.marked)
	}
}

// A row exists only where PostBlocks would have run: an owner whose DM is not the anchor's, one with
// no deliverable link and one whose delivery cannot be proven get none.
func TestQuietWritesNoRowWhereThePostWouldNotHaveRun(t *testing.T) {
	t.Run("a relinked owner (the verified DM is not the anchor's)", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		q.ls.slackID = "U2"
		parityMR(q.parityRun)
		q.fire("completed")
		q.wantThreadPosts(0, "completion to a relinked owner")
		q.wantNoRows()
	})
	t.Run("an owner with no Slack link", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		q.ls.slackID = ""
		parityMR(q.parityRun)
		q.fire("completed")
		q.wantNoRows()
	})
	t.Run("a delivery that cannot be proven", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		q.ls.deliveryErr = errors.New("database unavailable")
		parityMR(q.parityRun)
		q.fire("completed")
		q.wantNoRows()
	})
	t.Run("a held-back nudge for a relinked owner is kept for the relink, not deferred", func(t *testing.T) {
		e := newWriterCardEnv(t, "running")
		e.steady("running")
		fq := &fakeQuiet{fakePrefs: &fakePrefs{live: e.cl.liveStore, row: pingPrefsRow()}, ctxRow: quietContext(false)}
		fq.ctxRow.FencedTz = "" // UTC: the fixture clock reads 14:32
		fq.ctxRow.QuietStart, fq.ctxRow.QuietEnd = clockTime(14, 0), clockTime(16, 0)
		WithNotifyPrefs(fq)(e.n)
		e.rc().Health = "stalled"
		e.cl.slackID = "U2"
		e.n.handleHealth(context.Background(), healthEvent{runID: e.id, health: "stalled", reason: "quiet", nudge: true})
		if fq.deferCalls != 0 {
			t.Fatalf("a nudge nothing could be sent for was deferred")
		}
		if !e.n.holdsNudge(e.id) {
			t.Fatal("the nudge must be kept for the relink")
		}
		e.settle() // the replacement root's reconcile replays the nudge, inside the window
		if got := e.threadPostsUnder(e.row().RootTs); got != 0 {
			t.Fatalf("the replayed nudge posted %d lines inside the window", got)
		}
		if fq.deferCalls != 1 || fq.writes != 1 {
			t.Fatalf("the replayed nudge must be deferred once: %d calls, %d writes", fq.deferCalls, fq.writes)
		}
		if e.n.holdsNudge(e.id) {
			t.Fatal("a deferred nudge must not be kept for another replay")
		}
	})
}

// A deferred nudge is not kept for a relink either: the deferral is its delivery.
func TestQuietDeferredNudgeIsNotKeptForARelink(t *testing.T) {
	q := newQuietRun(t, parityCard, quietContext(false), quietInside)
	q.nudge("stalled")
	q.wantThreadPosts(0, "nudge inside the window")
	if q.n.holdsNudge(q.id) {
		t.Fatal("a deferred nudge is kept for a relink")
	}
	q.wantRow(q.key("health")+":stalled", "health", "stalled")
}

// --- markers advance while deferred

func TestQuietMarkersAdvanceWhileDeferred(t *testing.T) {
	t.Run("the milestone count advances after the deferral and a redelivery writes nothing more", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		var countAtDefer pgtype.Int4
		q.fq.onDefer = func(store.DeferSlackItemParams) { countAtDefer = q.row().MilestonesNotifiedCompleted }
		milestoneStage(q)
		q.fire("running")
		if countAtDefer.Valid {
			t.Fatalf("the count was advanced before the deferral committed: %+v", countAtDefer)
		}
		if got := q.row().MilestonesNotifiedCompleted; !got.Valid || got.Int32 != 1 {
			t.Fatalf("the milestone count must advance: %+v", got)
		}
		q.fire("running")
		if q.fq.deferCalls != 1 {
			t.Fatalf("a redelivered report deferred again: %d statements", q.fq.deferCalls)
		}
		q.now = quietAfter
		q.fire("running")
		q.wantThreadPosts(0, "the window ending replays nothing")
	})

	t.Run("a deferred timed park stamps park_suppressed_at after handleLimitResume and is not replayed", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		parkEdit("five_hour", 3*time.Hour, 1)(q.parityRun)
		q.fire("limit_wait")
		q.wantThreadPosts(0, "timed park inside the window")
		q.wantRow(q.key("progress"), "progress", "limit_wait")
		if !sameInstant(q.row().LimitPausedAt, q.rc.StatusSince.Time) || q.row().ParkKind.String != "limit_wait" {
			t.Fatalf("the park marker must still be recorded: %+v", q.row())
		}
		if !sameInstant(q.row().ParkSuppressedAt, q.rc.StatusSince.Time) {
			t.Fatalf("the deferred park must be marked as held back for this episode: %+v", q.row().ParkSuppressedAt)
		}
		if len(q.fq.parkSet) != 1 || len(q.ls.limitPauseSet) != 0 {
			t.Fatalf("the deferred park is stamped by the held-back statement: suppressed=%d plain=%d", len(q.fq.parkSet), len(q.ls.limitPauseSet))
		}
		// A redelivery inside the window, after it, and with a fresh notifier (a restart) post and
		// defer nothing: the marker committed.
		q.fire("limit_wait")
		q.now = quietAfter
		q.fire("limit_wait")
		fresh := newQuietRun(t, parityCard, quietContext(false), quietAfter)
		fresh.ls.row = q.ls.row
		fresh.rc.RateLimitType, fresh.rc.RetryNotBefore, fresh.rc.LimitWaitCount, fresh.rc.StatusSince =
			q.rc.RateLimitType, q.rc.RetryNotBefore, q.rc.LimitWaitCount, q.rc.StatusSince
		fresh.fire("limit_wait")
		q.wantThreadPosts(0, "a redelivered timed park")
		fresh.wantThreadPosts(0, "a timed park redelivered after a restart")
		if q.fq.deferCalls != 1 || fresh.fq.deferCalls != 0 {
			t.Fatalf("deferral statements: %d then %d, want 1 then 0", q.fq.deferCalls, fresh.fq.deferCalls)
		}
	})

	t.Run("a deferred resume still clears the park marker", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		parkEdit("five_hour", 3*time.Hour, 1)(q.parityRun)
		q.fire("limit_wait")
		resumeEdit(q.parityRun)
		q.fire("running")
		q.wantThreadPosts(0, "park and resume inside the window")
		if q.row().LimitPausedAt.Valid || len(q.ls.limitPauseClr) != 1 {
			t.Fatalf("the park marker must be consumed: %+v clears=%d", q.row().LimitPausedAt, len(q.ls.limitPauseClr))
		}
		q.wantRow(q.key("progress"), "progress", "resumed")
	})

	t.Run("a deferred timed publication park still stamps its marker", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		pubParkEdit(2*time.Hour, "")(q.parityRun)
		q.fire("recovery_wait")
		q.wantThreadPosts(0, "timed publication park inside the window")
		if q.row().ParkKind.String != parkKindForgePublication || !q.row().LimitPausedAt.Valid {
			t.Fatalf("the publication marker must be stamped: %+v", q.row())
		}
		if q.row().ParkSuppressedAt.Valid || len(q.fq.parkSet) != 0 {
			t.Fatalf("only a limit_wait park carries the held-back marker: %+v", q.row().ParkSuppressedAt)
		}
		q.now = quietAfter
		q.fire("recovery_wait")
		q.wantThreadPosts(0, "redelivered publication park after the window")
	})

	t.Run("Card only wins over a quiet window: nothing is deferred", func(t *testing.T) {
		row := quietContext(false)
		row.Progress = "card_only"
		q := newQuietRun(t, parityCard, row, quietInside)
		milestoneStage(q)
		q.fire("running")
		q.wantNoRows()
		if got := q.row().MilestonesNotifiedCompleted; !got.Valid || got.Int32 != 1 {
			t.Fatalf("the count still advances: %+v", got)
		}
	})
}

// A deferred timed park over a pause marker that is already on the anchor (an earlier episode whose
// resume line was never consumed). The new park is not a resume, so handleLimitResume leaves the
// marker alone; the held-back stamp that follows replaces it with this episode and records it as held
// back, so the line is neither announced after the window nor re-announced by a restarted notifier.
func TestQuietDeferredTimedParkOverAnExistingPauseMarker(t *testing.T) {
	for _, prior := range []string{"limit_wait", "paused"} {
		t.Run("an earlier "+prior+" marker", func(t *testing.T) {
			q := newQuietRun(t, parityCard, quietContext(false), quietInside)
			earlier := parityT0.Add(-3 * time.Hour)
			q.ls.row.LimitPausedAt, q.ls.row.ParkKind = ts(earlier), txt(prior)
			parkEdit("five_hour", 3*time.Hour, 1)(q.parityRun)
			q.fire("limit_wait")
			q.wantThreadPosts(0, "timed park inside the window")
			q.wantRow(q.key("progress"), "progress", "limit_wait")
			if len(q.ls.limitPauseClr) != 0 {
				t.Fatalf("a park is not a resume, yet the earlier marker was cleared: %d clears", len(q.ls.limitPauseClr))
			}
			if !sameInstant(q.row().LimitPausedAt, q.rc.StatusSince.Time) || q.row().ParkKind.String != "limit_wait" {
				t.Fatalf("the marker must be replaced by this episode: %+v", q.row())
			}
			if !sameInstant(q.row().ParkSuppressedAt, q.rc.StatusSince.Time) {
				t.Fatalf("the deferred park must be marked as held back for this episode: %+v", q.row().ParkSuppressedAt)
			}
			if len(q.fq.parkSet) != 1 || len(q.ls.limitPauseSet) != 0 {
				t.Fatalf("the deferred park is stamped by the held-back statement: suppressed=%d plain=%d", len(q.fq.parkSet), len(q.ls.limitPauseSet))
			}
			// Redelivered after the window, and by a restarted notifier: nothing is announced late.
			q.now = quietAfter
			q.fire("limit_wait")
			fresh := newQuietRun(t, parityCard, quietContext(false), quietAfter)
			fresh.ls.row = q.ls.row
			fresh.rc.RateLimitType, fresh.rc.RetryNotBefore, fresh.rc.LimitWaitCount, fresh.rc.StatusSince =
				q.rc.RateLimitType, q.rc.RetryNotBefore, q.rc.LimitWaitCount, q.rc.StatusSince
			fresh.fire("limit_wait")
			q.wantThreadPosts(0, "a redelivered timed park after the window")
			fresh.wantThreadPosts(0, "a timed park redelivered after a restart")
			if q.fq.deferCalls != 1 || fresh.fq.deferCalls != 0 {
				t.Fatalf("deferral statements: %d then %d, want 1 then 0", q.fq.deferCalls, fresh.fq.deferCalls)
			}
		})
	}
}

// milestoneWriteFails fails the next SetSlackRunMilestoneNotified calls with an error that is not "no
// row": the process dies between the deferral and the marker that records it.
type milestoneWriteFails struct {
	NotifierStore
	left int
}

func (m *milestoneWriteFails) SetSlackRunMilestoneNotified(ctx context.Context, a store.SetSlackRunMilestoneNotifiedParams) (store.SlackRunMessage, error) {
	if m.left > 0 {
		m.left--
		return store.SlackRunMessage{}, errors.New("connection reset before commit")
	}
	return m.NotifierStore.SetSlackRunMilestoneNotified(ctx, a)
}

// An interruption between a deferral and the marker that follows it leaves the deferral standing and
// the marker behind, so the event's next delivery after the window posts its line once, then the marker
// advances. At worst the owner sees that one line in the thread and again in the summary; nothing is
// lost.
func TestQuietInterruptionBetweenDeferralAndMarkerRepostsAtMostOnce(t *testing.T) {
	t.Run("the milestone count write fails", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		q.n.store = &milestoneWriteFails{NotifierStore: q.n.store, left: 1}
		milestoneStage(q)
		q.fire("running")
		q.wantThreadPosts(0, "milestone inside the window")
		q.wantRow(q.key("progress"), "progress", "milestone")
		if got := q.row().MilestonesNotifiedCompleted; got.Valid {
			t.Fatalf("the interrupted marker must not have advanced: %+v", got)
		}
		q.now = quietAfter
		q.fire("running")
		q.wantThreadPosts(1, "the redelivered milestone after the window")
		if got := q.row().MilestonesNotifiedCompleted; !got.Valid || got.Int32 != 1 {
			t.Fatalf("the count must advance on the post: %+v", got)
		}
		q.fire("running")
		q.wantThreadPosts(1, "a further redelivery")
		q.wantRow(q.key("progress"), "progress", "milestone") // the deferral is still there for the summary
	})

	t.Run("the held-back timed park stamp fails before it commits", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		q.fq.parkErr = errors.New("connection reset before commit")
		parkEdit("five_hour", 3*time.Hour, 1)(q.parityRun)
		q.fire("limit_wait")
		q.wantThreadPosts(0, "timed park inside the window")
		q.wantRow(q.key("progress"), "progress", "limit_wait")
		if q.row().LimitPausedAt.Valid || q.row().ParkSuppressedAt.Valid {
			t.Fatalf("nothing was applied: %+v", q.row())
		}
		q.now = quietAfter
		q.fq.parkErr = nil
		q.fire("limit_wait")
		q.wantThreadPosts(1, "the redelivered park after the window")
		if !sameInstant(q.row().LimitPausedAt, q.rc.StatusSince.Time) || len(q.ls.limitPauseSet) != 1 {
			t.Fatalf("the posted park is stamped by the plain statement: %+v sets=%d", q.row(), len(q.ls.limitPauseSet))
		}
		q.wantRow(q.key("progress"), "progress", "limit_wait") // the deferral is still there for the summary
	})
}

// --- notifications

func TestQuietNotifications(t *testing.T) {
	if notifysvc.SlackSuppressedReasonQuiet != "preference_quiet" {
		t.Fatalf("the suppressed reason of a quiet deferral is %q, want preference_quiet", notifysvc.SlackSuppressedReasonQuiet)
	}
	run := uuid.New()
	ev := func(durable bool) notifyEvent {
		id := uuid.New()
		e := notifyEvent{userID: parityUser, title: "Scheduled run failed", kind: "schedule_error", notificationID: id, runID: run}
		if durable {
			e.deliveryID = id
		}
		return e
	}
	t.Run("Ping me inside a window defers a non-durable notification from the render alone", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		e := ev(false)
		q.n.handleNotify(context.Background(), e)
		if len(q.fp.blocks) != 0 {
			t.Fatalf("posted inside the window: %d", len(q.fp.blocks))
		}
		row, ok := q.fq.live[liveKey(parityUser, "notif:"+e.notificationID.String())]
		if !ok || row.Class != "automation" || row.Kind != "schedule_error" || row.Route != "quiet" {
			t.Fatalf("row = %+v (%v), want automation schedule_error quiet", row, ok)
		}
		if !row.RunID.Valid || uuid.UUID(row.RunID.Bytes) != run || !row.WindowEnd.Time.Equal(quietWindowEnd) {
			t.Fatalf("run %+v window %+v, want the render's run and 08:00 local", row.RunID, row.WindowEnd)
		}
		if len(q.ls.marked) != 0 {
			t.Fatalf("a non-durable notification settles nothing: %v", q.ls.marked)
		}
	})
	t.Run("a durable notification is settled and deferred by one statement, with reason preference_quiet", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		e := ev(true)
		q.n.handleNotify(context.Background(), e)
		if len(q.fp.blocks) != 0 || q.fq.deferCalls != 0 {
			t.Fatalf("posted %d, plain deferrals %d", len(q.fp.blocks), q.fq.deferCalls)
		}
		if len(q.fq.durable) != 1 {
			t.Fatalf("durable statements = %d, want 1", len(q.fq.durable))
		}
		d := q.fq.durable[0]
		if d.Reason != "preference_quiet" || d.NotificationID != e.deliveryID ||
			d.ItemKey != "notif:"+e.deliveryID.String() || d.Class != "automation" || d.Kind != "schedule_error" || d.Route != "quiet" || d.UserID != parityUser {
			t.Fatalf("durable params = %+v", d)
		}
		if !d.RunID.Valid || uuid.UUID(d.RunID.Bytes) != run || !d.WindowEnd.Time.Equal(quietWindowEnd) {
			t.Fatalf("durable run %+v window %+v", d.RunID, d.WindowEnd)
		}
		// The statement settled the row itself: no second stamp, and the retention prune still runs.
		if len(q.ls.marked) != 0 || len(q.ls.pruned) != 1 {
			t.Fatalf("stamps %v prunes %d, want no stamp and one prune", q.ls.marked, len(q.ls.pruned))
		}
	})
	t.Run("an already-settled durable notification holds: no post, no prune", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		e := ev(true)
		q.fq.settled = map[uuid.UUID]bool{e.deliveryID: true}
		q.n.handleNotify(context.Background(), e)
		if len(q.fp.blocks) != 0 {
			t.Fatal("an already-settled notification was posted")
		}
		if len(q.fq.durable) != 1 || len(q.fq.live) != 0 || len(q.ls.pruned) != 0 {
			t.Fatalf("durable %d rows %d prunes %d", len(q.fq.durable), len(q.fq.live), len(q.ls.pruned))
		}
	})
	// The redeliverer prunes before it publishes a notification's last attempt, so the row can be gone
	// when the drain reaches it. Nothing else would post or settle it: it is deferred like any other.
	t.Run("a durable notification whose row is already gone is deferred, not held", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		e := ev(true)
		q.fq.gone = map[uuid.UUID]bool{e.deliveryID: true}
		q.n.handleNotify(context.Background(), e)
		if len(q.fp.blocks) != 0 {
			t.Fatal("posted inside the window")
		}
		row, ok := q.fq.live[liveKey(parityUser, "notif:"+e.deliveryID.String())]
		if !ok || row.Class != "automation" || row.Kind != "schedule_error" || row.Route != "quiet" {
			t.Fatalf("the notification was neither posted nor deferred: %v rows %v", ok, liveKeys(q.fq))
		}
		if len(q.fq.durable) != 1 || q.fq.settled[e.deliveryID] || len(q.ls.marked) != 0 {
			t.Fatalf("durable %d settled %v marked %v: a row that is gone has nothing to settle", len(q.fq.durable), q.fq.settled, q.ls.marked)
		}
		if len(q.ls.pruned) != 1 {
			t.Fatalf("prunes = %d, want the one retention prune after a written deferral", len(q.ls.pruned))
		}
	})
	t.Run("a repeated non-durable notification writes one row", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		e := ev(false)
		q.n.handleNotify(context.Background(), e)
		q.n.handleNotify(context.Background(), e)
		if len(q.fq.live) != 1 || len(q.fp.blocks) != 0 {
			t.Fatalf("rows %v posts %d", liveKeys(q.fq), len(q.fp.blocks))
		}
	})
	t.Run("Off still settles as suppressed, before any deferral", func(t *testing.T) {
		row := quietContext(false)
		row.Automation = "off"
		q := newQuietRun(t, parityCard, row, quietInside)
		e := ev(true)
		q.n.handleNotify(context.Background(), e)
		if len(q.fq.durable) != 0 || q.fq.deferCalls != 0 || len(q.fp.blocks) != 0 {
			t.Fatalf("Off deferred or posted: %d %d %d", len(q.fq.durable), q.fq.deferCalls, len(q.fp.blocks))
		}
		if len(q.fq.suppressed) != 1 || q.fq.suppressed[0].Reason != notifysvc.SlackSuppressedReasonPreference {
			t.Fatalf("suppressed = %+v", q.fq.suppressed)
		}
	})
	t.Run("outside the window it posts and settles as delivered", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietMidday)
		e := ev(true)
		q.n.handleNotify(context.Background(), e)
		if len(q.fp.blocks) != 1 || len(q.ls.marked) != 1 || q.fq.deferCalls != 0 || len(q.fq.durable) != 0 {
			t.Fatalf("posts %d marked %v deferrals %d/%d", len(q.fp.blocks), q.ls.marked, q.fq.deferCalls, len(q.fq.durable))
		}
	})
	t.Run("a notification with no id cannot be keyed and posts as today", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		q.n.handleNotify(context.Background(), notifyEvent{userID: parityUser, title: "t", kind: "schedule_error"})
		if len(q.fp.blocks) != 1 || q.fq.deferCalls != 0 {
			t.Fatalf("posts %d deferrals %d", len(q.fp.blocks), q.fq.deferCalls)
		}
	})
	t.Run("a stale credential fence still drops it before any deferral", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		e := ev(false)
		e.credential = &notifysvc.CredentialFence{SecretID: uuid.New(), Kind: store.KindAnthropicToken, EnablementRev: 1}
		q.ls.secretErr = errors.New("database unavailable")
		q.n.handleNotify(context.Background(), e)
		if q.fq.deferCalls != 0 || len(q.fp.blocks) != 0 {
			t.Fatalf("a fenced-out notification reached the deferral: %d %d", q.fq.deferCalls, len(q.fp.blocks))
		}
	})
	t.Run("the outcome table applies", func(t *testing.T) {
		for _, tc := range []struct {
			err      error
			wantPost bool
		}{
			{pgCode("23505"), true}, {pgCode("40003"), false}, {io.ErrUnexpectedEOF, false}, {pgx.ErrNoRows, false},
		} {
			for _, durable := range []bool{false, true} {
				q := newQuietRun(t, parityCard, quietContext(false), quietInside)
				q.fq.deferErr, q.fq.durableErr = tc.err, tc.err
				q.n.handleNotify(context.Background(), ev(durable))
				want := 0
				if tc.wantPost {
					want = 1
				}
				if got := len(q.fp.blocks); got != want {
					t.Errorf("error %v durable=%v: %d DMs, want exactly %d", tc.err, durable, got, want)
				}
			}
		}
	})
}

// The production preference read is GetSlackNotifyContext (a QuietStore). An owner who unlinks while it
// runs is caught by the destination check that follows it: nothing posts or defers, and the durable
// row is settled once as delivered, as for any owner with no link.
func TestQuietNotificationUnlinkedDuringTheContextRead(t *testing.T) {
	q := newQuietRun(t, parityCard, quietContext(false), quietMidday) // outside the window, so it would post
	q.fq.onCtxRead = func() { q.ls.slackID = "" }
	id := uuid.New()

	q.n.handleNotify(context.Background(), notifyEvent{userID: parityUser, title: "CI auto-fix stopped", kind: "ci_autofix_halted", notificationID: id, deliveryID: id})

	if len(q.fp.blocks) != 0 {
		t.Fatalf("an owner who unlinked during the read was posted to: %+v", q.fp.blocks)
	}
	if len(q.ls.marked) != 1 || q.ls.marked[0] != id || len(q.ls.pruned) != 1 {
		t.Fatalf("marked %v pruned %d, want the durable row settled once and one prune", q.ls.marked, len(q.ls.pruned))
	}
	if q.fq.ctxReads != 1 {
		t.Fatalf("context reads = %d, want 1", q.fq.ctxReads)
	}
	if q.fq.deferCalls != 0 || len(q.fq.durable) != 0 || len(q.fq.live) != 0 || len(q.fq.suppressed) != 0 {
		t.Fatalf("deferrals %d/%d rows %v suppressed %v, want nothing deferred or suppressed", q.fq.deferCalls, len(q.fq.durable), liveKeys(q.fq), q.fq.suppressed)
	}
}

// --- decisions

func TestQuietDecisionsWaitOnlyWithTheOptIn(t *testing.T) {
	t.Run("a gate inside the window with the opt-in is deferred", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(true), quietInside)
		gateStage(q)
		q.fire("awaiting_approval")
		q.wantThreadPosts(0, "plan and gate inside the window")
		q.wantRow(fmt.Sprintf("gate:%s:3", q.id), "decision", "gate")
		if q.row().GateTs.Valid || len(q.ls.gateSetGen) != 0 {
			t.Fatalf("a deferred gate must not stamp the anchor: %+v", q.row().GateTs)
		}
		if len(q.fq.anchored) != 0 {
			t.Fatalf("nothing was posted, so nothing is marked anchored: %+v", q.fq.anchored)
		}
	})
	t.Run("a question inside the window with the opt-in is deferred", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(true), quietInside)
		questionStage("q-1")(q)
		q.fire("awaiting_input")
		q.wantThreadPosts(0, "question card inside the window")
		q.wantRow(q.key("question")+":q-1", "decision", "question")
		if q.row().QuestionID.Valid || len(q.ls.questionSet) != 0 || len(q.fq.anchored) != 0 {
			t.Fatalf("a deferred question must not stamp the anchor: %+v", q.row().QuestionID)
		}
	})
	// A run with no allocated gate revision stamps its card with a NULL revision, so no anchor could
	// ever show gate:<run>:0: a row for it would stay pending and be retried forever. It posts as it
	// always has, whatever the window and the opt-in.
	t.Run("a gate with no allocated revision posts inside the window and leaves no row", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(true), quietInside)
		gateStage(q)
		q.rc.GateRevision = 0
		q.fire("awaiting_approval")
		q.wantThreadPosts(2, "plan and gate card of a revision 0 gate inside the window")
		q.wantNoRows()
		if !q.row().GateTs.Valid || q.row().GateRevision.Valid {
			t.Fatalf("the card must be anchored with no revision: %+v", q.row())
		}
	})
	// The first allocated revision is 1, and it is deferred like any other: the bound is on revision 0
	// alone, so a gate at revision 1 inside the window with the opt-in leaves its row and posts nothing.
	t.Run("a gate at revision 1 inside the window with the opt-in is deferred", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(true), quietInside)
		gateStage(q)
		q.rc.GateRevision = 1
		q.fire("awaiting_approval")
		q.wantThreadPosts(0, "plan and gate of a revision 1 gate inside the window")
		q.wantRow(fmt.Sprintf("gate:%s:1", q.id), "decision", "gate")
		if q.row().GateTs.Valid || len(q.ls.gateSetGen) != 0 || len(q.fq.anchored) != 0 {
			t.Fatalf("a deferred gate must not stamp or mark the anchor: %+v", q.row())
		}
	})
	t.Run("without the opt-in the gate and the question post at once", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		gateStage(q)
		q.fire("awaiting_approval")
		q.wantThreadPosts(2, "plan and gate card")
		questionStage("q-1")(q)
		q.fire("awaiting_input")
		q.wantThreadPosts(3, "question card")
		q.wantNoRows()
	})
	t.Run("a gate outside the window posts even with a pending row, and is marked anchored", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(true), quietInside)
		gateStage(q)
		q.fire("awaiting_approval")
		q.wantRow(fmt.Sprintf("gate:%s:3", q.id), "decision", "gate")
		q.now = quietAfter
		q.reconcile()
		q.wantThreadPosts(2, "plan and gate card after the window")
		if !q.row().GateTs.Valid {
			t.Fatalf("the gate must be anchored: %+v", q.row())
		}
		if len(q.fq.anchored) != 1 {
			t.Fatalf("anchored marks = %d, want 1", len(q.fq.anchored))
		}
		a := q.fq.anchored[0]
		if a.UserID != parityUser || a.RunID != q.id || a.ItemKey != fmt.Sprintf("gate:%s:3", q.id) ||
			!a.GateRevision.Valid || a.GateRevision.Int64 != 3 || a.QuestionID.Valid {
			t.Fatalf("anchored params = %+v", a)
		}
		if len(q.fq.live) != 0 {
			t.Fatalf("the pending row must be consumed: %v", liveKeys(q.fq))
		}
	})
	t.Run("a question outside the window posts and is marked anchored", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(true), quietInside)
		questionStage("q-9")(q)
		q.fire("awaiting_input")
		q.now = quietAfter
		q.reconcile()
		q.wantThreadPosts(1, "question card after the window")
		if len(q.fq.anchored) != 1 {
			t.Fatalf("anchored marks = %d, want 1", len(q.fq.anchored))
		}
		a := q.fq.anchored[0]
		if a.ItemKey != q.key("question")+":q-9" || !a.QuestionID.Valid || a.QuestionID.String != "q-9" || a.GateRevision.Valid {
			t.Fatalf("anchored params = %+v", a)
		}
	})
	t.Run("the same card is not deferred twice: every sweep inside the window is a no-write upsert", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(true), quietInside)
		gateStage(q)
		q.fire("awaiting_approval")
		for i := 0; i < 3; i++ {
			q.reconcile()
		}
		q.wantThreadPosts(0, "reconcile inside the window")
		if q.fq.deferCalls != 4 || q.fq.writes != 1 || len(q.fq.live) != 1 {
			t.Fatalf("calls %d writes %d rows %v, want 4 calls, one write, one row", q.fq.deferCalls, q.fq.writes, liveKeys(q.fq))
		}
		if len(q.fq.anchored) != 0 {
			t.Fatalf("anchored marks %+v", q.fq.anchored)
		}
	})
	t.Run("revision 3 is a new key and leaves the revision 2 row for the flush to drop", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(true), quietInside)
		gateStage(q)
		q.rc.GateRevision = 2
		q.fire("awaiting_approval")
		q.rc.GateRevision = 3
		q.ls.planCount = 2
		q.fire("awaiting_approval")
		q.wantThreadPosts(0, "two revisions inside the window")
		if len(q.fq.live) != 2 {
			t.Fatalf("rows = %v, want one per revision", liveKeys(q.fq))
		}
	})
	t.Run("a held decision leaves the previous revision's card open", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(true), quietMidday)
		gateStage(q)
		q.rc.GateRevision = 2
		q.fire("awaiting_approval")
		firstGate := q.row().GateTs
		if !firstGate.Valid {
			t.Fatal("the revision 2 gate should have posted outside the window")
		}
		q.now = quietInside
		q.rc.GateRevision = 3
		q.ls.planCount = 2
		q.rc.PlanMd = txt(parityPlanV2)
		q.fire("awaiting_approval")
		if q.row().GateTs != firstGate || len(q.ls.gateCleared) != 0 {
			t.Fatalf("the earlier card must stay open: %+v", q.row().GateTs)
		}
		q.wantRow(fmt.Sprintf("gate:%s:3", q.id), "decision", "gate")
	})
	t.Run("the outcome table applies to a decision", func(t *testing.T) {
		for _, tc := range []struct {
			err      error
			wantPost bool
		}{
			{pgCode("42P01"), true}, {pgCode("40001"), true}, {pgCode("40003"), false}, {io.ErrUnexpectedEOF, false}, {pgx.ErrNoRows, false},
		} {
			q := newQuietRun(t, parityCard, quietContext(true), quietInside)
			q.fq.deferErr = tc.err
			gateStage(q)
			q.fire("awaiting_approval")
			want := 0 // a hold posts nothing, not even the plan half of the pair
			if tc.wantPost {
				want = 2
			}
			if got := q.threadPosts(); got != want {
				t.Errorf("error %v: %d thread posts, want exactly %d (%v)", tc.err, got, want, postSteps(q.fp.posts))
			}
		}
	})
	t.Run("an owner with no deliverable link gets no decision row", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(true), quietInside)
		gateStage(q)
		q.ls.slackID = ""
		q.fire("awaiting_approval")
		q.rc.Status = "awaiting_approval"
		q.reconcile()
		q.wantNoRows()
	})
}

// Anchored marking happens only after the anchor write returned no error.
func TestQuietDecisionIsMarkedAnchoredOnlyAfterTheAnchorWrite(t *testing.T) {
	t.Run("gate: a refused write marks nothing", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietMidday)
		gateStage(q)
		q.ls.forceMiss = "SetSlackRunGateGenUnclaimed"
		q.fire("awaiting_approval")
		if len(q.fq.anchored) != 0 {
			t.Fatalf("a gate whose anchor write was refused was marked anchored: %+v", q.fq.anchored)
		}
	})
	t.Run("gate: a recorded anchor marks once, with the revision", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietMidday)
		gateStage(q)
		q.fire("awaiting_approval")
		if len(q.fq.anchored) != 1 || q.fq.anchored[0].GateRevision.Int64 != 3 {
			t.Fatalf("anchored = %+v", q.fq.anchored)
		}
	})
	t.Run("gate: a failing mark is logged and never fails the step", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietMidday)
		gateStage(q)
		q.fq.anchoredErr = errors.New("database unavailable")
		q.fire("awaiting_approval")
		if !q.row().GateTs.Valid || q.threadPosts() != 2 {
			t.Fatalf("the gate must stay anchored and posted: %+v %v", q.row().GateTs, postSteps(q.fp.posts))
		}
	})
	t.Run("question: a refused write marks nothing", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietMidday)
		questionStage("q-1")(q)
		q.ls.forceMiss = "SetSlackRunQuestion"
		q.fire("awaiting_input")
		if len(q.fq.anchored) != 0 {
			t.Fatalf("a question whose anchor write was refused was marked anchored: %+v", q.fq.anchored)
		}
	})
	t.Run("question: a failed write is only logged and marks nothing", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietMidday)
		questionStage("q-1")(q)
		q.n.store = &questionWriteFails{NotifierStore: q.n.store}
		q.fire("awaiting_input")
		if len(q.fq.anchored) != 0 {
			t.Fatalf("a question whose anchor write failed was marked anchored: %+v", q.fq.anchored)
		}
		q.wantThreadPosts(1, "the card was posted before the write failed")
	})
	t.Run("question: a recorded anchor marks once", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietMidday)
		questionStage("q-1")(q)
		q.fire("awaiting_input")
		if len(q.fq.anchored) != 1 || q.fq.anchored[0].QuestionID.String != "q-1" {
			t.Fatalf("anchored = %+v", q.fq.anchored)
		}
	})
}

// questionWriteFails fails SetSlackRunQuestion with an error that is not "no row".
type questionWriteFails struct{ NotifierStore }

func (questionWriteFails) SetSlackRunQuestion(context.Context, store.SetSlackRunQuestionParams) (store.SlackRunMessage, error) {
	return store.SlackRunMessage{}, errors.New("connection reset")
}

// --- one read per drained event

func TestQuietOneContextReadPerDrainedEvent(t *testing.T) {
	t.Run("a state event re-driven after an anchor swap", func(t *testing.T) {
		e := newLiveEnv(t, "running")
		fq := &fakeQuiet{fakePrefs: &fakePrefs{live: e.ls, row: pingPrefsRow()}, ctxRow: quietContext(false)}
		WithNotifyPrefs(fq)(e.n)
		e.n.cards.now = func() time.Time { return quietMidday }
		e.state("running")
		e.relink("U2")
		e.state("running")
		if len(e.moved) != 1 {
			t.Fatalf("the anchor must have been replaced: %d swaps", len(e.moved))
		}
		if fq.ctxReads != 2 || len(fq.reads) != 0 {
			t.Fatalf("context reads = %d (prefs reads %d), want 1 per event (2)", fq.ctxReads, len(fq.reads))
		}
	})
	t.Run("a gate reconcile reads once, and one with nothing to post reads nothing", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(true), quietMidday)
		gateStage(q)
		q.rc.Status = "awaiting_approval"
		q.reconcile()
		if q.fq.ctxReads != 1 {
			t.Fatalf("context reads = %d, want 1", q.fq.ctxReads)
		}
		q.reconcile() // the anchor already carries the gate
		if q.fq.ctxReads != 1 {
			t.Fatalf("a reconcile with nothing to post read again: %d", q.fq.ctxReads)
		}
	})
	t.Run("a gate and a question of one event share one read", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(true), quietInside)
		gateStage(q)
		questionStage("q-1")(q)
		q.rc.Status = "awaiting_approval"
		q.ls.rc.Status = "awaiting_approval"
		q.n.handle(context.Background(), stateEvent{runID: q.id, status: "awaiting_approval"})
		if q.fq.ctxReads != 1 {
			t.Fatalf("context reads = %d, want 1", q.fq.ctxReads)
		}
	})
	t.Run("a health nudge reads once, a non-nudge reads nothing", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		q.nudge("stalled")
		if q.fq.ctxReads != 1 {
			t.Fatalf("context reads = %d, want 1", q.fq.ctxReads)
		}
		q2 := newQuietRun(t, parityCard, quietContext(false), quietInside)
		q2.rc.Health = "stalled"
		q2.n.handleHealth(context.Background(), healthEvent{runID: q2.id, health: "stalled", reason: "quiet"})
		if q2.fq.ctxReads != 0 {
			t.Fatalf("a non-nudge health event read %d times", q2.fq.ctxReads)
		}
	})
	t.Run("an automation notification reads once, an account one nothing", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		q.n.handleNotify(context.Background(), notifyEvent{userID: parityUser, title: "t", kind: "schedule_error", notificationID: uuid.New()})
		if q.fq.ctxReads != 1 {
			t.Fatalf("context reads = %d, want 1", q.fq.ctxReads)
		}
		q.n.handleNotify(context.Background(), notifyEvent{userID: parityUser, title: "t", kind: "weekly_limit_warning", notificationID: uuid.New()})
		if q.fq.ctxReads != 1 {
			t.Fatalf("an account notification read: %d", q.fq.ctxReads)
		}
	})
}

// A notifier whose preferences store is not a QuietStore keeps #4849's read and has no window.
func TestQuietIsOffWithoutAQuietStore(t *testing.T) {
	r := newPrefsRun(t, parityCard, pingPrefsRow(), parityRunSpec{})
	r.n.cards.now = func() time.Time { return quietInside }
	parityMR(r.parityRun)
	r.fire("completed")
	r.wantPosts(1, "completion on a store with no quiet window")
	wantReads(t, r.pf, "completion on a store with no quiet window", r.rc.UserID)
}

// The key strings are a contract with the SQL (MarkSlackDecisionAnchored builds the gate and question
// forms from the anchor's state) and with the summary that renders the rows.
func TestQuietKeysAreTheDocumentedStrings(t *testing.T) {
	run := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	id := uuid.MustParse("00000000-0000-4000-8000-000000000002")
	for _, tc := range []struct{ got, want string }{
		{keyGate(run, 7), "gate:00000000-0000-4000-8000-000000000001:7"},
		{keyGate(run, 0), "gate:00000000-0000-4000-8000-000000000001:0"},
		{keyQuestion(run, "q-1"), "question:00000000-0000-4000-8000-000000000001:q-1"},
		{keyNotification(id), "notif:00000000-0000-4000-8000-000000000002"},
		{keyProgress(run), "progress:00000000-0000-4000-8000-000000000001"},
		{keyHealth(run, "stalled"), "health:00000000-0000-4000-8000-000000000001:stalled"},
		{keyTerminal(run), "terminal:00000000-0000-4000-8000-000000000001"},
		{keyAttention(run), "attention:00000000-0000-4000-8000-000000000001"},
		{keySwitch(run), "switch:00000000-0000-4000-8000-000000000001"},
		// The class names are the table's CHECK values.
		{classDecision.String(), "decision"}, {classAttention.String(), "attention"}, {classOutcome.String(), "outcome"},
		{classProgress.String(), "progress"}, {classHealth.String(), "health"}, {classAutomation.String(), "automation"},
	} {
		if tc.got != tc.want {
			t.Errorf("got %q, want %q", tc.got, tc.want)
		}
	}
}

// --- the link hook

// linkTZStore is a store that resolves a confirmed Slack id and keeps a member's zone: all
// OnLinkConfirmed needs to fetch it. It has no card bookkeeping, so the live card stays off.
type linkTZStore struct {
	*tzFakeStore
	user store.User
	err  error
	asks []string
}

func (s *linkTZStore) GetConfirmedUserBySlackID(_ context.Context, id pgtype.Text) (store.User, error) {
	s.asks = append(s.asks, id.String)
	if s.err != nil {
		return store.User{}, s.err
	}
	return s.user, nil
}

func newLinkTZNotifier(t *testing.T, st *linkTZStore, tz string) (*Notifier, *tzLooker) {
	t.Helper()
	p := &tzLooker{Poster: &fakePoster{}, fn: answerTZ(tz)}
	return NewNotifier(st, p, fixedBase, nil), p
}

// A confirmed link fetches the member's zone, whether or not the live card is on (the card is only
// needed to mark their runs), and does so unforced: the link writers cleared the cached zone.
func TestOnLinkConfirmedFetchesTheZoneWithoutTheCard(t *testing.T) {
	user := store.User{ID: uuid.New()}
	t.Run("the live card is off", func(t *testing.T) {
		st := &linkTZStore{tzFakeStore: newTZUser(), user: user}
		n, p := newLinkTZNotifier(t, st, "Europe/Bucharest")
		if n.cardActive() {
			t.Fatal("the fixture must run without the live card")
		}
		n.OnLinkConfirmed("U1")
		if len(st.asks) != 1 || st.asks[0] != "U1" {
			t.Fatalf("resolved %v, want the confirmed id once", st.asks)
		}
		if p.lookups.Load() != 1 || st.tz.String != "Europe/Bucharest" || st.forID.String != "U1" {
			t.Fatalf("lookups %d tz %+v for %+v, want the zone fetched for U1", p.lookups.Load(), st.tz, st.forID)
		}
		// Unforced: a second confirmation inside the day adds no fetch.
		n.OnLinkConfirmed("U1")
		if p.lookups.Load() != 1 {
			t.Fatalf("lookups = %d after a second confirmation, want the daily cadence to hold it at 1", p.lookups.Load())
		}
	})
	t.Run("an empty id, an unknown member and a failed lookup fetch nothing", func(t *testing.T) {
		st := &linkTZStore{tzFakeStore: newTZUser(), user: user}
		n, p := newLinkTZNotifier(t, st, "Europe/Bucharest")
		n.OnLinkConfirmed("")
		st.err = pgx.ErrNoRows
		n.OnLinkConfirmed("U9")
		st.err = errors.New("database unavailable")
		n.OnLinkConfirmed("U9")
		if p.lookups.Load() != 0 {
			t.Fatalf("lookups = %d, want none", p.lookups.Load())
		}
	})
	t.Run("a failed fetch is logged and changes nothing else", func(t *testing.T) {
		st := &linkTZStore{tzFakeStore: newTZUser(), user: user}
		n, p := newLinkTZNotifier(t, st, "")
		p.fn = func(context.Context, string) (string, error) { return "", errors.New("slack is down") }
		n.OnLinkConfirmed("U1")
		if sets, records := st.counts(); sets != 0 || records != 1 {
			t.Fatalf("sets %d records %d, want only the attempt recorded", sets, records)
		}
	})
}

// cardTZStore is the card store of the writer tests that can also fetch a member's zone.
type cardTZStore struct {
	*cardLive
	tz *tzFakeStore
}

func (s *cardTZStore) GetSlackNotifyContext(ctx context.Context, id uuid.UUID) (store.GetSlackNotifyContextRow, error) {
	return s.tz.GetSlackNotifyContext(ctx, id)
}

func (s *cardTZStore) SetUserSlackTZ(ctx context.Context, a store.SetUserSlackTZParams) (int64, error) {
	return s.tz.SetUserSlackTZ(ctx, a)
}

func (s *cardTZStore) RecordSlackTZAttempt(ctx context.Context, a store.RecordSlackTZAttemptParams) (pgtype.Timestamptz, error) {
	return s.tz.RecordSlackTZAttempt(ctx, a)
}

// With the live card on, the confirmed link still marks the member's runs for the writer and also
// fetches the zone.
func TestOnLinkConfirmedMarksTheRunsAndFetchesTheZoneWithTheCard(t *testing.T) {
	rc := baseRun("running")
	fs := &fakeNotifStore{rc: rc, planCount: 1}
	ls := &liveStore{fakeNotifStore: fs, slackID: "U1", user: store.User{ID: rc.UserID}}
	st := &cardTZStore{cardLive: &cardLive{liveStore: ls, userRuns: []uuid.UUID{rc.ID}}, tz: newTZUser()}
	p := &tzLooker{Poster: &fakePoster{}, fn: answerTZ("Europe/Bucharest")}
	n := NewNotifier(st, p, fixedBase, nil)
	n.SetRunCardSource(fakeCardSource{})
	if !n.cardActive() {
		t.Fatal("the fixture must run with the live card")
	}
	n.OnLinkConfirmed("U1")
	n.cards.mu.Lock()
	_, marked := n.cards.dirty[rc.ID]
	n.cards.mu.Unlock()
	if !marked {
		t.Fatal("the member's run was not marked for the card writer")
	}
	if p.lookups.Load() != 1 || st.tz.tz.String != "Europe/Bucharest" {
		t.Fatalf("lookups %d tz %+v, want the zone fetched once", p.lookups.Load(), st.tz.tz)
	}
}

// A reconcile that re-posts a gate into a replacement root and then replays the nudge a relink held
// back is one drained event: the two share the one read of the owner's context.
func TestQuietReconcileSharesOneReadWithItsNudgeReplay(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.publish("awaiting_approval")
	e.settle()
	if e.row() == nil || !e.row().GateTs.Valid {
		t.Fatalf("the gate must be carded first: %+v", e.row())
	}
	oldRoot := e.row().RootTs
	fq := &fakeQuiet{fakePrefs: &fakePrefs{live: e.cl.liveStore, row: pingPrefsRow()}, ctxRow: store.GetSlackNotifyContextRow{
		Outcome: "ping", Progress: "ping", Health: "ping", Automation: "ping",
	}}
	WithNotifyPrefs(fq)(e.n)
	e.rc().Health = healthApprovalIdle
	e.cl.slackID = "U2" // relinked: the nudge is kept for the replacement root
	e.n.handleHealth(context.Background(), healthEvent{runID: e.id, health: healthApprovalIdle, reason: "no response", nudge: true})
	if got := e.threadPostsUnder(oldRoot); got != 2 { // the plan and the gate card posted before the relink
		t.Fatalf("nothing may be posted to the old DM after the relink: %d thread posts", got)
	}
	if !e.n.holdsNudge(e.id) {
		t.Fatal("the nudge must be kept for the relink")
	}
	before := fq.ctxReads
	e.settle()
	if e.row().ChannelID != "D2" || e.row().RootTs == oldRoot {
		t.Fatalf("the root must have been replaced on the new DM: %+v", e.row())
	}
	if got := e.threadPostsUnder(e.row().RootTs); got != 2 { // the plan and the gate card
		t.Fatalf("the replacement thread has %d lines, want the plan and the gate card", got)
	}
	if !e.row().GateTs.Valid || e.threadPostsUnder(e.row().GateTs.String) != 1 { // an approval_idle nudge threads under the gate
		t.Fatalf("the replayed nudge must thread under the re-posted gate %+v", e.row().GateTs)
	}
	if got := fq.ctxReads - before; got != 1 {
		t.Fatalf("the reconcile event read the owner's context %d times, want 1 shared by the gate and the replayed nudge", got)
	}
}

// A changed same-id payload inside a quiet window: the old card is retired (the anchor is cleared)
// and the new card waits as a pending deferral. The first reconcile after the window posts it and
// anchors it with the new payload's digest (issue #4869).
func TestQuietChangedQuestionPayloadWaitsForTheWindow(t *testing.T) {
	q := newQuietRun(t, parityCard, quietContext(true), quietMidday)
	questionStage("q-1")(q)
	q.fire("awaiting_input")
	q.wantThreadPosts(1, "the first card outside the window")
	if !q.row().QuestionDigest.Valid {
		t.Fatalf("setup: the card must record its digest: %+v", q.row())
	}

	q.ls.question = questionJSON(t, "q-1", runquestion.Item{Header: "Storage backend", Question: "Which store should the cache use, redis or memory?"})
	q.now = quietInside
	q.fire("awaiting_input")
	q.wantThreadPosts(1, "the changed card inside the window")
	if q.row().QuestionID.Valid || q.row().QuestionTs.Valid || q.row().QuestionDigest.Valid {
		t.Fatalf("the retired card must leave the anchor cleared: %+v", q.row())
	}
	q.wantRow(q.key("question")+":q-1", "decision", "question")

	q.now = quietAfter
	q.reconcile()
	q.wantThreadPosts(2, "the new card after the window")
	if !q.row().QuestionID.Valid || !q.row().QuestionDigest.Valid || len(q.fq.anchored) != 2 {
		t.Fatalf("the new card must be anchored with a digest: %+v anchored=%+v", q.row(), q.fq.anchored)
	}
	if len(q.fq.live) != 0 {
		t.Fatalf("the pending row must be consumed: %v", liveKeys(q.fq))
	}
}

// The same regression through the scheduled flush: a changed same-id payload inside the window
// retires the old card and defers the new one, and the flush at the window's end (not a reconcile)
// posts exactly one replacement, records the new digest and consumes the pending row.
func TestQuietChangedQuestionPayloadIsPostedByTheScheduledFlush(t *testing.T) {
	e := newSchedEnv(t, schedOpts{row: quietContext(true), now: quietMidday})
	e.question("q-1")
	e.fire("awaiting_input")
	if got := len(e.sp.requests("blocks")); got != 1 || !e.row().QuestionDigest.Valid {
		t.Fatalf("setup: the first card posts outside the window with a digest: %d posts, %+v", got, e.row())
	}

	changedItem := runquestion.Item{Header: "Storage backend", Question: "Which store should the cache use, redis or memory?"}
	e.ls.question = questionJSON(t, "q-1", changedItem)
	e.setNow(quietInside)
	e.fire("awaiting_input")
	if got := len(e.sp.requests("blocks")); got != 1 {
		t.Fatalf("nothing is posted inside the window: %d posts", got)
	}
	if it := e.fs.item(e.key("question") + ":q-1"); it == nil || it.decisionState != "pending" {
		t.Fatalf("the replacement must wait as a pending decision: %+v", it)
	}

	e.afterWindow()
	e.tick()

	if got := len(e.sp.requests("blocks")); got != 2 {
		t.Fatalf("exactly one replacement card must post: %d posts", got)
	}
	want := runquestion.Digest(runquestion.Payload{QuestionID: "q-1", Questions: []runquestion.Item{changedItem}})
	if n := len(e.ls.questionSet); n == 0 || e.ls.questionSet[n-1].QuestionDigest.String != want {
		t.Fatalf("SetSlackRunQuestion must record the new digest %q: %+v", want, e.ls.questionSet)
	}
	if it := e.fs.item(e.key("question") + ":q-1"); it == nil || it.decisionState != "anchored" || !it.consumed {
		t.Fatalf("the pending row must be anchored and consumed: %+v", it)
	}
}
