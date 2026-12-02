package workersvc

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/pushbroker"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Unit coverage (no database) of the reject fan-out replay pass and the Slack-triggered replay
// (#4868): their deadlines, the single-flight guard, the Slack hook's context, and the judge outcome
// classifier the replay's finish rule depends on.

// rfPassStore is a fakeStore whose reject fan-out reads are scriptable.
type rfPassStore struct {
	*fakeStore
	listCalls atomic.Int32
	list      func(ctx context.Context, lim int32) ([]store.ListDueServerSideRejectFanOutsRow, error)
	start     func(ctx context.Context, arg store.StartRejectFanOutAttemptParams) (store.StartRejectFanOutAttemptRow, error)
	startRuns atomic.Int32
	finish    func(ctx context.Context, id uuid.UUID) (int64, error)
	retention func(ctx context.Context)
	decided   func() (bool, error)
}

func (s *rfPassStore) ListDueServerSideRejectFanOuts(ctx context.Context, lim int32) ([]store.ListDueServerSideRejectFanOutsRow, error) {
	s.listCalls.Add(1)
	if s.list == nil {
		return nil, nil
	}
	return s.list(ctx, lim)
}

func (s *rfPassStore) StartRejectFanOutAttempt(ctx context.Context, arg store.StartRejectFanOutAttemptParams) (store.StartRejectFanOutAttemptRow, error) {
	s.startRuns.Add(1)
	if s.start != nil {
		return s.start(ctx, arg)
	}
	return store.StartRejectFanOutAttemptRow{BroadcastClaimedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true}, Attempts: 1}, nil
}

func (s *rfPassStore) FinishRejectFanOut(ctx context.Context, id uuid.UUID) (int64, error) {
	if s.finish != nil {
		return s.finish(ctx, id)
	}
	return 1, nil
}

func (s *rfPassStore) InsertCheckpointRetentionIfHeld(ctx context.Context, _ store.InsertCheckpointRetentionIfHeldParams) (int64, error) {
	if s.retention != nil {
		s.retention(ctx)
	}
	return 1, nil // a hold is open: the record is retained and nothing else runs
}

func (s *rfPassStore) TargetHasJudgeRunOrSkip(ctx context.Context, id uuid.UUID) (bool, error) {
	if s.decided != nil {
		return s.decided()
	}
	return s.fakeStore.TargetHasJudgeRunOrSkip(ctx, id)
}

func newRfPassStore() *rfPassStore {
	fs := &fakeStore{userByID: store.User{JudgeEnabled: true}, anthropic: []byte("sealed-token-bytes")}
	fs.runByIDPlain = store.Run{
		ID: uuid.New(), UserID: uuid.New(), Kind: "issue", Status: "failed", IssueIid: pgtype.Int8{Int64: 7, Valid: true},
		Harness: string(HarnessClaude),
	}
	return &rfPassStore{fakeStore: fs}
}

func rfPassRows(n int) []store.ListDueServerSideRejectFanOutsRow {
	rows := make([]store.ListDueServerSideRejectFanOutsRow, n)
	for i := range rows {
		rows[i] = store.ListDueServerSideRejectFanOutsRow{RunID: uuid.New(), CreatedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true}, Attempts: 1}
	}
	return rows
}

// shrinkRejectReplay sets the pass budget and item timeout for one test.
func shrinkRejectReplay(t *testing.T, budget, item time.Duration) {
	t.Helper()
	oldB, oldI := rejectReplayPassBudget, rejectReplayItemTimeout
	rejectReplayPassBudget, rejectReplayItemTimeout = budget, item
	t.Cleanup(func() { rejectReplayPassBudget, rejectReplayItemTimeout = oldB, oldI })
}

