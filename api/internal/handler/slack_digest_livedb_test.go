package handler

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/notifysvc"
	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4850 M2 (the daily digest) against a REAL Postgres, the REAL scheduler, claim statements and
// notifier: acceptance examples 3 and 4, a durable halt under Digest only that is settled
// preference_digest and consumed by the digest, and the recovery of a digest claim an earlier process
// left in flight, with a row written after that claim. Only Slack and the digest's data source are fake.
// It reuses the fake workspace and process helpers of the quiet-hours flush test
// (slack_quiet_flush_livedb_test.go). The notifier's clock is the wall clock, so each test sets the
// owner's digest time relative to the database clock: the owner's zone is UTC (no Slack zone is
// stored), and digest_set_at is moved before the due instant by SQL where the test needs it.
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

// dgSource is the digest's data source: a fixed answer.
type dgSource struct {
	data  slacksvc.DigestData
	err   error
	calls atomic.Int32
}

func (s *dgSource) Digest(context.Context, uuid.UUID) (slacksvc.DigestData, error) {
	s.calls.Add(1)
	return s.data, s.err
}

// dgScans counts the digest owner scans each process made (one per tick when the owners fit a page).
var dgScans sync.Map // *qfStore -> *atomic.Int32

func dgScanCount(s *qfStore) int32 {
	if c, ok := dgScans.Load(s); ok {
		return c.(*atomic.Int32).Load()
	}
	return 0
}

// ListSlackDigestOwners counts the scan the process made, after the real query ran.
func (s *qfStore) ListSlackDigestOwners(ctx context.Context, arg store.ListSlackDigestOwnersParams) ([]store.ListSlackDigestOwnersRow, error) {
	rows, err := s.Queries.ListSlackDigestOwners(ctx, arg)
	c, _ := dgScans.LoadOrStore(s, new(atomic.Int32))
	c.(*atomic.Int32).Add(1)
	return rows, err
}

