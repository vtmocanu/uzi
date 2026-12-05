package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4850 modules 6 and 7 against a REAL Postgres and the REAL scheduler, flush and claim
// statements: what a quiet-hours summary does when the API process dies between the claim and the
// send, after a failed or accepted call and before the finish, and when the owner's Slack account
// changes under it, plus the decision re-post and its retry pass. Only Slack is fake.
//
// Each "process" is a slacksvc.Notifier with its own boot id and its own connection pool. A crash is
// the pool being closed at the exact step (a hook in the store wrapper or in the fake poster), so
// every later statement of that process fails and the database keeps exactly what had committed;
// the next process then starts from that state. The scheduler ticks once when Run starts, so one
// process is one tick, and the notifier's clock is the wall clock (it cannot be injected from
// outside slacksvc): rows are written with window ends in the past relative to the database clock.
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

const qfBaseURL = "http://uzi.test"

// qfDM is the DM channel the fake workspace opens for a Slack user id.
func qfDM(slackID string) string { return "D-" + slackID }

// --- the fake Slack workspace

// qfCall is one chat.postMessage-shaped call the fake workspace received.
type qfCall struct {
	method   string // "scheduled" (PostScheduled: the summary DM), "blocks" (PostBlocks), "text" (Post)
	channel  string
	thread   string
	fallback string
	text     string // the blocks as unescaped JSON, for substring checks
	ts       string // what the call answered with on success
	err      error  // what the call answered with on failure
	// broadcast is true for a PostThreadBroadcast (method is still "blocks").
	broadcast bool
}

type qfWorld struct {
	mu    sync.Mutex
	calls []qfCall
	seq   int
}

func (w *qfWorld) record(c qfCall) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls = append(w.calls, c)
}

func (w *qfWorld) nextTS() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seq++
	return fmt.Sprintf("1700000000.%06d", w.seq)
}

// to returns, in call order, the calls made to one DM channel.
func (w *qfWorld) to(channel string) []qfCall {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []qfCall
	for _, c := range w.calls {
		if c.channel == channel {
			out = append(out, c)
		}
	}
	return out
}

func qfOf(calls []qfCall, method string) []qfCall {
	var out []qfCall
	for _, c := range calls {
		if c.method == method {
			out = append(out, c)
		}
	}
	return out
}

func qfBlocksText(blocks []slack.Block) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(blocks); err != nil {
		return "marshal error: " + err.Error()
	}
	return buf.String()
}

// qfPoster is the Slack surface of one fake process: a slacksvc.Poster that opens "D-<slack id>"
// DMs and a slacksvc.ScheduledPoster whose requests are never refused by a pacer.
type qfPoster struct {
	world *qfWorld
	// onScheduled runs inside PostScheduled, when the request is made; the error it returns is the
	// call's answer. call counts this process's PostScheduled calls from 1.
	onScheduled func(call int) error
	// onBlocks decides the answer of a PostBlocks call.
	onBlocks  func(c qfCall) error
	scheduled atomic.Int32
}

var (
	_ slacksvc.Poster          = (*qfPoster)(nil)
	_ slacksvc.ScheduledPoster = (*qfPoster)(nil)
)

func (p *qfPoster) OpenDM(_ context.Context, slackUserID string) (string, error) {
	return qfDM(slackUserID), nil
}

func (p *qfPoster) Post(_ context.Context, channelID, threadTS, text string) (string, error) {
	ts := p.world.nextTS()
	p.world.record(qfCall{method: "text", channel: channelID, thread: threadTS, fallback: text, text: text, ts: ts})
	return ts, nil
}

func (p *qfPoster) PostBlocks(ctx context.Context, channelID, threadTS, fallback string, blocks []slack.Block) (string, error) {
	return p.postBlocks(ctx, channelID, threadTS, fallback, blocks, false)
}

func (p *qfPoster) PostThreadBroadcast(ctx context.Context, channelID, threadTS, fallback string, blocks []slack.Block) (string, error) {
	return p.postBlocks(ctx, channelID, threadTS, fallback, blocks, true)
}

func (p *qfPoster) postBlocks(ctx context.Context, channelID, threadTS, fallback string, blocks []slack.Block, broadcast bool) (string, error) {
	c := qfCall{method: "blocks", channel: channelID, thread: threadTS, fallback: fallback, text: qfBlocksText(blocks), broadcast: broadcast}
	if p.onBlocks != nil {
		c.err = p.onBlocks(c)
	}
	if c.err == nil {
		c.ts = p.world.nextTS()
	} else {
		qfMarkPostFailed(ctx)
	}
	p.world.record(c)
	return c.ts, c.err
}

// qfFailureMarker is a real production poster that cannot read a token: its PostBlocks returns an
// error before any request is built.
var qfFailureMarker = slacksvc.NewPoster(func(context.Context) (string, error) { return "", errors.New("no token") }, nil, nil)

// qfMarkPostFailed does what the production poster does when a post under a paced context was tried
// and failed: it marks the context's pacing slot, which slacksvc.ScheduledPostFailed reads and the
// decision retry's failure record depends on. The poster's own marker is unexported, so the failed
// call is routed through qfFailureMarker, whose deferred marker runs on any error that is not a
// pacer refusal.
func qfMarkPostFailed(ctx context.Context) {
	_, _ = qfFailureMarker.PostBlocks(ctx, "", "", "", nil)
}

func (p *qfPoster) PostScheduled(_ context.Context, channel, fallback string, blocks []slack.Block) (string, error) {
	n := int(p.scheduled.Add(1))
	c := qfCall{method: "scheduled", channel: channel, fallback: fallback, text: qfBlocksText(blocks)}
	if p.onScheduled != nil {
		c.err = p.onScheduled(n)
	}
	if c.err == nil {
		c.ts = p.world.nextTS()
	}
	p.world.record(c)
	return c.ts, c.err
}

func (p *qfPoster) Update(context.Context, string, string, string) error { return nil }

func (p *qfPoster) UpdateBlocks(context.Context, string, string, string, []slack.Block) error {
	return nil
}

func (p *qfPoster) PostEphemeral(context.Context, string, string, string) error { return nil }
func (p *qfPoster) AddReaction(context.Context, string, string, string) error   { return nil }
func (p *qfPoster) DeleteMessage(context.Context, string, string) error         { return nil }

func (p *qfPoster) LookupUserByEmail(context.Context, string) (string, error) {
	return "", errors.New("not used by the flush")
}