// waitReplayIdle waits (bounded) for a pass body to end and clear the single-flight guard.
func waitReplayIdle(t *testing.T, s *Service) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for s.rejectReplayRunning.Load() {
		if time.Now().After(deadline) {
			t.Fatal("the pass body never ended")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestReplayRejectFanOutsPassDeadlines(t *testing.T) {
	t.Run("the body's deadline is the one computed before dispatch", func(t *testing.T) {
		shrinkRejectReplay(t, 2*time.Second, time.Second)
		st := newRfPassStore()
		var got time.Time
		st.list = func(ctx context.Context, _ int32) ([]store.ListDueServerSideRejectFanOutsRow, error) {
			got, _ = ctx.Deadline()
			return nil, nil
		}
		svc := New(st, newBox(t), testParams())
		before := time.Now()
		n, err := svc.ReplayRejectFanOutsPass(context.Background())
		after := time.Now()
		if n != 0 || err != nil {
			t.Fatalf("pass = %d, %v", n, err)
		}
		if got.IsZero() || got.Before(before.Add(rejectReplayPassBudget)) || got.After(after.Add(rejectReplayPassBudget)) {
			t.Fatalf("list deadline = %v, want within [%v, %v]", got, before.Add(rejectReplayPassBudget), after.Add(rejectReplayPassBudget))
		}
	})

	t.Run("the deadline is fixed before dispatch, not when the body goroutine starts", func(t *testing.T) {
		shrinkRejectReplay(t, 2*time.Second, time.Second)
		st := newRfPassStore()
		var got time.Time
		st.list = func(ctx context.Context, _ int32) ([]store.ListDueServerSideRejectFanOutsRow, error) {
			got, _ = ctx.Deadline()
			return nil, nil
		}
		svc := New(st, newBox(t), testParams())
		svc.rejectReplayPassGoStartHook = func() { time.Sleep(100 * time.Millisecond) }
		callStart := time.Now()
		if n, err := svc.ReplayRejectFanOutsPass(context.Background()); n != 0 || err != nil {
			t.Fatalf("pass = %d, %v", n, err)
		}
		if got.IsZero() {
			t.Fatal("the list never ran")
		}
		if limit := callStart.Add(rejectReplayPassBudget + 20*time.Millisecond); got.After(limit) {
			t.Fatalf("list deadline is %v past the budget, want within 20ms (computed inside the goroutine?)",
				got.Sub(callStart.Add(rejectReplayPassBudget)))
		}
	})

	t.Run("an item is capped by the item timeout and by the pass deadline", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			budget, item time.Duration
			wantWithin   time.Duration
		}{
			{"item shorter than the budget", 5 * time.Second, 150 * time.Millisecond, 150 * time.Millisecond},
			{"budget shorter than the item", 300 * time.Millisecond, 5 * time.Second, 300 * time.Millisecond},
		} {
			t.Run(tc.name, func(t *testing.T) {
				shrinkRejectReplay(t, tc.budget, tc.item)
				st := newRfPassStore()
				st.list = func(context.Context, int32) ([]store.ListDueServerSideRejectFanOutsRow, error) {
					return rfPassRows(1), nil
				}
				var got time.Time
				var arg store.StartRejectFanOutAttemptParams
				st.start = func(ctx context.Context, a store.StartRejectFanOutAttemptParams) (store.StartRejectFanOutAttemptRow, error) {
					got, _ = ctx.Deadline()
					arg = a
					return store.StartRejectFanOutAttemptRow{}, pgx.ErrNoRows
				}
				svc := New(st, newBox(t), testParams())
				before := time.Now()
				if _, err := svc.ReplayRejectFanOutsPass(context.Background()); err != nil {
					t.Fatal(err)
				}
				waitReplayIdle(t, svc)
				if arg.Force {
					t.Fatalf("the sweeper pass must attempt due-only (Force false): %+v", arg)
				}
				if got.IsZero() || got.After(before.Add(tc.wantWithin+100*time.Millisecond)) || got.Before(before.Add(tc.wantWithin-100*time.Millisecond)) {
					t.Fatalf("item deadline in %v, want about %v", got.Sub(before), tc.wantWithin)
				}
			})
		}
	})

	t.Run("the retention bookkeeping carries the item deadline, not a fresh 10s window", func(t *testing.T) {
		shrinkRejectReplay(t, 400*time.Millisecond, 300*time.Millisecond)
		st := newRfPassStore()
		st.list = func(context.Context, int32) ([]store.ListDueServerSideRejectFanOutsRow, error) {
			return rfPassRows(1), nil
		}
		var got time.Time
		st.retention = func(ctx context.Context) { got, _ = ctx.Deadline() }
		svc := New(st, newBox(t), testParams())
		svc.SetRetentionLockPool((*pgxpool.Pool)(nil)) // wired, never touched: the insert reports a hold
		svc.SetForgeBaseURLAllowed(func(string) bool { return true })
		svc.SetBackground(func(fn func()) { fn() })
		svc.SetDeleteCheckpointFn(func(context.Context, pushbroker.DeleteOptions) error { return nil })
		before := time.Now()
		n, err := svc.ReplayRejectFanOutsPass(context.Background())
		if err != nil || n != 1 {
			t.Fatalf("pass = %d, %v, want 1 finished", n, err)
		}
		if got.IsZero() {
			t.Fatal("the retention insert never ran")
		}
		if limit := before.Add(rejectReplayItemTimeout + 100*time.Millisecond); got.After(limit) {
			t.Fatalf("retention bookkeeping deadline in %v, want by the item deadline (%v); retentionRecordTimeout is %v",
				got.Sub(before), rejectReplayItemTimeout, retentionRecordTimeout)
		}
	})
}