// startDigest is qfFx.start with a digest source.
func (fx *qfFx) startDigest(src slacksvc.DigestSource, configure ...func(*qfProc)) *qfProc {
	fx.t.Helper()
	ctx := context.Background()
	pool, err := store.OpenPool(ctx, fx.dsn)
	if err != nil {
		fx.t.Fatalf("open the process's pool: %v", err)
	}
	p := &qfProc{fx: fx, boot: uuid.New(), pool: pool, st: &qfStore{Queries: store.New(pool)}, poster: &qfPoster{world: fx.world}, done: make(chan struct{})}
	for _, c := range configure {
		c(p)
	}
	logger := slog.New(slog.NewTextHandler(&fx.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p.n = slacksvc.NewNotifier(p.st, p.poster, func(context.Context) (string, error) { return qfBaseURL, nil }, logger,
		slacksvc.WithNotifyPrefs(p.st), slacksvc.WithBootID(p.boot), slacksvc.WithDigestSource(src))
	var rctx context.Context
	rctx, p.cancel = context.WithCancel(ctx)
	go func() {
		defer close(p.done)
		p.n.Run(rctx)
	}()
	fx.t.Cleanup(p.stop)
	return p
}

// waitScan waits for the process's n-th digest owner scan: the digest selection of its first tick has
// run (the scan is the selection's first call), so a test that expects no digest can tell "nothing was
// due" from "not selected yet".
func (p *qfProc) waitScan(n int32) {
	p.fx.t.Helper()
	p.fx.waitFor("the digest owner scan", func() bool { return dgScanCount(p.st) >= n })
}

// waitSettled waits until the process's first digest selection has finished AND everything it offered has
// been handled by the drain (slacksvc.Notifier.ScheduledQuiesced). The scan counter alone is not enough:
// it moves when the owner scan returns, before any digest is offered or drained, so a test that expects
// "nothing was sent again" would otherwise assert before a duplicate could be enqueued, claimed or posted.
func (p *qfProc) waitSettled() {
	p.fx.t.Helper()
	p.waitScan(1)
	p.fx.waitFor("the scheduler to finish its first tick and the drain to handle what it offered", p.n.ScheduledQuiesced)
}

func dgTime(t time.Time) pgtype.Time {
	t = t.UTC()
	return pgtype.Time{Microseconds: int64(t.Hour()*60+t.Minute()) * int64(time.Minute/time.Microsecond), Valid: true}
}

// dgSetDigest sets the owner's digest time and automation choice as the API's save does, then moves
// digest_set_at to setAt (the statement stamps now()).
func (fx *qfFx) dgSetDigest(automation string, at time.Time, setAt time.Time) {
	fx.t.Helper()
	ctx := context.Background()
	if _, err := fx.q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{
		UserID: fx.owner, Automation: pgtype.Text{String: automation, Valid: automation != ""}, SetDigest: true, DigestAt: dgTime(at),
	}); err != nil {
		fx.t.Fatalf("set the digest: %v", err)
	}
	cliMustExec(fx.t, fx.pool, `UPDATE slack_notify_prefs SET digest_set_at = $2 WHERE user_id = $1`, fx.owner, setAt)
	fx.t.Cleanup(func() {
		_, _ = fx.pool.Exec(context.Background(), `DELETE FROM notifications WHERE user_id = $1`, fx.owner)
		_, _ = fx.pool.Exec(context.Background(), `DELETE FROM slack_notify_prefs WHERE user_id = $1`, fx.owner)
	})
}

// dgNotice writes the row a Digest-only notification leaves (route digest, no window).
func (fx *qfFx) dgNotice(kind string) uuid.UUID {
	fx.t.Helper()
	row, err := fx.q.DeferSlackItem(context.Background(), store.DeferSlackItemParams{
		UserID: fx.owner, Class: "automation", ItemKey: "notif:" + uuid.NewString(), Route: "digest", Kind: kind,
	})
	if err != nil {
		fx.t.Fatalf("defer the digest notice: %v", err)
	}
	return row.ID
}

type dgSend struct {
	ID       uuid.UUID
	Slot     string
	State    string
	Attempts int32
	Owner    pgtype.UUID
}

func (fx *qfFx) dgSends() []dgSend {
	fx.t.Helper()
	rows, err := fx.pool.Query(context.Background(), `SELECT id, slot, state, attempts, owner_instance FROM slack_scheduled_sends
		WHERE user_id = $1 AND kind = 'digest' ORDER BY slot`, fx.owner)
	if err != nil {
		fx.t.Fatalf("read digest claims: %v", err)
	}
	defer rows.Close()
	var out []dgSend
	for rows.Next() {
		var s dgSend
		if err := rows.Scan(&s.ID, &s.Slot, &s.State, &s.Attempts, &s.Owner); err != nil {
			fx.t.Fatalf("scan digest claim: %v", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		fx.t.Fatalf("read digest claims: %v", err)
	}
	return out
}

func (fx *qfFx) dgOnly() dgSend {
	fx.t.Helper()
	s := fx.dgSends()
	if len(s) != 1 {
		fx.t.Fatalf("want one digest claim, have %+v", s)
	}
	return s[0]
}

func (fx *qfFx) dgWait(state string) dgSend {
	fx.t.Helper()
	fx.waitFor("the digest claim to be "+state, func() bool {
		s := fx.dgSends()
		return len(s) == 1 && s[0].State == state
	})
	return fx.dgOnly()
}

type dgRow struct {
	Class, Route, Kind string
	WindowEnd          pgtype.Timestamptz
	Consumed           bool
	ConsumedBy, Claim  pgtype.UUID
}

func (fx *qfFx) dgItem(id uuid.UUID) dgRow {
	fx.t.Helper()
	var r dgRow
	err := fx.pool.QueryRow(context.Background(), `SELECT class, route, kind, window_end, consumed_at IS NOT NULL, consumed_by, summary_claim_id
		FROM slack_deferred_items WHERE id = $1`, id).Scan(&r.Class, &r.Route, &r.Kind, &r.WindowEnd, &r.Consumed, &r.ConsumedBy, &r.Claim)
	if err != nil {
		fx.t.Fatalf("read deferred row %s: %v", id, err)
	}
	return r
}

func dgSlotOf(due time.Time) string { return due.UTC().Format("2006-01-02") }

// dgWorldQuiet asserts nothing at all was sent to the owner's DM.
func (fx *qfFx) dgWorldQuiet(what string) {
	fx.t.Helper()
	if calls := fx.world.to(fx.channel); len(calls) != 0 {
		fx.t.Fatalf("%s: %d Slack calls to the owner's DM: %+v", what, len(calls), calls)
	}
}

func dgDigests(fx *qfFx) []qfCall { return fx.summaries(fx.channel) }

// dgLabel is the title the durable halts below carry in their stored Slack render.
const dgHaltTitle = "CI auto-fix halted for acme/api"

// --- acceptance example 4 and the durable halt

// TestDigestOnlyDurableHaltIsSettledPreferenceDigestAndConsumedByTheDigestLiveDB: with Automation set to
// Digest only, a durable ci_autofix_halted posts no DM and its notification is settled
// preference_digest in the statement that wrote its digest-route row; the redelivery claim never
// returns it; the next digest renders it under Scheduled and consumes it.
func TestDigestOnlyDurableHaltIsSettledPreferenceDigestAndConsumedByTheDigestLiveDB(t *testing.T) {
	fx := newQfFx(t)
	ctx := context.Background()
	now := fx.dbNow()
	// The digest is two hours ahead: nothing is due yet (digest_set_at is now).
	fx.dgSetDigest(apitypes.SlackNotifyDigestOnly, now.Add(2*time.Hour), now)
	src := &dgSource{}
	p1 := fx.startDigest(src)
	svc := notifysvc.New(p1.st.Queries, p1.n, 0, nil)
	row, err := svc.Notify(ctx, notifysvc.Notification{
		UserID: fx.owner, Kind: "ci_autofix_halted", Payload: map[string]string{"why": "test"},
		Slack:        &notifysvc.SlackRender{Title: dgHaltTitle, Body: "stopped"},
		DurableSlack: true,
	})
	if err != nil {
		t.Fatalf("Notify: %v", err)
	}
	fx.waitFor("the halt notification to be settled", func() bool {
		var delivered pgtype.Timestamptz
		if err := fx.pool.QueryRow(ctx, `SELECT slack_delivered_at FROM notifications WHERE id = $1`, row.ID).Scan(&delivered); err != nil {
			t.Fatalf("read the notification: %v", err)
		}
		return delivered.Valid
	})
	var reason *string
	if err := fx.pool.QueryRow(ctx, `SELECT slack_suppressed_reason FROM notifications WHERE id = $1`, row.ID).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason == nil || *reason != notifysvc.SlackSuppressedReasonDigest {
		t.Fatalf("settled reason = %v, want %q", reason, notifysvc.SlackSuppressedReasonDigest)
	}
	fx.dgWorldQuiet("a Digest-only halt")

	var itemID uuid.UUID
	if err := fx.pool.QueryRow(ctx, `SELECT id FROM slack_deferred_items WHERE user_id = $1 AND item_key = $2`, fx.owner, "notif:"+row.ID.String()).Scan(&itemID); err != nil {
		t.Fatalf("the halt's deferred row: %v", err)
	}
	if it := fx.dgItem(itemID); it.Route != "digest" || it.Class != "automation" || it.Kind != "ci_autofix_halted" || it.WindowEnd.Valid || it.Consumed || it.Claim.Valid {
		t.Fatalf("deferred row = %+v, want an unowned, unconsumed automation row on route digest with no window", it)
	}
	// The redeliverer never posts it: a settled row is not claimable however stale its last attempt.
	cliMustExec(t, fx.pool, `UPDATE notifications SET slack_attempted_at = now() - interval '2 days' WHERE id = $1`, row.ID)
	release := isolateForeignClaims(t, fx.pool, fx.owner)
	claimed, err := fx.q.ClaimPendingSlackNotifications(ctx, store.ClaimPendingSlackNotificationsParams{
		RetryAfterSecs: int32(notifysvc.SlackRetryAfter / time.Second), MaxAttempts: notifysvc.MaxSlackAttempts, Lim: 10,
	})
	release()
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	for _, c := range claimed {
		if c.ID == row.ID {
			t.Fatal("the redelivery claim returned a notification settled for the digest")
		}
	}

	// The digest comes due: the owner moves it ten minutes into the past (stamped now, then set an hour back).
	p1.stop()
	due := now.Add(-10 * time.Minute)
	fx.dgSetDigest(apitypes.SlackNotifyDigestOnly, due, now.Add(-time.Hour))
	p2 := fx.startDigest(src)
	sent := fx.dgWait("posted")
	if sent.Slot != dgSlotOf(due) || sent.Attempts != 1 || !sent.Owner.Valid || uuid.UUID(sent.Owner.Bytes) != p2.boot {
		t.Fatalf("claim %+v, want the digest of %s posted by boot %s on its first attempt", sent, dgSlotOf(due), p2.boot)
	}
	got := dgDigests(fx)
	if len(got) != 1 || len(fx.world.to(fx.channel)) != 1 {
		t.Fatalf("calls to the owner's DM = %+v, want exactly one digest", fx.world.to(fx.channel))
	}
	qfWantLines(t, got[0], []string{"Scheduled (latest fire each)", dgHaltTitle, "Notification settings"}, nil)
	if got[0].fallback != "Your uzi digest · "+due.UTC().Format("Monday 2 Jan") {
		t.Fatalf("fallback = %q", got[0].fallback)
	}
	if it := fx.dgItem(itemID); !it.Consumed || !it.ConsumedBy.Valid || uuid.UUID(it.ConsumedBy.Bytes) != sent.ID {
		t.Fatalf("the halt's row was not consumed by the digest claim: %+v", it)
	}
}

// TestDigestExample4ScheduleErrorWaitsForTheDigestLiveDB: Automation = Digest only with the digest later
// today: an overnight schedule_error posts no DM, is not held by quiet hours or any window, and appears
// in the next digest under Scheduled.
func TestDigestExample4ScheduleErrorWaitsForTheDigestLiveDB(t *testing.T) {
	fx := newQfFx(t)
	ctx := context.Background()
	now := fx.dbNow()
	fx.dgSetDigest(apitypes.SlackNotifyDigestOnly, now.Add(2*time.Hour), now)
	// Quiet hours cover the whole day, to show the digest route does not depend on the window.
	if _, err := fx.q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{
		UserID: fx.owner, SetQuiet: true, QuietStart: dgTime(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)), QuietEnd: dgTime(time.Date(2000, 1, 1, 23, 59, 0, 0, time.UTC)),
	}); err != nil {
		t.Fatalf("set quiet hours: %v", err)
	}
	src := &dgSource{}
	p1 := fx.startDigest(src)
	notifID := uuid.New()
	p1.n.PublishNotification(fx.owner, notifysvc.SlackRender{Kind: "schedule_error", Title: "Schedule error", Body: "boom", NotificationID: notifID})
	var itemID uuid.UUID
	fx.waitFor("the schedule_error's digest row", func() bool {
		return fx.pool.QueryRow(ctx, `SELECT id FROM slack_deferred_items WHERE user_id = $1 AND item_key = $2`, fx.owner, "notif:"+notifID.String()).Scan(&itemID) == nil
	})
	if it := fx.dgItem(itemID); it.Route != "digest" || it.WindowEnd.Valid {
		t.Fatalf("row = %+v, want route digest with no window", it)
	}
	fx.dgWorldQuiet("an overnight schedule_error under Digest only")

	p1.stop()
	due := now.Add(-10 * time.Minute)
	fx.dgSetDigest(apitypes.SlackNotifyDigestOnly, due, now.Add(-time.Hour))
	fx.startDigest(src)
	sent := fx.dgWait("posted")
	got := dgDigests(fx)
	if len(got) != 1 {
		t.Fatalf("calls to the owner's DM = %+v, want one digest", fx.world.to(fx.channel))
	}
	qfWantLines(t, got[0], []string{"Scheduled (latest fire each)", "Schedule error"}, nil)
	if it := fx.dgItem(itemID); !it.Consumed || uuid.UUID(it.ConsumedBy.Bytes) != sent.ID {
		t.Fatalf("row = %+v, want consumed by the digest", it)
	}
}

// --- acceptance example 3

// TestDigestExample3LateWithinThreeHoursIsSentOnceAndLaterIsSkippedLateLiveDB: the API was down at the
// digest time. Back within three hours it sends once (and a restart never sends it again); back after
// three hours it records skipped_late, sends nothing and leaves the digest rows for the next digest.
func TestDigestExample3LateWithinThreeHoursIsSentOnceAndLaterIsSkippedLateLiveDB(t *testing.T) {
	t.Run("two hours late", func(t *testing.T) {
		fx := newQfFx(t)
		now := fx.dbNow()
		due := now.Add(-2 * time.Hour)
		fx.dgSetDigest("", due, now.Add(-3*time.Hour))
		notice := fx.dgNotice("schedule_error")
		src := &dgSource{}
		p1 := fx.startDigest(src)
		sent := fx.dgWait("posted")
		if sent.Slot != dgSlotOf(due) || sent.Attempts != 1 {
			t.Fatalf("claim %+v, want the digest of %s posted once", sent, dgSlotOf(due))
		}
		if got := dgDigests(fx); len(got) != 1 {
			t.Fatalf("calls to the owner's DM = %+v, want one digest", fx.world.to(fx.channel))
		}
		p1.stop()
		p2 := fx.startDigest(src)
		p2.waitSettled()
		if got := len(fx.world.to(fx.channel)); got != 1 || len(fx.dgSends()) != 1 || fx.dgOnly().State != "posted" {
			t.Fatalf("a restart sent the posted digest again: %d calls, claims %+v", got, fx.dgSends())
		}
		if it := fx.dgItem(notice); !it.Consumed {
			t.Fatalf("the notice was not consumed: %+v", it)
		}
	})
	t.Run("four hours late", func(t *testing.T) {
		fx := newQfFx(t)
		now := fx.dbNow()
		due := now.Add(-4 * time.Hour)
		fx.dgSetDigest("", due, now.Add(-5*time.Hour))
		notice := fx.dgNotice("schedule_error")
		src := &dgSource{}
		p := fx.startDigest(src)
		skipped := fx.dgWait("skipped_late")
		p.waitSettled() // nothing more is claimed or sent after the late slot was recorded
		if got := fx.dgSends(); len(got) != 1 || got[0].State != "skipped_late" {
			t.Fatalf("claims after the scheduler settled = %+v, want only the skipped_late slot", got)
		}
		if skipped.Slot != dgSlotOf(due) || skipped.Attempts != 1 {
			t.Fatalf("claim %+v, want %s skipped_late on its first attempt", skipped, dgSlotOf(due))
		}
		fx.dgWorldQuiet("a digest more than three hours late")
		if src.calls.Load() != 0 {
			t.Fatalf("a late digest read its data %d times", src.calls.Load())
		}
		if it := fx.dgItem(notice); it.Consumed || it.Claim.Valid {
			t.Fatalf("the digest notice must be released for the next digest: %+v", it)
		}
	})
}

// --- recovery of a digest claim an earlier process left in flight

// TestDigestRecoveryOfAnOldBootsClaimLiveDB: a process dies with a digest claimed (before the start
// mark) or sending (after the Slack call): the next process resolves the claim by its state against
// exactly the rows it owned. A claimed digest is failed_definite, its rows are released untouched and
// the digest is retried once; a sending one is ambiguous, its owned rows are consumed, a row written
// after the claim is untouched, and nothing is sent again.
func TestDigestRecoveryOfAnOldBootsClaimLiveDB(t *testing.T) {
	t.Run("claimed: released and retried once", func(t *testing.T) {
		fx := newQfFx(t)
		now := fx.dbNow()
		fx.dgSetDigest("", now.Add(-10*time.Minute), now.Add(-time.Hour))
		a := fx.dgNotice("schedule_error")
		b := fx.dgNotice("judge_review")
		src := &dgSource{}
		crashed := make(chan struct{})
		var once sync.Once
		p1 := fx.startDigest(src, func(p *qfProc) {
			p.st.beforeStart = func() {
				once.Do(func() {
					p.crash() // the claim has committed; the start mark never runs
					close(crashed)
				})
			}
		})
		select {
		case <-crashed:
		case <-time.After(20 * time.Second):
			t.Fatal("the process never reached the start mark")
		}
		p1.stop()
		claim := fx.dgOnly()
		if claim.State != "claimed" || claim.Attempts != 1 || !claim.Owner.Valid || uuid.UUID(claim.Owner.Bytes) != p1.boot {
			t.Fatalf("after the crash the claim is %+v, want claimed at attempt 1 by boot %s", claim, p1.boot)
		}
		if got := fx.owned(claim.ID); !qfSameIDs(got, a, b) {
			t.Fatalf("the crashed claim owns %v, want exactly %s and %s", got, a, b)
		}
		fx.dgWorldQuiet("a digest claim that never started")

		p2 := fx.startDigest(src)
		posted := fx.dgWait("posted")
		if posted.ID != claim.ID || posted.Attempts != 2 || uuid.UUID(posted.Owner.Bytes) != p2.boot {
			t.Fatalf("the retry is %+v, want the same slot claimed again at attempt 2 by boot %s", posted, p2.boot)
		}
		got := dgDigests(fx)
		if len(got) != 1 || len(fx.world.to(fx.channel)) != 1 {
			t.Fatalf("calls to the owner's DM = %+v, want exactly one digest", fx.world.to(fx.channel))
		}
		qfWantLines(t, got[0], []string{"Schedule error", "Judge review ready"}, nil)
		fx.consumedBy("row a", a, posted.ID)
		fx.consumedBy("row b", b, posted.ID)
	})

	t.Run("sending: ambiguous, a row written after the claim is untouched", func(t *testing.T) {
		fx := newQfFx(t)
		now := fx.dbNow()
		fx.dgSetDigest("", now.Add(-10*time.Minute), now.Add(-time.Hour))
		a := fx.dgNotice("schedule_error")
		src := &dgSource{}
		var (
			mu      sync.Mutex
			late    uuid.UUID
			lateErr error
		)
		p1 := fx.startDigest(src, func(p *qfProc) {
			p.poster.onScheduled = func(int) error {
				// The claim owns a already. This row is written while the call is in flight; the process
				// then dies before it learns what Slack said.
				row, err := fx.q.DeferSlackItem(context.Background(), store.DeferSlackItemParams{
					UserID: fx.owner, Class: "automation", ItemKey: "notif:" + uuid.NewString(), Route: "digest", Kind: "mr_rework_halted",
				})
				mu.Lock()
				late, lateErr = row.ID, err
				mu.Unlock()
				p.crash()
				return nil
			}
		})
		fx.waitFor("the Slack call", func() bool { return len(fx.world.to(fx.channel)) == 1 })
		p1.stop()
		mu.Lock()
		lateID, err := late, lateErr
		mu.Unlock()
		if err != nil {
			t.Fatalf("write the row during the send: %v", err)
		}
		claim := fx.dgOnly()
		if claim.State != "sending" || !qfSameIDs(fx.owned(claim.ID), a) {
			t.Fatalf("after the crash the claim is %+v owning %v, want sending owning only %s", claim, fx.owned(claim.ID), a)
		}

		p2 := fx.startDigest(src)
		p2.waitSettled()
		claim = fx.dgOnly()
		if claim.State != "ambiguous" || claim.Attempts != 1 {
			t.Fatalf("final claim %+v, want ambiguous at attempt 1", claim)
		}
		fx.consumedBy("the owned row", a, claim.ID)
		if it := fx.dgItem(lateID); it.Consumed || it.Claim.Valid || it.Class != "automation" || it.Route != "digest" {
			t.Fatalf("the row written after the claim must be untouched and unowned: %+v", it)
		}
		if got := len(fx.world.to(fx.channel)); got != 1 {
			t.Fatalf("calls to the owner's DM = %d after recovery, want only the one that was made", got)
		}
		p2.stop()

		// The next digest slot carries the late row and not the consumed one: claim a later slot directly.
		next, err := fx.q.ClaimAndOwnSlackSend(context.Background(), store.ClaimAndOwnSlackSendParams{
			UserID: fx.owner, Kind: "digest", Slot: "2999-01-01", Boot: uuid.New(), SlotEnd: pgtype.Timestamptz{Time: time.Now(), Valid: true},
		})
		if err != nil {
			t.Fatalf("claim the next slot: %v", err)
		}
		if !qfSameIDs(next.OwnedIds, lateID) {
			t.Fatalf("the next slot owns %v, want exactly the row written after the earlier claim %s", next.OwnedIds, lateID)
		}
	})
}

// A digest read error before the call (the data source down) fails the claim, releases the rows and
// the next tick posts once: the claim machinery, not the scheduler, carries the retry.
func TestDigestSourceErrorIsRetriedOnTheNextProcessLiveDB(t *testing.T) {
	fx := newQfFx(t)
	now := fx.dbNow()
	fx.dgSetDigest("", now.Add(-10*time.Minute), now.Add(-time.Hour))
	notice := fx.dgNotice("schedule_error")
	src := &dgSource{err: errors.New("usage unavailable")}
	p1 := fx.startDigest(src)
	failed := fx.dgWait("failed_definite")
	if failed.Attempts != 1 {
		t.Fatalf("claim %+v, want failed_definite after one attempt", failed)
	}
	fx.dgWorldQuiet("a digest whose data source failed")
	if it := fx.dgItem(notice); it.Consumed || it.Claim.Valid {
		t.Fatalf("the rows must be released: %+v", it)
	}
	p1.stop()
	src.err = nil
	fx.startDigest(src)
	posted := fx.dgWait("posted")
	if posted.Attempts != 2 || len(dgDigests(fx)) != 1 {
		t.Fatalf("claim %+v, digests %d, want one digest on the second attempt", posted, len(dgDigests(fx)))
	}
	if !strings.Contains(dgDigests(fx)[0].text, "Schedule error") {
		t.Fatalf("digest text: %s", dgDigests(fx)[0].text)
	}
}
