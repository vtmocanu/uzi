package pushbroker

// How a request's scratch state decides the answer of a brokered call: the I/O-error latch,
// refusals go-git swallowed, and the reconciliation that ends each phase.

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// ErrScratchRefusalUnreported means the request's scratch refused a write (a budget or
// out-of-space refusal) that the library running on it swallowed, so the call's own result
// cannot be trusted. It wraps the refusal itself, so errors.Is still matches
// ErrScratchRequestBudget or ErrScratchExhausted and the caller maps it to busy as for any other
// refusal of that class.
var ErrScratchRefusalUnreported = errors.New("pushbroker: a scratch refusal was not reported by the git library")

// keepsClass reports whether err already has the class the caller branches on, whatever the
// scratch recorded: a context error (so #4223's precedence stands), a budget or out-of-space
// refusal, and the fetched-object cap.
func keepsClass(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrScratchRequestBudget) || errors.Is(err, ErrScratchExhausted) ||
		errors.Is(err, ErrFetchedPackTooLarge)
}

// settle applies what the request recorded to a pre-send outcome. Precedence: a context error,
// a budget or out-of-space refusal and the fetched-object cap are returned unchanged; then a
// refusal go-git swallowed; then the I/O latch, which turns any other error into
// errors.Join(ErrScratchIO, err) and a success into an ErrScratchIO error. replaced reports
// whether out differs from err (a nil err that became an error included). The joined error
// still matches whatever err matched, so a consumer must test ErrScratchIO before any
// definitive sentinel.
func (r *scratchRequest) settle(err error) (out error, replaced bool) {
	if err != nil && keepsClass(err) {
		return err, false
	}
	if ref := r.refusalErr(); ref != nil {
		return fmt.Errorf("%w: %w", ErrScratchRefusalUnreported, ref), true
	}
	if errors.Is(err, ErrScratchIO) {
		return err, false
	}
	if le := r.latchErr(); le != nil {
		if err == nil {
			return fmt.Errorf("%w: %w", ErrScratchIO, le), true
		}
		return errors.Join(ErrScratchIO, err), true
	}
	return err, false
}

// ioFailure adds what a phase's reconciliation reported (a failed walk, or an overrun it found:
// ErrScratchRequestBudget, ErrScratchExhausted) to the error a phase ended with, keeping the
// phase's own error when it already has a class that wins. A definitive error of the phase is
// joined with the cause, so errors.Is matches both and a consumer's scratch-class test, which
// precedes every definitive sentinel, still decides the answer.
func ioFailure(err, cause error) error {
	switch {
	case cause == nil:
		return err
	case err == nil:
		return cause
	case keepsClass(err), errors.Is(err, ErrScratchIO):
		return err
	}
	return errors.Join(cause, err)
}

// testHooks are the per-Scratch seams of this file's callers, for tests only. Production never
// sets one, so the lookups below find nothing.
type testHooks struct {
	// phase runs at the end of a phase, once before the phase's reconciliation (after false) and
	// once after it (after true), so a test can compare what the charge covers with what is on
	// disk at the moment it is least favourable and at the moment it must be settled.
	phase func(r *scratchRequest, phase string, after bool)
	// backwardSeek runs when the fetched-pack install reader is asked to seek to an offset
	// before its position (the parser's delta-resolution phase begins with one).
	backwardSeek func()
}

var testHookTable sync.Map // *Scratch -> *testHooks (copy on write)

func hooksOf(s *Scratch) *testHooks {
	if h, ok := testHookTable.Load(s); ok {
		return h.(*testHooks)
	}
	return nil
}

func updateHooks(s *Scratch, fn func(h *testHooks)) {
	var cur testHooks
	if h := hooksOf(s); h != nil {
		cur = *h
	}
	fn(&cur)
	if cur.phase == nil && cur.backwardSeek == nil {
		testHookTable.Delete(s)
		return
	}
	testHookTable.Store(s, &cur)
}

// endPhase ends a phase of the request: it reconciles the charge to the walked allocation and
// returns what reconcile returned: ErrScratchIO for a failed walk, ErrScratchRequestBudget or
// ErrScratchExhausted for a walk that found the request over a budget. It is called on success
// and error exits alike. A test hook, when set, sees the request just before and just after the
// reconciliation.
func (r *scratchRequest) endPhase(phase string) error {
	h := hooksOf(r.s)
	if h != nil && h.phase != nil {
		h.phase(r, phase, false)
	}
	err := r.reconcile()
	if h != nil && h.phase != nil {
		h.phase(r, phase, true)
	}
	return err
}

// setPhaseHook installs fn for s (nil removes it). Tests only.
func (s *Scratch) setPhaseHook(fn func(r *scratchRequest, phase string, after bool)) {
	updateHooks(s, func(h *testHooks) { h.phase = fn })
}

// setBackwardSeekHook installs fn for s (nil removes it). Tests only.
func (s *Scratch) setBackwardSeekHook(fn func()) {
	updateHooks(s, func(h *testHooks) { h.backwardSeek = fn })
}