// The pass body clears its running flag before it reports, so a caller that returns on the result
// and runs the next pass is never skipped.
func TestReplayRejectFanOutsPassClearsFlagBeforeReporting(t *testing.T) {
	st := newRfPassStore()
	st.list = func(context.Context, int32) ([]store.ListDueServerSideRejectFanOutsRow, error) { return nil, nil }
	svc := New(st, newBox(t), testParams())
	var reported, runningAtReport atomic.Int32
	svc.rejectReplayBeforeReportHook = func() {
		reported.Add(1)
		if svc.rejectReplayRunning.Load() {
			runningAtReport.Add(1)
		}
	}
	for i := 0; i < 2; i++ {
		if n, err := svc.ReplayRejectFanOutsPass(context.Background()); n != 0 || err != nil {
			t.Fatalf("pass %d = %d, %v", i, n, err)
		}
	}
	if got := reported.Load(); got != 2 {
		t.Fatalf("bodies reported %d times, want 2 (the back-to-back pass was skipped)", got)
	}
	if got := runningAtReport.Load(); got != 0 {
		t.Fatalf("the running flag was still set at %d reports, want 0", got)
	}
	if got := st.listCalls.Load(); got != 2 {
		t.Fatalf("lists = %d, want 2", got)
	}
}

func TestReplayRejectFanOutsPassIsBounded(t *testing.T) {
	const budget = 300 * time.Millisecond
	const slack = 700 * time.Millisecond

	t.Run("a stalled list ends by the deadline", func(t *testing.T) {
		shrinkRejectReplay(t, budget, time.Second)
		st := newRfPassStore()
		st.list = func(ctx context.Context, _ int32) ([]store.ListDueServerSideRejectFanOutsRow, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		svc := New(st, newBox(t), testParams())
		start := time.Now()
		n, err := svc.ReplayRejectFanOutsPass(context.Background())
		if n != 0 || err != nil {
			t.Fatalf("pass = %d, %v, want 0, nil", n, err)
		}
		if el := time.Since(start); el > budget+slack {
			t.Fatalf("the pass took %v, want about %v", el, budget)
		}
		waitReplayIdle(t, svc)
	})

	t.Run("a list failure before the deadline is the pass error", func(t *testing.T) {
		shrinkRejectReplay(t, 5*time.Second, time.Second)
		st := newRfPassStore()
		boom := errors.New("list failed")
		st.list = func(context.Context, int32) ([]store.ListDueServerSideRejectFanOutsRow, error) { return nil, boom }
		svc := New(st, newBox(t), testParams())
		if _, err := svc.ReplayRejectFanOutsPass(context.Background()); !errors.Is(err, boom) {
			t.Fatalf("pass error = %v, want %v", err, boom)
		}
		waitReplayIdle(t, svc)
	})

	t.Run("a stalled claim ends by the deadline and no later item starts", func(t *testing.T) {
		shrinkRejectReplay(t, budget, 5*time.Second)
		st := newRfPassStore()
		st.list = func(context.Context, int32) ([]store.ListDueServerSideRejectFanOutsRow, error) {
			return rfPassRows(3), nil
		}
		st.start = func(context.Context, store.StartRejectFanOutAttemptParams) (store.StartRejectFanOutAttemptRow, error) {
			return store.StartRejectFanOutAttemptRow{Attempts: 1}, nil // broadcast unclaimed
		}
		svc := New(st, newBox(t), testParams())
		svc.claimRejectFanOutFn = func(ctx context.Context, _ uuid.UUID) (int64, error) {
			<-ctx.Done()
			return 0, ctx.Err()
		}
		start := time.Now()
		n, err := svc.ReplayRejectFanOutsPass(context.Background())
		if n != 0 || err != nil {
			t.Fatalf("pass = %d, %v", n, err)
		}
		if el := time.Since(start); el > budget+slack {
			t.Fatalf("the pass took %v, want about %v", el, budget)
		}
		waitReplayIdle(t, svc)
		if got := st.startRuns.Load(); got != 1 {
			t.Fatalf("attempts started = %d, want 1: no item may start after the deadline", got)
		}
	})

	t.Run("a broadcaster that ignores its context still lets the pass return, and the next tick is skipped", func(t *testing.T) {
		shrinkRejectReplay(t, budget, 5*time.Second)
		st := newRfPassStore()
		st.list = func(context.Context, int32) ([]store.ListDueServerSideRejectFanOutsRow, error) {
			return rfPassRows(1), nil
		}
		st.start = func(context.Context, store.StartRejectFanOutAttemptParams) (store.StartRejectFanOutAttemptRow, error) {
			return store.StartRejectFanOutAttemptRow{Attempts: 1}, nil
		}
		svc := New(st, newBox(t), testParams())
		svc.claimRejectFanOutFn = func(context.Context, uuid.UUID) (int64, error) { return 1, nil }
		release := make(chan struct{})
		entered := make(chan struct{})
		var once sync.Once
		svc.SetBroadcaster(&rfBlockBcast{gateBcast: &gateBcast{}, release: release, entered: entered, once: &once})

		start := time.Now()
		n, err := svc.ReplayRejectFanOutsPass(context.Background())
		if n != 0 || err != nil {
			t.Fatalf("pass = %d, %v", n, err)
		}
		if el := time.Since(start); el > budget+slack {
			t.Fatalf("the pass took %v, want about %v", el, budget)
		}
		select {
		case <-entered:
		default:
			t.Fatal("the broadcaster was never reached")
		}
		lists := st.listCalls.Load()
		skipStart := time.Now()
		if n, err := svc.ReplayRejectFanOutsPass(context.Background()); n != 0 || err != nil {
			t.Fatalf("second pass = %d, %v", n, err)
		}
		if el := time.Since(skipStart); el > 100*time.Millisecond {
			t.Fatalf("the skipped tick took %v", el)
		}
		if got := st.listCalls.Load(); got != lists {
			t.Fatalf("a second body started while the first was running (%d lists, was %d)", got, lists)
		}
		close(release)
		waitReplayIdle(t, svc)
		if _, err := svc.ReplayRejectFanOutsPass(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := st.listCalls.Load(); got != lists+1 {
			t.Fatalf("lists after the body ended = %d, want %d", got, lists+1)
		}
		waitReplayIdle(t, svc)
	})
}

type rfBlockBcast struct {
	*gateBcast
	release <-chan struct{}
	entered chan struct{}
	once    *sync.Once
}

func (b *rfBlockBcast) PublishState(uuid.UUID, string) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
}

// A claim that reports zero rows after the marker was listed unclaimed means another attempt won
// it: this attempt must not publish, must not count itself the claimer, and finishes the marker once
// the judge decision is final.
func TestReplayRejectFanOutClaimLostRace(t *testing.T) {
	st := newRfPassStore()
	st.start = func(context.Context, store.StartRejectFanOutAttemptParams) (store.StartRejectFanOutAttemptRow, error) {
		return store.StartRejectFanOutAttemptRow{Attempts: 1}, nil // broadcast unclaimed
	}
	st.decided = func() (bool, error) { return true, nil } // the judge decision is final
	var finishes atomic.Int32
	st.finish = func(context.Context, uuid.UUID) (int64, error) { finishes.Add(1); return 1, nil }
	svc := New(st, newBox(t), testParams())
	svc.claimRejectFanOutFn = func(context.Context, uuid.UUID) (int64, error) { return 0, nil }
	bc := &gateBcast{}
	svc.SetBroadcaster(bc)
	svc.SetRetentionLockPool((*pgxpool.Pool)(nil))
	svc.SetForgeBaseURLAllowed(func(string) bool { return true })
	svc.SetBackground(func(fn func()) { fn() })
	svc.SetDeleteCheckpointFn(func(context.Context, pushbroker.DeleteOptions) error { return nil })

	res := svc.replayRejectFanOut(context.Background(), uuid.New(), false)
	if !res.started || res.claimedNow || res.published || !res.finished {
		t.Fatalf("replay = %+v, want started, not claimed by this attempt, not published, finished", res)
	}
	bc.mu.Lock()
	published := len(bc.states)
	bc.mu.Unlock()
	if published != 0 || finishes.Load() != 1 {
		t.Fatalf("published = %d finishes = %d, want 0 and 1", published, finishes.Load())
	}
}

// rfFailBeginner is a transaction beginner whose Begin always fails, so the judge skip record's own
// transaction cannot open.
type rfFailBeginner struct{ err error }

func (b rfFailBeginner) Begin(context.Context) (pgx.Tx, error) { return nil, b.err }

// The replay keeps the marker only while the judge decision is transient: a vanished run, a spend
// guard refusal and a judge-skip transaction that cannot open map as below.
// A finish that deletes nothing (a racing replay already did) is not this attempt's finish.
func TestReplayRejectFanOutZeroRowFinishIsNotFinished(t *testing.T) {
	st := newRfPassStore()
	var finishes atomic.Int32
	st.finish = func(context.Context, uuid.UUID) (int64, error) { finishes.Add(1); return 0, nil }
	svc := New(st, newBox(t), testParams())
	svc.SetSettings(fakeSettings{enabled: true})
	svc.SetRetentionLockPool((*pgxpool.Pool)(nil))
	svc.SetForgeBaseURLAllowed(func(string) bool { return true })
	svc.SetBackground(func(fn func()) { fn() })
	svc.SetDeleteCheckpointFn(func(context.Context, pushbroker.DeleteOptions) error { return nil })
	st.runByIDPlainErr = pgx.ErrNoRows // definitive, so finish is reached
	res := svc.replayRejectFanOut(context.Background(), uuid.New(), false)
	if finishes.Load() != 1 || res.finished || res.err != nil {
		t.Fatalf("replay = %+v after %d finish calls, want one call, not finished, no error", res, finishes.Load())
	}
}

func TestReplayRejectFanOutFinishRuleByJudgeOutcome(t *testing.T) {
	for _, tc := range []struct {
		name         string
		setup        func(st *rfPassStore, svc *Service)
		wantJudge    judgeOutcome
		wantFinished bool
	}{
		{"the reload finds no run: definitive, the marker finishes", func(st *rfPassStore, _ *Service) {
			st.runByIDPlainErr = pgx.ErrNoRows
		}, judgeDefinitiveNoop, true},
		{"the reload fails otherwise: transient, the marker stays", func(st *rfPassStore, _ *Service) {
			st.runByIDPlainErr = errors.New("db down")
		}, judgeTransient, false},
		{"a judge cooldown refusal is definitive, the marker finishes", func(st *rfPassStore, svc *Service) {
			svc.SetSettings(fakeSettings{enabled: true, cooldownSeconds: 3600})
			st.lastJudgeAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
		}, judgeDefinitiveNoop, true},
		{"a daily budget refusal is definitive, the marker finishes", func(st *rfPassStore, svc *Service) {
			svc.SetSettings(fakeSettings{enabled: true, dailyBudget: 1})
			st.judgesSince = 1
		}, judgeDefinitiveNoop, true},
		{"a skip record that cannot begin is transient, the marker stays", func(st *rfPassStore, svc *Service) {
			svc.SetSettings(fakeSettings{enabled: true})
			st.createJudgeRunErr = ErrNoAnthropicToken
			svc.SetTxBeginner(rfFailBeginner{err: errors.New("pool exhausted")})
		}, judgeTransient, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newRfPassStore()
			var finishes atomic.Int32
			st.finish = func(context.Context, uuid.UUID) (int64, error) { finishes.Add(1); return 1, nil }
			svc := New(st, newBox(t), testParams())
			svc.SetSettings(fakeSettings{enabled: true})
			svc.SetRetentionLockPool((*pgxpool.Pool)(nil))
			svc.SetForgeBaseURLAllowed(func(string) bool { return true })
			svc.SetBackground(func(fn func()) { fn() })
			svc.SetDeleteCheckpointFn(func(context.Context, pushbroker.DeleteOptions) error { return nil })
			tc.setup(st, svc)
			res := svc.replayRejectFanOut(context.Background(), uuid.New(), false)
			if !res.started || res.judge != tc.wantJudge || res.finished != tc.wantFinished {
				t.Fatalf("replay = %+v, want judge %v finished %v", res, tc.wantJudge, tc.wantFinished)
			}
			wantFinishes := int32(0)
			if tc.wantFinished {
				wantFinishes = 1
			}
			if got := finishes.Load(); got != wantFinishes {
				t.Fatalf("finish calls = %d, want %d", got, wantFinishes)
			}
		})
	}
}

