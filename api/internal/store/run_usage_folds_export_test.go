package store

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

// SetBudgetHookForTest replaces the remaining-budget read of the folder's fullBudget; site is
// one of "retry", "fold", "foldEach", "kick", "missingQuery". Like SetWaitHookForTest it must
// be called before any Notify or Pass on f. The hook is consulted only when the ctx has a
// deadline; a ctx without one always counts as having the full budget.
func SetBudgetHookForTest(f *UsageFolder, fn func(ctx context.Context, site string) time.Duration) {
	f.budgetHook = func(ctx context.Context, site budgetSite) time.Duration { return fn(ctx, string(site)) }
}

// SetWaitHookForTest installs a hook called when a materializer call finds the folder-wide
// semaphore busy, before it blocks. Must be called before any Notify or Pass on f.
func SetWaitHookForTest(f *UsageFolder, fn func(ids []uuid.UUID)) { f.waitHook = fn }

// SkippedForTest returns the unexpired TTL-skipped run ids.
func (f *UsageFolder) SkippedForTest() []uuid.UUID { return f.skipList() }

// RetryPendingForTest runs one retryPending over ids with ctx and returns what stays pending.
func (f *UsageFolder) RetryPendingForTest(ctx context.Context, ids []uuid.UUID) ([]uuid.UUID, error) {
	pending := append([]uuid.UUID(nil), ids...)
	_, _, err := f.retryPending(ctx, &pending, len(ids))
	return pending, err
}

// MaterializerSlotsHeldForTest is how many materializer semaphore slots are held right now.
func (f *UsageFolder) MaterializerSlotsHeldForTest() int { return len(f.mat) }

// RetryMissingForTest returns a copy of the missing lane's retry queue.
func (f *UsageFolder) RetryMissingForTest() []uuid.UUID {
	f.passMu.Lock()
	defer f.passMu.Unlock()
	return append([]uuid.UUID(nil), f.retryMissing...)
}

// RetryStaleForTest returns a copy of the stale lane's retry queue.
func (f *UsageFolder) RetryStaleForTest() []uuid.UUID {
	f.passMu.Lock()
	defer f.passMu.Unlock()
	return append([]uuid.UUID(nil), f.retryStale...)
}

// MissingBackoffForTest is the instant the missing lane's query backoff ends (zero: none yet).
func (f *UsageFolder) MissingBackoffForTest() time.Time {
	f.passMu.Lock()
	defer f.passMu.Unlock()
	return f.missingBackoff
}

// MissingCursorForTest is the missing lane's keyset cursor (created_at, id); a year-9999
// created_at means the traversal starts from the newest run again.
func (f *UsageFolder) MissingCursorForTest() (time.Time, uuid.UUID) {
	f.passMu.Lock()
	defer f.passMu.Unlock()
	return f.missingC, f.missingCID
}

// StaleCursorForTest is the stale lane's run_id cursor (uuid.Nil: start of the traversal).
func (f *UsageFolder) StaleCursorForTest() uuid.UUID {
	f.passMu.Lock()
	defer f.passMu.Unlock()
	return f.staleCursor
}

// SetSelectedHookForTest installs a hook called with the lane name and the ids a lane's fresh
// query returned, after every successful query. Must be called before any Notify or Pass on f.
func SetSelectedHookForTest(f *UsageFolder, fn func(lane string, ids []uuid.UUID)) {
	f.selectedHook = fn
}

// Test-only seams for the run_usage fold tests (issue #4700): the generated statement texts
// the plan-property test EXPLAINs verbatim, and the materializer's step hook.
var (
	DeleteRunUsageSQL           = deleteRunUsage
	InsertRunUsageModelFoldsSQL = insertRunUsageModelFolds
)

// StepToken identifies the operation (a materializer call started by a test helper) that a
// token-bound step hook may fire for. It is carried on the operation's ctx (WithStepToken) and
// counts every dispatcher call made with a ctx that carries it, whichever entry then fires.
type StepToken struct{ calls atomic.Int64 }

// NewStepToken mints a fresh token.
func NewStepToken() *StepToken { return &StepToken{} }

// Calls is how many dispatcher calls have carried this token on their ctx.
func (k *StepToken) Calls() int64 { return k.calls.Load() }

type stepTokenKey struct{}

// WithStepToken returns ctx carrying k.
func WithStepToken(ctx context.Context, k *StepToken) context.Context {
	return context.WithValue(ctx, stepTokenKey{}, k)
}

// hookEntry is the single installed step hook. tok nil means a tokenless entry.
type hookEntry struct {
	tok *StepToken
	fn  func(ctx context.Context, step string)
}

var stepEntry atomic.Pointer[hookEntry]

func init() { runUsageFoldStepHook = dispatchStepHook }

// dispatchStepHook is installed once into runUsageFoldStepHook. An entry bound to token T fires
// only for a ctx carrying T; a tokenless entry fires only for a ctx carrying no token; nothing
// else fires, so a parked operation that outlives its test cannot trigger a later test's hook.
func dispatchStepHook(ctx context.Context, step string) {
	tok, _ := ctx.Value(stepTokenKey{}).(*StepToken)
	if tok != nil {
		tok.calls.Add(1)
	}
	e := stepEntry.Load()
	if e == nil || e.fn == nil {
		return
	}
	if e.tok != nil {
		if tok != e.tok {
			return
		}
	} else if tok != nil {
		return
	}
	e.fn(ctx, step)
}

// DispatchStepHookForTest calls the same dispatcher the materializer does.
func DispatchStepHookForTest(ctx context.Context, step string) { dispatchStepHook(ctx, step) }

// StepHookInstalledForTest reports whether any step hook entry is installed.
func StepHookInstalledForTest() bool { return stepEntry.Load() != nil }

func setStepEntry(tok *StepToken, h func(ctx context.Context, step string)) (restore func()) {
	prev := stepEntry.Swap(&hookEntry{tok: tok, fn: h})
	return func() { stepEntry.Store(prev) }
}

// SetRunUsageFoldStepHook installs a tokenless hook (it fires only for a ctx carrying no step
// token) and returns a restore function. Tests using it must not run in parallel with each other.
func SetRunUsageFoldStepHook(h func(ctx context.Context, step string)) (restore func()) {
	return setStepEntry(nil, h)
}

// SetRunUsageFoldStepHookFor installs a hook bound to tok: it fires only for operations whose
// ctx carries tok (WithStepToken).
func SetRunUsageFoldStepHookFor(tok *StepToken, h func(ctx context.Context, step string)) (restore func()) {
	return setStepEntry(tok, h)
}

// PauseJoinTimeout bounds how long a pauseAt cleanup waits for the operations started under its
// token; PauseJoinReport receives a join failure (default: t.Errorf). Tests that provoke a
// timeout on purpose swap both and restore them.
var (
	PauseJoinTimeout = 30 * time.Second
	PauseJoinReport  = func(t *testing.T, err error) { t.Helper(); t.Errorf("pauseAt cleanup: %v", err) }
)