func (p *qfPoster) ScheduledReady(string, slacksvc.Priority, int) (bool, time.Time) {
	return true, time.Time{}
}
func (p *qfPoster) ScheduledNotBefore(string) time.Time { return time.Time{} }

// --- the store of one fake process

// qfStore is a process's store: the real queries over its own pool, with hooks around the claim and
// the start of a send and a record of what the scheduler selected.
type qfStore struct {
	*store.Queries
	// Hooks, set before the process starts, run on the notifier's goroutine around the named call.
	beforeClaim, afterClaim, beforeStart, afterStart func()

	// ticks counts finished scheduler selections: ClaimPendingSlackDecisions is the last call of a tick.
	// flushSelections and flushFailures count the flush selection's calls and its failed ones, so a
	// test that expects no owner can tell "nothing selected" from "the selection failed".
	ticks, flushSelections, flushFailures atomic.Int32
	mu                                    sync.Mutex
	selected                              []uuid.UUID
}

var _ slacksvc.ScheduledStore = (*qfStore)(nil)

func (s *qfStore) ClaimSlackFlushCandidates(ctx context.Context, lim int32) ([]store.ClaimSlackFlushCandidatesRow, error) {
	rows, err := s.Queries.ClaimSlackFlushCandidates(ctx, lim)
	s.flushSelections.Add(1)
	if err != nil {
		s.flushFailures.Add(1)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range rows {
		s.selected = append(s.selected, r.UserID)
	}
	return rows, err
}

func (s *qfStore) ClaimPendingSlackDecisions(ctx context.Context, lim int32) ([]store.ClaimPendingSlackDecisionsRow, error) {
	rows, err := s.Queries.ClaimPendingSlackDecisions(ctx, lim)
	s.ticks.Add(1)
	return rows, err
}

func (s *qfStore) ClaimAndOwnSlackSend(ctx context.Context, arg store.ClaimAndOwnSlackSendParams) (store.ClaimAndOwnSlackSendRow, error) {
	if s.beforeClaim != nil {
		s.beforeClaim()
	}
	row, err := s.Queries.ClaimAndOwnSlackSend(ctx, arg)
	if s.afterClaim != nil {
		s.afterClaim()
	}
	return row, err
}

func (s *qfStore) MarkSlackSendStarted(ctx context.Context, arg store.MarkSlackSendStartedParams) (int64, error) {
	if s.beforeStart != nil {
		s.beforeStart()
	}
	n, err := s.Queries.MarkSlackSendStarted(ctx, arg)
	if s.afterStart != nil {
		s.afterStart()
	}
	return n, err
}

func (s *qfStore) selectedOwner(owner uuid.UUID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.selected, owner)
}

// --- one fake API process

type qfProc struct {
	fx       *qfFx
	boot     uuid.UUID
	pool     *pgxpool.Pool
	st       *qfStore
	poster   *qfPoster
	n        *slacksvc.Notifier
	cancel   context.CancelFunc
	done     chan struct{}
	stopOnce sync.Once
}

// crash is the process dying: its pool is closed, so no later statement of it reaches the database.
// It is called from a hook on the notifier's own goroutine, which holds no connection at that point.
func (p *qfProc) crash() { p.pool.Close() }

// stop ends the process and joins its goroutines.
func (p *qfProc) stop() {
	p.stopOnce.Do(func() {
		p.cancel()
		<-p.done
		p.pool.Close()
	})
}

// waitTick waits for the process's first scheduler selection to finish. Whatever it selected is
// handled by the drain after that, so a test that expects work waits on that work's own effect; a
// test that expects none checks the selection.
func (p *qfProc) waitTick() {
	p.fx.t.Helper()
	p.fx.waitFor("the first scheduler tick", func() bool { return p.st.ticks.Load() >= 1 })
	if p.st.flushSelections.Load() == 0 || p.st.flushFailures.Load() != 0 {
		p.fx.t.Fatalf("the flush selection ran %d times and failed %d", p.st.flushSelections.Load(), p.st.flushFailures.Load())
	}
}

type qfLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *qfLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *qfLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// --- the fixture

type qfFx struct {
	t       *testing.T
	dsn     string
	pool    *pgxpool.Pool // the test's own connection: a separate connection from every process's
	q       *store.Queries
	world   *qfWorld
	log     qfLog
	owner   uuid.UUID
	slackID string
	channel string
}

// newQfFx seeds one deliverable owner (a confirmed Slack link, notifications on, default
// preferences: no quiet hours, so the owner is outside every window).
func newQfFx(t *testing.T) *qfFx {
	t.Helper()
	_, _, pool := cliLiveDB(t)
	fx := &qfFx{t: t, dsn: os.Getenv("UZI_TEST_DATABASE_URL"), pool: pool, q: store.New(pool), world: &qfWorld{}}
	fx.owner = cliSeedUser(t, pool, false)
	fx.slackID = "U" + strings.ToUpper(strings.ReplaceAll(fx.owner.String(), "-", ""))[:10]
	fx.channel = qfDM(fx.slackID)
	cliMustExec(t, pool, `UPDATE users SET slack_member_id = $2, slack_resolved_id = $2, slack_link_confirmed_at = now(), slack_notify = true WHERE id = $1`, fx.owner, fx.slackID)
	t.Cleanup(fx.cleanup)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("notifier log:\n%s", fx.log.String())
		}
	})
	return fx
}

func (fx *qfFx) cleanup() {
	ctx := context.Background()
	for _, sql := range []string{
		`DELETE FROM slack_deferred_items WHERE user_id = $1`,
		`DELETE FROM slack_scheduled_sends WHERE user_id = $1`,
		`DELETE FROM runs WHERE user_id = $1`,
		`DELETE FROM repos WHERE connection_id IN (SELECT id FROM forge_connections WHERE user_id = $1)`,
		`DELETE FROM forge_connections WHERE user_id = $1`,
		`DELETE FROM users WHERE id = $1`,
	} {
		_, _ = fx.pool.Exec(ctx, sql, fx.owner)
	}
}

// start runs a new API process: a fresh pool, a fresh boot id, a fresh notifier (an empty DM
// cache). configure sets its hooks before it runs.
func (fx *qfFx) start(configure ...func(*qfProc)) *qfProc {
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
		slacksvc.WithNotifyPrefs(p.st), slacksvc.WithBootID(p.boot))
	var rctx context.Context
	rctx, p.cancel = context.WithCancel(ctx)
	go func() {
		defer close(p.done)
		p.n.Run(rctx)
	}()
	fx.t.Cleanup(p.stop)
	return p
}