// The Slack reconciler's replay fixes its deadline before the goroutine starts and is detached from
// the caller's cancellation.
func TestStartRejectReplayContext(t *testing.T) {
	t.Run("the item deadline is set before the goroutine runs", func(t *testing.T) {
		shrinkRejectReplay(t, time.Second, 30*time.Millisecond)
		st := newRfPassStore()
		var startErr error
		var arg store.StartRejectFanOutAttemptParams
		st.start = func(ctx context.Context, a store.StartRejectFanOutAttemptParams) (store.StartRejectFanOutAttemptRow, error) {
			startErr, arg = ctx.Err(), a
			return store.StartRejectFanOutAttemptRow{}, pgx.ErrNoRows
		}
		svc := New(st, newBox(t), testParams())
		// The goroutine is held past the item timeout: a deadline taken only when it starts would
		// still be fresh by the time it reaches the store.
		svc.rejectReplayGoStartHook = func() { time.Sleep(150 * time.Millisecond) }
		svc.startRejectReplay(context.Background(), uuid.New())
		svc.rejectReplayWG.Wait()
		if !errors.Is(startErr, context.DeadlineExceeded) {
			t.Fatalf("ctx error at the store = %v, want the deadline fixed before the goroutine started", startErr)
		}
		if !arg.Force {
			t.Fatalf("the Slack-triggered replay must force the due check: %+v", arg)
		}
	})

	t.Run("the caller's cancellation does not reach it, and it never notifies", func(t *testing.T) {
		shrinkRejectReplay(t, time.Second, 5*time.Second)
		st := newRfPassStore()
		var startErr error
		st.start = func(ctx context.Context, _ store.StartRejectFanOutAttemptParams) (store.StartRejectFanOutAttemptRow, error) {
			startErr = ctx.Err()
			return store.StartRejectFanOutAttemptRow{}, pgx.ErrNoRows
		}
		svc := New(st, newBox(t), testParams())
		ev := &rfEvents{}
		svc.SetLifecycle(rfLifecycle{ev: ev})
		ctx, cancel := context.WithCancel(context.Background())
		gate := make(chan struct{})
		svc.rejectReplayGoStartHook = func() { <-gate }
		svc.startRejectReplay(ctx, uuid.New())
		cancel()
		close(gate)
		svc.rejectReplayWG.Wait()
		if startErr != nil {
			t.Fatalf("the replay saw its caller's cancellation: %v", startErr)
		}
		if got := ev.list(); len(got) != 0 {
			t.Fatalf("recovery notified: %v", got)
		}
	})
}

// The replay's finish rule keys on this classification; it must be stable for every branch the fake
// store can drive.
func TestJudgeEnqueueOutcomeClassifier(t *testing.T) {
	pgDup := &pgconn.PgError{Code: "23505"}
	for _, tc := range []struct {
		name  string
		setup func(fs *fakeStore, svc *Service, run *store.Run) (decided func() (bool, error))
		first bool
		want  judgeOutcome
	}{
		{"created", func(*fakeStore, *Service, *store.Run) func() (bool, error) { return nil }, true, judgeEnqueued},
		{"cancelled run", func(_ *fakeStore, _ *Service, r *store.Run) func() (bool, error) {
			r.Status = "cancelled"
			return nil
		}, true, judgeDefinitiveNoop},
		{"non-judgeable kind", func(_ *fakeStore, _ *Service, r *store.Run) func() (bool, error) {
			r.Kind = "judge"
			return nil
		}, true, judgeDefinitiveNoop},
		{"no settings wired", func(_ *fakeStore, s *Service, _ *store.Run) func() (bool, error) {
			s.settings = nil
			return nil
		}, true, judgeDefinitiveNoop},
		{"judge_enabled read fails", func(_ *fakeStore, s *Service, _ *store.Run) func() (bool, error) {
			s.SetSettings(fakeSettings{enabled: true, err: errors.New("settings down")})
			return nil
		}, true, judgeTransient},
		{"judge disabled", func(_ *fakeStore, s *Service, _ *store.Run) func() (bool, error) {
			s.SetSettings(fakeSettings{enabled: false})
			return nil
		}, true, judgeDefinitiveNoop},
		{"owner load fails", func(fs *fakeStore, _ *Service, _ *store.Run) func() (bool, error) {
			fs.userByIDErr = errors.New("db down")
			return nil
		}, true, judgeTransient},
		{"owner opted out", func(fs *fakeStore, _ *Service, _ *store.Run) func() (bool, error) {
			fs.userByID.JudgeEnabled = false
			return nil
		}, true, judgeDefinitiveNoop},
		{"opted-out owner with a failed enforce_all read", func(fs *fakeStore, s *Service, _ *store.Run) func() (bool, error) {
			fs.userByID.JudgeEnabled = false
			s.SetSettings(rfEnforceAllFails{fakeSettings{enabled: true}})
			return nil
		}, true, judgeTransient},
		{"opted-in owner with a failed enforce_all read", func(_ *fakeStore, s *Service, _ *store.Run) func() (bool, error) {
			s.SetSettings(rfEnforceAllFails{fakeSettings{enabled: true}})
			return nil
		}, true, judgeEnqueued},
		{"enforce_all bypasses the opt-in", func(fs *fakeStore, s *Service, _ *store.Run) func() (bool, error) {
			fs.userByID.JudgeEnabled = false
			s.SetSettings(fakeSettings{enabled: true, enforceAll: true})
			return nil
		}, true, judgeEnqueued},
		{"infra fail origin", func(_ *fakeStore, _ *Service, r *store.Run) func() (bool, error) {
			r.Status = "failed"
			r.FailOrigin = pgtype.Text{String: "forge_unreachable", Valid: true}
			return nil
		}, true, judgeDefinitiveNoop},
		{"pre-check: a decision exists", func(*fakeStore, *Service, *store.Run) func() (bool, error) {
			return func() (bool, error) { return true, nil }
		}, true, judgeAlreadyDecided},
		{"pre-check: the read fails", func(*fakeStore, *Service, *store.Run) func() (bool, error) {
			return func() (bool, error) { return false, errors.New("read failed") }
		}, true, judgeTransient},
		{"pre-check is skipped for the fire-once path", func(*fakeStore, *Service, *store.Run) func() (bool, error) {
			return func() (bool, error) { return true, nil }
		}, false, judgeEnqueued},
		{"in-lock check finds a decision", func(*fakeStore, *Service, *store.Run) func() (bool, error) {
			calls := 0
			return func() (bool, error) { calls++; return calls > 1, nil }
		}, true, judgeAlreadyDecided},
		{"in-lock check read fails", func(*fakeStore, *Service, *store.Run) func() (bool, error) {
			calls := 0
			return func() (bool, error) {
				calls++
				if calls > 1 {
					return false, errors.New("read failed")
				}
				return false, nil
			}
		}, true, judgeTransient},
		{"duplicate active judge", func(fs *fakeStore, _ *Service, _ *store.Run) func() (bool, error) {
			fs.createJudgeRunErr = pgDup
			return nil
		}, true, judgeAlreadyDecided},
		{"target gone at create", func(fs *fakeStore, _ *Service, _ *store.Run) func() (bool, error) {
			fs.createJudgeRunErr = pgx.ErrNoRows
			return nil
		}, true, judgeDefinitiveNoop},
		{"consumer gate identity", func(fs *fakeStore, _ *Service, _ *store.Run) func() (bool, error) {
			fs.createJudgeRunErr = ErrTerminalConsumerGateIdentity
			return nil
		}, true, judgeDefinitiveNoop},
		{"consumer gate busy", func(fs *fakeStore, _ *Service, _ *store.Run) func() (bool, error) {
			fs.createJudgeRunErr = ErrTerminalConsumerGateBusy
			return nil
		}, true, judgeTransient},
		{"judge policy changed", func(fs *fakeStore, _ *Service, _ *store.Run) func() (bool, error) {
			fs.createJudgeRunErr = ErrJudgePolicyChanged
			return nil
		}, true, judgeTransient},
		{"generic create failure", func(fs *fakeStore, _ *Service, _ *store.Run) func() (bool, error) {
			fs.createJudgeRunErr = errors.New("insert failed")
			return nil
		}, true, judgeTransient},
		{"credential refusal with no transaction beginner to record the skip", func(fs *fakeStore, _ *Service, _ *store.Run) func() (bool, error) {
			fs.createJudgeRunErr = ErrNoAnthropicToken
			return nil
		}, true, judgeDefinitiveNoop},
		{"create is isolation-refused", func(fs *fakeStore, _ *Service, _ *store.Run) func() (bool, error) {
			fs.createJudgeRunErr = errJudgeCreateIsolation
			return nil
		}, true, judgeDefinitiveNoop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs, svc, run := eligibleFixture(t)
			decided := tc.setup(fs, svc, &run)
			st := &rfPassStore{fakeStore: fs, decided: decided}
			svc.q = st
			if got := svc.judgeEnqueueOutcome(context.Background(), run, tc.first); got != tc.want {
				t.Fatalf("outcome = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestJudgeSkipOutcomeAndCreateFailureClassifiers(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want judgeOutcome
	}{
		{"recorded", nil, judgeSkipRecorded},
		{"definitive refusal", fmt.Errorf("%w: no transaction beginner", errJudgeSkipDefinitive), judgeDefinitiveNoop},
		{"anything else", errors.New("commit failed"), judgeTransient},
		{"context deadline", context.DeadlineExceeded, judgeTransient},
	} {
		if got := judgeSkipOutcome(tc.err); got != tc.want {
			t.Errorf("judgeSkipOutcome(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{ErrTerminalConsumerGateIdentity, true},
		{store.ErrTerminalConsumerGateIsolation, true},
		{pgx.ErrNoRows, true},
		{errProviderCreateRequiresTx, true},
		{errHarnessStoreUnavailable, true},
		{errCodexCreateRequiresTx, true},
		{errHarnessOverflowRequiresTx, true},
		{fmt.Errorf("wrapped: %w", ErrTerminalConsumerGateIdentity), true},
		{ErrTerminalConsumerGateBusy, false},
		{ErrJudgePolicyChanged, false},
		{errors.New("generic"), false},
		{context.DeadlineExceeded, false},
	} {
		if got := judgeCreateDefinitiveFailure(tc.err); got != tc.want {
			t.Errorf("judgeCreateDefinitiveFailure(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