// waitFor polls cond until it holds, bounded at 20 s.
func (fx *qfFx) waitFor(what string, cond func() bool) {
	fx.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			fx.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (fx *qfFx) dbNow() time.Time {
	fx.t.Helper()
	var now time.Time
	if err := fx.pool.QueryRow(context.Background(), `SELECT now()`).Scan(&now); err != nil {
		fx.t.Fatalf("read the database clock: %v", err)
	}
	return now.Truncate(time.Second)
}

// deferRowErr writes one informational row for the owner, as a deferral would have (a notification
// row: it renders from its kind alone), with the window it was deferred in ending at windowEnd. It
// reports an error instead of failing the test, so a hook on a notifier goroutine can use it.
func (fx *qfFx) deferRowErr(route, kind string, windowEnd time.Time) (uuid.UUID, error) {
	row, err := fx.q.DeferSlackItem(context.Background(), store.DeferSlackItemParams{
		UserID: fx.owner, Class: "automation", ItemKey: "notif:" + uuid.NewString(), Route: route, Kind: kind,
		WindowEnd: pgtype.Timestamptz{Time: windowEnd, Valid: true},
	})
	return row.ID, err
}

func (fx *qfFx) deferRow(route, kind string, windowEnd time.Time) uuid.UUID {
	fx.t.Helper()
	id, err := fx.deferRowErr(route, kind, windowEnd)
	if err != nil {
		fx.t.Fatalf("defer %s row: %v", kind, err)
	}
	return id
}

type qfItem struct {
	Claim      pgtype.UUID
	Consumed   bool
	ConsumedBy pgtype.UUID
	Attempts   int32
	LastFailed pgtype.Timestamptz
	State      pgtype.Text
	Summarized pgtype.Timestamptz
}

func (fx *qfFx) item(id uuid.UUID) qfItem {
	fx.t.Helper()
	var it qfItem
	err := fx.pool.QueryRow(context.Background(), `SELECT summary_claim_id, consumed_at IS NOT NULL, consumed_by, attempts, last_failed_at, decision_state, summarized_at
		FROM slack_deferred_items WHERE id = $1`, id).Scan(&it.Claim, &it.Consumed, &it.ConsumedBy, &it.Attempts, &it.LastFailed, &it.State, &it.Summarized)
	if err != nil {
		fx.t.Fatalf("read deferred row %s: %v", id, err)
	}
	return it
}

// untouched asserts a row is exactly as deferred: unowned, unconsumed, no failure stamped.
func (fx *qfFx) untouched(what string, id uuid.UUID) {
	fx.t.Helper()
	it := fx.item(id)
	if it.Claim.Valid || it.Consumed || it.Attempts != 0 || it.LastFailed.Valid {
		fx.t.Fatalf("%s is not untouched: %+v", what, it)
	}
}

// consumedBy asserts a row was consumed by the claim.
func (fx *qfFx) consumedBy(what string, id uuid.UUID, claim uuid.UUID) {
	fx.t.Helper()
	it := fx.item(id)
	if !it.Consumed || !it.ConsumedBy.Valid || uuid.UUID(it.ConsumedBy.Bytes) != claim {
		fx.t.Fatalf("%s was not consumed by claim %s: %+v", what, claim, it)
	}
}

type qfSend struct {
	ID       uuid.UUID
	Slot     string
	State    string
	Attempts int32
	Owner    pgtype.UUID
}

// sends are the owner's quiet-hours claims, oldest slot first.
func (fx *qfFx) sends() []qfSend {
	fx.t.Helper()
	rows, err := fx.pool.Query(context.Background(), `SELECT id, slot, state, attempts, owner_instance FROM slack_scheduled_sends
		WHERE user_id = $1 AND kind = 'quiet_flush' ORDER BY slot`, fx.owner)
	if err != nil {
		fx.t.Fatalf("read claims: %v", err)
	}
	defer rows.Close()
	var out []qfSend
	for rows.Next() {
		var s qfSend
		if err := rows.Scan(&s.ID, &s.Slot, &s.State, &s.Attempts, &s.Owner); err != nil {
			fx.t.Fatalf("scan claim: %v", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		fx.t.Fatalf("read claims: %v", err)
	}
	return out
}

// onlySend is the owner's one claim.
func (fx *qfFx) onlySend() qfSend {
	fx.t.Helper()
	s := fx.sends()
	if len(s) != 1 {
		fx.t.Fatalf("want one claim, have %+v", s)
	}
	return s[0]
}

// waitSend waits for the owner's n-th claim (0-based, oldest slot first) to be in state.
func (fx *qfFx) waitSend(n int, state string) qfSend {
	fx.t.Helper()
	fx.waitFor(fmt.Sprintf("claim %d to be %s", n, state), func() bool {
		s := fx.sends()
		return len(s) > n && s[n].State == state
	})
	return fx.sends()[n]
}

// waitSettled waits for the owner's n-th claim to leave claimed and sending, whatever it became.
func (fx *qfFx) waitSettled(n int) qfSend {
	fx.t.Helper()
	fx.waitFor(fmt.Sprintf("claim %d to finish", n), func() bool {
		s := fx.sends()
		return len(s) > n && s[n].State != "claimed" && s[n].State != "sending"
	})
	return fx.sends()[n]
}

// ownedIDs are the rows a claim owns right now: stamped with it and not yet consumed (a consumed
// row keeps the stamp as history). It reports an error instead of failing the test,
// so a hook on a notifier goroutine can use it.
func (fx *qfFx) ownedIDs(claim uuid.UUID) ([]uuid.UUID, error) {
	rows, err := fx.pool.Query(context.Background(), `SELECT id FROM slack_deferred_items WHERE summary_claim_id = $1 AND consumed_at IS NULL`, claim)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (fx *qfFx) owned(claim uuid.UUID) []uuid.UUID {
	fx.t.Helper()
	ids, err := fx.ownedIDs(claim)
	if err != nil {
		fx.t.Fatalf("read owned rows: %v", err)
	}
	return ids
}

func qfSameIDs(got []uuid.UUID, want ...uuid.UUID) bool {
	if len(got) != len(want) {
		return false
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			return false
		}
	}
	return true
}

func qfSlot(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// summaries are the summary DMs the owner's channel received.
func (fx *qfFx) summaries(channel string) []qfCall { return qfOf(fx.world.to(channel), "scheduled") }

// qfWantLines asserts a summary names every label in has and none in lacks.
func qfWantLines(t *testing.T, c qfCall, has []string, lacks []string) {
	t.Helper()
	for _, h := range has {
		if !strings.Contains(c.text, h) {
			t.Fatalf("the summary lacks %q: %s", h, c.text)
		}
	}
	for _, l := range lacks {
		if strings.Contains(c.text, l) {
			t.Fatalf("the summary lists %q, which it must not: %s", l, c.text)
		}
	}
}

// The notification kinds below render as these fixed labels (slacksvc notificationLabel).
const (
	qfKindA, qfLabelA = "schedule_error", "Schedule error"
	qfKindB, qfLabelB = "ci_autofix_halted", "CI autofix halted"
	qfKindC, qfLabelC = "mr_rework_halted", "MR rework halted"
	qfKindD, qfLabelD = "judge_review", "Judge review ready"
)

// --- (a) the claim is committed before the call, and one summary covers every window

// TestQuietFlushClaimIsCommittedBeforeTheSendLiveDB: when Slack is called, a separate connection
// already sees the claim as `sending`, owned by the calling process, owning exactly the due rows;
// two windows that ended a day apart (a long downtime) give one summary, not one per window; a
// row of the other route is never owned.
func TestQuietFlushClaimIsCommittedBeforeTheSendLiveDB(t *testing.T) {
	fx := newQfFx(t)
	base := fx.dbNow()
	older := fx.deferRow("quiet", qfKindA, base.Add(-30*time.Hour))
	newer := fx.deferRow("quiet", qfKindB, base.Add(-time.Hour))
	digest := fx.deferRow("digest", qfKindD, base.Add(-time.Hour))

	var (
		mu  sync.Mutex
		obs struct {
			err    error
			state  string
			owner  pgtype.UUID
			claim  uuid.UUID
			owned  []uuid.UUID
			called int
		}
	)
	p := fx.start(func(p *qfProc) {
		p.poster.onScheduled = func(int) error {
			mu.Lock()
			defer mu.Unlock()
			obs.called++
			// Read through the test's own pool: a connection that is not the process's.
			err := fx.pool.QueryRow(context.Background(), `SELECT id, state, owner_instance FROM slack_scheduled_sends WHERE user_id = $1`, fx.owner).
				Scan(&obs.claim, &obs.state, &obs.owner)
			if err == nil {
				obs.owned, err = fx.ownedIDs(obs.claim)
			}
			obs.err = err
			return nil
		}
	})
	fx.waitFor("the Slack call", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return obs.called > 0
	})
	mu.Lock()
	o := obs
	mu.Unlock()
	if o.called != 1 || o.err != nil {
		t.Fatalf("poster called %d times, read error %v", o.called, o.err)
	}
	if o.state != "sending" || !o.owner.Valid || uuid.UUID(o.owner.Bytes) != p.boot {
		t.Fatalf("when Slack was called a separate connection saw state %q owner %v, want sending owned by boot %s", o.state, o.owner, p.boot)
	}
	if !qfSameIDs(o.owned, older, newer) {
		t.Fatalf("the claim owned %v when Slack was called, want exactly %s and %s", o.owned, older, newer)
	}
	sent := fx.waitSend(0, "posted")
	if sent.ID != o.claim || sent.Attempts != 1 || sent.Slot != qfSlot(base.Add(-time.Hour)) {
		t.Fatalf("final claim %+v, want the observed claim at attempt 1 in the slot of the latest window end %s", sent, qfSlot(base.Add(-time.Hour)))
	}
	got := fx.summaries(fx.channel)
	if len(got) != 1 || len(fx.world.to(fx.channel)) != 1 {
		t.Fatalf("calls to the owner's DM = %+v, want exactly one summary", fx.world.to(fx.channel))
	}
	qfWantLines(t, got[0], []string{qfLabelA, qfLabelB}, []string{qfLabelD})
	if got[0].fallback != "While you were away" {
		t.Fatalf("fallback %q", got[0].fallback)
	}
	fx.consumedBy("the older window's row", older, sent.ID)
	fx.consumedBy("the newer window's row", newer, sent.ID)
	fx.untouched("the digest-route row", digest)
}

// --- (1) a crash right after the claim, before MarkSlackSendStarted

// TestQuietFlushCrashAfterClaimBeforeSendLiveDB: the process dies with the claim committed and no
// Slack call made. The next process (new boot id, new pool) resolves the claim as failed_definite
// and releases exactly the rows it owned, untouched; the tick after posts the summary once.
func TestQuietFlushCrashAfterClaimBeforeSendLiveDB(t *testing.T) {
	fx := newQfFx(t)
	base := fx.dbNow()
	a := fx.deferRow("quiet", qfKindA, base.Add(-2*time.Hour))
	b := fx.deferRow("quiet", qfKindB, base.Add(-time.Hour))
	digest := fx.deferRow("digest", qfKindD, base.Add(-time.Hour))

	crashed := make(chan struct{})
	var once sync.Once
	p1 := fx.start(func(p *qfProc) {
		p.st.beforeStart = func() {
			once.Do(func() {
				p.crash() // the claim has committed; the send never starts
				close(crashed)
			})
		}
	})
	select {
	case <-crashed:
	case <-time.After(20 * time.Second):
		t.Fatal("the process never reached the send")
	}
	p1.stop()

	claim := fx.onlySend()
	if claim.State != "claimed" || claim.Attempts != 1 || !claim.Owner.Valid || uuid.UUID(claim.Owner.Bytes) != p1.boot {
		t.Fatalf("after the crash the claim is %+v, want claimed at attempt 1 by boot %s", claim, p1.boot)
	}
	if !qfSameIDs(fx.owned(claim.ID), a, b) {
		t.Fatalf("the crashed claim owns %v, want exactly %s and %s", fx.owned(claim.ID), a, b)
	}
	if calls := fx.world.to(fx.channel); len(calls) != 0 {
		t.Fatalf("Slack was called before the send started: %+v", calls)
	}

	// The next process: hold its first claim attempt so the state recovery left can be read.
	reached, release := make(chan struct{}), make(chan struct{})
	var holdOnce sync.Once
	p2 := fx.start(func(p *qfProc) {
		p.st.beforeClaim = func() {
			holdOnce.Do(func() {
				close(reached)
				<-release
			})
		}
	})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce) // registered after p2's stop, so it runs first and never leaves the drain blocked
	select {
	case <-reached:
	case <-time.After(20 * time.Second):
		t.Fatal("the next process never tried to claim")
	}
	recovered := fx.onlySend()
	if recovered.ID != claim.ID || recovered.State != "failed_definite" || recovered.Attempts != 1 {
		t.Fatalf("recovery left %+v, want the same claim failed_definite at attempt 1", recovered)
	}
	if got := fx.owned(claim.ID); len(got) != 0 {
		t.Fatalf("the recovered claim still owns %v", got)
	}
	fx.untouched("owned row a", a)
	fx.untouched("owned row b", b)
	fx.untouched("the digest-route row", digest)
	if calls := fx.world.to(fx.channel); len(calls) != 0 {
		t.Fatalf("recovery posted: %+v", calls)
	}

	releaseOnce()
	posted := fx.waitSend(0, "posted")
	if posted.ID != claim.ID || posted.Attempts != 2 || !posted.Owner.Valid || uuid.UUID(posted.Owner.Bytes) != p2.boot {
		t.Fatalf("the retry is %+v, want the same slot claimed again at attempt 2 by boot %s", posted, p2.boot)
	}
	p2.waitTick()
	got := fx.summaries(fx.channel)
	if len(got) != 1 || len(fx.world.to(fx.channel)) != 1 {
		t.Fatalf("calls to the owner's DM = %+v, want exactly one summary", fx.world.to(fx.channel))
	}
	qfWantLines(t, got[0], []string{qfLabelA, qfLabelB}, []string{qfLabelD})
	fx.consumedBy("row a", a, posted.ID)
	fx.consumedBy("row b", b, posted.ID)
	fx.untouched("the digest-route row", digest)
}

// --- (2) a transport failure after `sending`, (3) acceptance before the finish

// closedSlot asserts the slot of a final claim is never claimed again: a row of the same window
// (same slot) arrives, a new process ticks, and it posts nothing and claims nothing.
func (fx *qfFx) closedSlot(windowEnd time.Time, calls int) {
	fx.t.Helper()
	before := fx.sends()
	late := fx.deferRow("quiet", qfKindC, windowEnd)
	p := fx.start()
	p.waitTick()
	if p.st.selectedOwner(fx.owner) {
		fx.t.Fatal("a final slot was selected for a flush again")
	}
	if got := len(fx.world.to(fx.channel)); got != calls {
		fx.t.Fatalf("calls to the owner's DM = %d after the slot closed, want %d", got, calls)
	}
	if after := fx.sends(); len(after) != len(before) || after[0].State != before[0].State || after[0].Attempts != before[0].Attempts {
		fx.t.Fatalf("claims changed from %+v to %+v", before, after)
	}
	fx.untouched("the row that arrived for the closed slot", late)
}

// TestQuietFlushAmbiguousSendIsNeverRepostedLiveDB: a send whose outcome is unknown ends
// ambiguous, consumes the rows it owned and is never sent again, whether the process finished the
// claim itself, died right after the transport failed, or died right after Slack accepted.
func TestQuietFlushAmbiguousSendIsNeverRepostedLiveDB(t *testing.T) {
	transportFailure := func() error {
		return &slacksvc.SendError{Outcome: slacksvc.SendAmbiguous, Err: errors.New("read tcp 10.0.0.2:443: connection reset by peer")}
	}
	cases := []struct {
		name string
		// call is the poster's answer; crash makes the process die inside it, before the finish.
		call  func() error
		crash bool
	}{
		{"transport failure finished by the process", transportFailure, false},
		{"transport failure then a crash before the finish", transportFailure, true},
		{"slack accepted then a crash before the finish", func() error { return nil }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newQfFx(t)
			base := fx.dbNow()
			a := fx.deferRow("quiet", qfKindA, base.Add(-2*time.Hour))
			b := fx.deferRow("quiet", qfKindB, base.Add(-time.Hour))
			digest := fx.deferRow("digest", qfKindD, base.Add(-time.Hour))

			p1 := fx.start(func(p *qfProc) {
				p.poster.onScheduled = func(int) error {
					if tc.crash {
						p.crash() // the call is made; the process never learns what Slack said
					}
					return tc.call()
				}
			})
			fx.waitFor("the Slack call", func() bool { return len(fx.world.to(fx.channel)) == 1 })
			if !tc.crash {
				fx.waitSettled(0)
			}
			p1.stop()
			claim := fx.onlySend()
			if tc.crash {
				if claim.State != "sending" || claim.Attempts != 1 || !qfSameIDs(fx.owned(claim.ID), a, b) {
					t.Fatalf("after the crash the claim is %+v owning %v, want sending at attempt 1 owning %s and %s", claim, fx.owned(claim.ID), a, b)
				}
				// The next process resolves what no live sender holds (before its first tick): a
				// claim that was sending is ambiguous, never failed_definite.
				p2 := fx.start()
				p2.waitTick()
				claim = fx.onlySend()
				if p2.st.selectedOwner(fx.owner) {
					t.Fatal("the next process selected the owner again")
				}
				p2.stop() // closedSlot below starts its own process
			}
			if claim.State != "ambiguous" || claim.Attempts != 1 {
				t.Fatalf("final claim %+v, want ambiguous at attempt 1", claim)
			}
			if got := fx.owned(claim.ID); len(got) != 0 {
				t.Fatalf("the ambiguous claim still owns %v", got)
			}
			fx.consumedBy("row a", a, claim.ID)
			fx.consumedBy("row b", b, claim.ID)
			fx.untouched("the digest-route row", digest)
			if got := len(fx.world.to(fx.channel)); got != 1 {
				t.Fatalf("calls to the owner's DM = %d, want exactly the one that was made", got)
			}
			fx.closedSlot(base.Add(-time.Hour), 1)
		})
	}
}

// --- (4) one slot is flushed once, later rows wait for their own slot

// TestQuietFlushRowWrittenAfterTheClaimGoesToTheNextSlotLiveDB: a row deferred while a send is in
// flight is not owned by it, survives its finish unowned and goes out in its own slot.
func TestQuietFlushRowWrittenAfterTheClaimGoesToTheNextSlotLiveDB(t *testing.T) {
	fx := newQfFx(t)
	base := fx.dbNow()
	a := fx.deferRow("quiet", qfKindA, base.Add(-3*time.Hour))
	b := fx.deferRow("quiet", qfKindB, base.Add(-2*time.Hour))

	var (
		mu      sync.Mutex
		late    uuid.UUID
		lateErr error
	)
	p1 := fx.start(func(p *qfProc) {
		p.poster.onScheduled = func(int) error {
			// The claim owns a and b already: this row is of a later window (one that ended an hour ago).
			mu.Lock()
			defer mu.Unlock()
			late, lateErr = fx.deferRowErr("quiet", qfKindC, base.Add(-time.Hour))
			return nil
		}
	})
	first := fx.waitSend(0, "posted")
	mu.Lock()
	lateID, err := late, lateErr
	mu.Unlock()
	if err != nil {
		t.Fatalf("defer during the send: %v", err)
	}
	fx.consumedBy("row a", a, first.ID)
	fx.consumedBy("row b", b, first.ID)
	fx.untouched("the row written after the claim", lateID)
	got := fx.summaries(fx.channel)
	if len(got) != 1 {
		t.Fatalf("calls to the owner's DM = %+v, want one summary so far", fx.world.to(fx.channel))
	}
	qfWantLines(t, got[0], []string{qfLabelA, qfLabelB}, []string{qfLabelC})

	// The next process finds the later row's slot. Stop the first one before it starts: two live
	// notifiers could recover each other's in-flight claim as ambiguous.
	p1.stop()
	fx.start()
	second := fx.waitSend(1, "posted")
	if first.Slot != qfSlot(base.Add(-2*time.Hour)) || second.Slot != qfSlot(base.Add(-time.Hour)) || second.Attempts != 1 {
		t.Fatalf("slots %s then %+v, want %s then %s", first.Slot, second, qfSlot(base.Add(-2*time.Hour)), qfSlot(base.Add(-time.Hour)))
	}
	fx.consumedBy("the later row", lateID, second.ID)
	got = fx.summaries(fx.channel)
	if len(got) != 2 {
		t.Fatalf("calls to the owner's DM = %+v, want two summaries", fx.world.to(fx.channel))
	}
	qfWantLines(t, got[1], []string{qfLabelC}, []string{qfLabelA, qfLabelB})
}

// TestQuietFlushFinalSlotIsNotFlushedAgainLiveDB: a second flush attempt for a slot that already
// posted posts nothing; the row that arrived for it waits for the next window's slot and goes out
// with it, once.
func TestQuietFlushFinalSlotIsNotFlushedAgainLiveDB(t *testing.T) {
	fx := newQfFx(t)
	base := fx.dbNow()
	a := fx.deferRow("quiet", qfKindA, base.Add(-2*time.Hour))

	p1 := fx.start()
	first := fx.waitSend(0, "posted")
	p1.stop()
	fx.consumedBy("row a", a, first.ID)

	// Same window end, so the same slot: the second attempt.
	e := fx.deferRow("quiet", qfKindD, base.Add(-2*time.Hour))
	p2 := fx.start()
	p2.waitTick()
	if p2.st.selectedOwner(fx.owner) {
		t.Fatal("the posted slot was selected for a second flush")
	}
	if got := len(fx.world.to(fx.channel)); got != 1 {
		t.Fatalf("calls to the owner's DM = %d, want 1", got)
	}
	if s := fx.onlySend(); s.ID != first.ID || s.State != "posted" || s.Attempts != 1 {
		t.Fatalf("the posted claim changed: %+v", s)
	}
	fx.untouched("the row that arrived after the post", e)
	p2.stop() // one live notifier at a time: p2 must not recover the next slot's claim as ambiguous

	// The next window ends: its slot carries e too, in one summary.
	f := fx.deferRow("quiet", qfKindC, base.Add(-time.Hour))
	fx.start()
	second := fx.waitSend(1, "posted")
	fx.consumedBy("row e", e, second.ID)
	fx.consumedBy("row f", f, second.ID)
	got := fx.summaries(fx.channel)
	if len(got) != 2 {
		t.Fatalf("calls to the owner's DM = %+v, want two summaries", fx.world.to(fx.channel))
	}
	qfWantLines(t, got[1], []string{qfLabelD, qfLabelC}, []string{qfLabelA})
}

// --- (5) the destination changes before the send

// TestQuietFlushDestinationChangeBeforeTheSendMakesNoPostLiveDB: the owner relinks Slack accounts
// after the claim moved to `sending` and before the call. The verifier sees another DM, no request
// is made, the claim ends failed_definite with its rows released and a failure stamped, and the
// next process posts once to the new DM only.
func TestQuietFlushDestinationChangeBeforeTheSendMakesNoPostLiveDB(t *testing.T) {
	fx := newQfFx(t)
	base := fx.dbNow()
	a := fx.deferRow("quiet", qfKindA, base.Add(-2*time.Hour))
	b := fx.deferRow("quiet", qfKindB, base.Add(-time.Hour))
	newID := "UNEW" + strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", ""))[:8]
	newChannel := qfDM(newID)

	var (
		mu        sync.Mutex
		relinkErr error
	)
	p1 := fx.start(func(p *qfProc) {
		p.st.afterStart = func() {
			// The owner's relink as production writes it: the override write drops the confirmation, and
			// the Confirm press on the link DM confirms the new id. No writer leaves the new id confirmed
			// without the second step, and none changes the id without the first.
			err := func() error {
				ctx := context.Background()
				if _, err := fx.q.SetUserSlackOverride(ctx, store.SetUserSlackOverrideParams{
					SlackMemberID: pgconv.Text(newID), SlackResolvedID: pgconv.Text(newID), ID: fx.owner,
				}); err != nil {
					return fmt.Errorf("set the override: %w", err)
				}
				if n, err := fx.q.ConfirmUserSlackLink(ctx, pgconv.Text(newID)); err != nil || n != 1 {
					return fmt.Errorf("confirm the new link: %d rows, %v", n, err)
				}
				return nil
			}()
			mu.Lock()
			relinkErr = err
			mu.Unlock()
		}
	})
	failed := fx.waitSettled(0)
	mu.Lock()
	err := relinkErr
	mu.Unlock()
	if err != nil {
		t.Fatalf("relink: %v", err)
	}
	if failed.State != "failed_definite" || failed.Attempts != 1 {
		t.Fatalf("claim %+v, want failed_definite at attempt 1", failed)
	}
	if n := len(fx.world.to(fx.channel)) + len(fx.world.to(newChannel)); n != 0 {
		t.Fatalf("%d Slack calls were made although the destination changed before the send", n)
	}
	for name, id := range map[string]uuid.UUID{"row a": a, "row b": b} {
		it := fx.item(id)
		if it.Claim.Valid || it.Consumed || it.Attempts != 1 || !it.LastFailed.Valid {
			t.Fatalf("%s after the refused send is %+v, want released, unconsumed and one failure stamped", name, it)
		}
	}
	p1.stop()

	fx.start()
	second := fx.waitSend(0, "posted")
	if second.ID != failed.ID || second.Attempts != 2 {
		t.Fatalf("the retry is %+v, want the same slot at attempt 2", second)
	}
	if n := len(fx.world.to(fx.channel)); n != 0 {
		t.Fatalf("%d calls reached the old DM", n)
	}
	got := fx.summaries(newChannel)
	if len(got) != 1 || len(fx.world.to(newChannel)) != 1 {
		t.Fatalf("calls to the new DM = %+v, want exactly one summary", fx.world.to(newChannel))
	}
	qfWantLines(t, got[0], []string{qfLabelA, qfLabelB}, nil)
	fx.consumedBy("row a", a, second.ID)
	fx.consumedBy("row b", b, second.ID)
}

// --- (6) the claim moves before the send

// TestQuietFlushClaimResolvedBeforeTheSendMakesNoPostLiveDB: another API process starts and resolves
// this one's in-flight claim between its claim and the commit to sending (a stale sender's claim is
// failed_definite, its rows released). MarkSlackSendStarted then changes no row, and the summary is
// not posted: a second summary for the slot would follow the next process's re-claim. That process
// posts once, at attempt 2.
func TestQuietFlushClaimResolvedBeforeTheSendMakesNoPostLiveDB(t *testing.T) {
	fx := newQfFx(t)
	base := fx.dbNow()
	a := fx.deferRow("quiet", qfKindA, base.Add(-2*time.Hour))
	b := fx.deferRow("quiet", qfKindB, base.Add(-time.Hour))

	var (
		mu         sync.Mutex
		recovered  store.RecoverSlackSendsRow
		recoverErr error
		once       sync.Once
	)
	p1 := fx.start(func(p *qfProc) {
		p.st.beforeStart = func() {
			once.Do(func() {
				// A newer process (another boot id) recovers what no live sender holds.
				r, err := fx.q.RecoverSlackSends(context.Background(), store.RecoverSlackSendsParams{Boot: uuid.New(), StaleSecs: 600})
				mu.Lock()
				recovered, recoverErr = r, err
				mu.Unlock()
			})
		}
	})
	// Either outcome ends the attempt: a Slack call (the defect) or the abort the process logs.
	fx.waitFor("the send to be abandoned or posted", func() bool {
		return len(fx.world.to(fx.channel)) > 0 || strings.Contains(fx.log.String(), "moved before its send")
	})
	mu.Lock()
	r, err := recovered, recoverErr
	mu.Unlock()
	if err != nil || r.FailedDefinite != 1 {
		t.Fatalf("the other process's recovery = %+v, %v, want one failed_definite claim", r, err)
	}
	if calls := fx.world.to(fx.channel); len(calls) != 0 {
		t.Fatalf("the summary was posted although its claim had been resolved before the send: %+v", calls)
	}
	claim := fx.onlySend()
	if claim.State != "failed_definite" || claim.Attempts != 1 {
		t.Fatalf("claim %+v, want failed_definite at attempt 1", claim)
	}
	fx.untouched("row a", a)
	fx.untouched("row b", b)
	p1.stop()

	fx.start()
	posted := fx.waitSend(0, "posted")
	if posted.ID != claim.ID || posted.Attempts != 2 {
		t.Fatalf("the retry is %+v, want the same slot at attempt 2", posted)
	}
	got := fx.summaries(fx.channel)
	if len(got) != 1 || len(fx.world.to(fx.channel)) != 1 {
		t.Fatalf("calls to the owner's DM = %+v, want exactly one summary", fx.world.to(fx.channel))
	}
	qfWantLines(t, got[0], []string{qfLabelA, qfLabelB}, nil)
	fx.consumedBy("row a", a, posted.ID)
	fx.consumedBy("row b", b, posted.ID)
}

// --- (c) decisions

const (
	qfPlanFallback = "Plan ready for review"
	qfCardFallback = "Plan ready for review in uzi"
)

type qfGate struct {
	run      uuid.UUID
	decision uuid.UUID
}

// seedGate seeds a run awaiting approval at revision rev with its plan, its repo, the owner's Slack
// anchor (no gate card yet) and the pending decision row a quiet window deferred.
func (fx *qfFx) seedGate(rev int64, windowEnd time.Time) qfGate {
	fx.t.Helper()
	ctx := context.Background()
	connID, repoID, runID := uuid.New(), uuid.New(), uuid.New()
	cliMustExec(fx.t, fx.pool, `INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
		VALUES ($1, $2, 'gitlab', 'https://forge.e2e', 'bot', 1, $3)`, connID, fx.owner, []byte{0x1})
	cliMustExec(fx.t, fx.pool, `INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled)
		VALUES ($1, $2, 1, 'g/r', 'https://forge.e2e/g/r', 'main', true)`, repoID, connID)
	cliMustExec(fx.t, fx.pool, `INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, kind, gate_revision, plan_md)
		VALUES ($1, $2, $3, 42, 'Cache the plan', 'desc', 'awaiting_approval', 'issue', $4, $5)`, runID, fx.owner, repoID, rev, "1. Add the cache\n2. Test it")
	cliMustExec(fx.t, fx.pool, `INSERT INTO run_messages (run_id, seq, kind, payload) VALUES ($1, 1, 'plan', $2)`, runID, []byte(`{"plan_md":"1. Add the cache"}`))
	cliMustExec(fx.t, fx.pool, `INSERT INTO slack_run_messages (run_id, channel_id, root_ts, updated_at) VALUES ($1, $2, '1.root', now())`, runID, fx.channel)
	row, err := fx.q.DeferSlackItem(ctx, store.DeferSlackItemParams{
		UserID: fx.owner, RunID: pgtype.UUID{Bytes: runID, Valid: true}, Class: "decision", ItemKey: fmt.Sprintf("gate:%s:%d", runID, rev),
		Route: "quiet", Kind: "gate", WindowEnd: pgtype.Timestamptz{Time: windowEnd, Valid: true},
	})
	if err != nil {
		fx.t.Fatalf("defer the gate decision: %v", err)
	}
	return qfGate{run: runID, decision: row.ID}
}

// anchor reads the run's gate card as the anchor records it.
func (fx *qfFx) anchor(run uuid.UUID) (ts, state pgtype.Text, revision pgtype.Int8) {
	fx.t.Helper()
	err := fx.pool.QueryRow(context.Background(), `SELECT gate_ts, gate_state, gate_revision FROM slack_run_messages WHERE run_id = $1`, run).Scan(&ts, &state, &revision)
	if err != nil {
		fx.t.Fatalf("read the anchor: %v", err)
	}
	return ts, state, revision
}

// TestQuietFlushDeferredGateIsRepostedAndAnchoredLiveDB: a gate deferred in a window is re-posted
// at the flush through the gate path (the plan, then its card), its row becomes anchored, and the
// summary that follows lists it without claiming it still waits.
func TestQuietFlushDeferredGateIsRepostedAndAnchoredLiveDB(t *testing.T) {
	fx := newQfFx(t)
	base := fx.dbNow()
	g := fx.seedGate(2, base.Add(-time.Hour))

	fx.start()
	sent := fx.waitSend(0, "posted")

	calls := fx.world.to(fx.channel)
	var order []string
	for _, c := range calls {
		order = append(order, c.method+":"+c.fallback)
	}
	if want := []string{"blocks:" + qfPlanFallback, "blocks:" + qfCardFallback, "scheduled:While you were away"}; !slices.Equal(order, want) {
		t.Fatalf("calls to the owner's DM = %v, want the plan, its card, then the summary: %v", order, want)
	}
	if calls[0].thread != "1.root" || calls[1].thread != "1.root" {
		t.Fatalf("the plan and the card went to threads %q and %q, want the run's root", calls[0].thread, calls[1].thread)
	}
	ts, state, revision := fx.anchor(g.run)
	if !ts.Valid || ts.String != calls[1].ts || state.String != "open" || !revision.Valid || revision.Int64 != 2 {
		t.Fatalf("the anchor shows gate %v %v revision %v, want the posted card %q open at revision 2", ts, state, revision, calls[1].ts)
	}
	it := fx.item(g.decision)
	if it.State.String != "anchored" || !it.Consumed || it.Attempts != 0 || it.LastFailed.Valid || !it.Summarized.Valid {
		t.Fatalf("the decision row is %+v, want anchored, consumed, summarized and no failure", it)
	}
	if sent.Attempts != 1 {
		t.Fatalf("claim %+v", sent)
	}
	qfWantLines(t, calls[2], []string{"Plan ready", "g/r#42", "Cache the plan"}, []string{"waiting"})
}

// TestQuietFlushFailedCardPostStaysPendingUntilTheRetryPostsItLiveDB: a card post that fails
// leaves the decision pending with the failure recorded; the summary does not wait for it and lists
// it as "waiting, posting failed"; after the failure's backoff a later process's retry pass posts
// it and anchors it, with no second summary.
func TestQuietFlushFailedCardPostStaysPendingUntilTheRetryPostsItLiveDB(t *testing.T) {
	fx := newQfFx(t)
	base := fx.dbNow()
	g := fx.seedGate(2, base.Add(-time.Hour))

	p1 := fx.start(func(p *qfProc) {
		p.poster.onBlocks = func(c qfCall) error {
			if c.fallback == qfCardFallback {
				return errors.New("channel_not_found")
			}
			return nil
		}
	})
	first := fx.waitSend(0, "posted")
	it := fx.item(g.decision)
	if it.State.String != "pending" || it.Consumed || it.Attempts != 1 || !it.LastFailed.Valid || !it.Summarized.Valid {
		t.Fatalf("after the failed card the decision row is %+v, want pending, one failure recorded, listed by the summary", it)
	}
	calls := fx.world.to(fx.channel)
	var order []string
	for _, c := range calls {
		order = append(order, c.method+":"+c.fallback)
	}
	if want := []string{"blocks:" + qfPlanFallback, "blocks:" + qfCardFallback, "scheduled:While you were away"}; !slices.Equal(order, want) {
		t.Fatalf("calls to the owner's DM = %v, want %v", order, want)
	}
	if calls[1].err == nil {
		t.Fatal("the card post was meant to fail")
	}
	qfWantLines(t, calls[2], []string{"Plan ready", "waiting, posting failed"}, nil)
	if ts, _, _ := fx.anchor(g.run); ts.Valid {
		t.Fatalf("the anchor shows a gate card %q although no card was posted", ts.String)
	}
	p1.stop()

	// The failure's backoff is wall time: age it, then a restarted process runs the retry pass.
	cliMustExec(t, fx.pool, `UPDATE slack_deferred_items SET last_failed_at = now() - interval '10 minutes' WHERE id = $1`, g.decision)
	p2 := fx.start()
	fx.waitFor("the retry to anchor the card", func() bool { return fx.item(g.decision).State.String == "anchored" })
	p2.waitTick()
	after := fx.world.to(fx.channel)
	var cardsOK int
	var okTS string
	for _, c := range after {
		if c.method == "blocks" && c.fallback == qfCardFallback && c.err == nil {
			cardsOK++
			okTS = c.ts
		}
	}
	if cardsOK != 1 || len(qfOf(after, "scheduled")) != 1 {
		t.Fatalf("calls to the owner's DM = %+v, want one successful card and still one summary", after)
	}
	if ts, state, revision := fx.anchor(g.run); ts.String != okTS || state.String != "open" || revision.Int64 != 2 {
		t.Fatalf("the anchor shows gate %q %q revision %v, want the retried card %q", ts.String, state.String, revision, okTS)
	}
	if s := fx.onlySend(); s.ID != first.ID {
		t.Fatalf("a second claim appeared: %+v", fx.sends())
	}
	if it := fx.item(g.decision); !it.Consumed {
		t.Fatalf("the anchored decision row is not consumed: %+v", it)
	}
	if p2.st.selectedOwner(fx.owner) {
		t.Fatal("the owner was selected for a flush: the decision had been summarized already")
	}
}
