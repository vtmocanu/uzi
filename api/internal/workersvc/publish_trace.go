package workersvc

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pushbroker"
)

// Publication phase log (issue #4910, D2). Each call of the three publication services (the live
// checkpoint PublishAttested, PublishHeld and PublishTerminal) gets one publishTrace, a fresh
// random publish_id, and logs these events at Info:
//
//	broker publish start    path, publish_id, run_id, repo_id, worker_id, uploaded_bytes
//	broker attempt start    path, publish_id, run_id, attempt, phase
//	broker attempt fetched  path, publish_id, run_id, attempt, phase, fetch_ms, scratch_bytes
//	broker attempt end      path, publish_id, run_id, attempt, phase, duration_ms, result
//	broker publish end      the start fields plus outcome, duration_ms, broker_ms, retention_ms, attempts
//	broker settle start/end run_id, publish_id, and (end) duration_ms
//
// path is live, held or terminal. A broker call is numbered 1, 2 in the order the call makes them:
// the live push is attempt 1 and, after a supersession freed its branch slot, attempt 2 (phase
// push); a held or terminal call prepares its pack (phase prepare, which fetches) and then sends it
// (phase send). outcome is published, already_current, skipped:<reason> or error.
//
// A call the broker's disk scratch refused as busy also logs one "push broker scratch refused the
// request" line (path, run_id, repo_id and a fixed reason; scratch_degraded=true when the accounting
// was degraded), outside the events above (broker_scratch.go). The attempt end's result is
// scratch_busy for that refusal and scratch_io for a disk error.
//
// Each event proves only that its phase was reached. A missing later event is unconfirmed, not a
// failure: nothing is logged on a panic, and the settle runs detached, so its events may follow the
// publish's end. Correlate by publish_id alone.
//
// A log line carries only ids, sizes, durations and fixed tokens. It never carries a credential, a
// URL, a ref's content or an error's text: results and reasons are mapped to the fixed vocabularies
// below, and every token passes logToken, which bounds its characters and length (the mapping, not
// logToken, is what keeps it to the vocabulary). retention_ms is measured on the live path only and
// is 0 on a held or terminal publication.
//
// A nil *publishTrace and a nil *brokerAttempt are inert, so code that builds a checkpointPush
// without a trace logs nothing. A trace is used by one goroutine; the detached settle gets only the
// publish id.

const (
	publishPathLive     = "live"
	publishPathHeld     = "held"
	publishPathTerminal = "terminal"

	publishPhasePush    = "push"
	publishPhasePrepare = "prepare"
	publishPhaseSend    = "send"

	outcomePublished      = "published"
	outcomeAlreadyCurrent = "already_current"
	outcomeError          = "error"
	outcomeSkippedPrefix  = "skipped:"

	// busyReason is the skip reason of a publication refused for want of a resource: a terminal live
	// publish that never got the run's retention lock, or a held or terminal publication the broker's
	// scratch refused (ErrBrokerScratchBusy).
	busyReason = "busy"
)

// publishTrace is the log state of one publication service call.
type publishTrace struct {
	path          string
	id            string
	runID         uuid.UUID
	workerID      uuid.UUID
	repoID        string
	uploadedBytes int

	started   bool
	ended     bool
	startedAt time.Time

	attempts int
	broker   time.Duration
	// retention sums the live path's retention bookkeeping: the slot claim and supersession, the
	// attempt records and the outcome writes. Only the live checkpoint publish opens these spans, so
	// it stays 0 on a held or terminal publication. spanDepth lets spans nest without counting a
	// stretch twice.
	retention  time.Duration
	spanDepth  int
	spanOpened time.Time

	// sent: a send-phase broker call was made, so this call itself wrote to the forge (or tried to).
	sent bool
	// alreadyCurrent: the live push wrote nothing because origin already held the tip.
	alreadyCurrent bool
	// skipReason, when set, replaces the skip reason the call returned (see busyReason).
	skipReason string
}

func newPublishTrace(path string, runID, workerID uuid.UUID, uploadedBytes int) *publishTrace {
	return &publishTrace{path: path, id: uuid.NewString(), runID: runID, workerID: workerID, uploadedBytes: uploadedBytes}
}

// publishID is the id the detached settle carries; empty for a nil trace.
func (t *publishTrace) publishID() string {
	if t == nil {
		return ""
	}
	return t.id
}

func (t *publishTrace) fields() []any {
	return []any{
		"path", t.path, "publish_id", t.id, "run_id", t.runID.String(), "repo_id", t.repoID,
		"worker_id", t.workerID.String(), "uploaded_bytes", t.uploadedBytes,
	}
}

// start logs the admission-complete event. repoID is the run's repository (invalid: none).
func (t *publishTrace) start(repoID pgtype.UUID) {
	if t == nil || t.started {
		return
	}
	t.started, t.startedAt = true, time.Now()
	if repoID.Valid {
		t.repoID = uuid.UUID(repoID.Bytes).String()
	}
	slog.Info("broker publish start", t.fields()...)
}

// end logs the closing event once, with the outcome the service's result maps to. A call that
// returns before start logs nothing.
func (t *publishTrace) end(outcome string) {
	if t == nil || !t.started || t.ended {
		return
	}
	t.ended = true
	slog.Info("broker publish end", append(t.fields(),
		"outcome", outcome, "duration_ms", time.Since(t.startedAt).Milliseconds(),
		"broker_ms", t.broker.Milliseconds(), "retention_ms", t.retention.Milliseconds(), "attempts", t.attempts)...)
}

// retentionSpan opens a span whose elapsed time is added to retention_ms when the returned func is
// called. Spans nest (only the outermost counts) and the func is idempotent, so a helper may open
// its own span inside a caller's.
func (t *publishTrace) retentionSpan() func() {
	if t == nil {
		return func() {}
	}
	if t.spanDepth == 0 {
		t.spanOpened = time.Now()
	}
	t.spanDepth++
	var closed bool
	return func() {
		if closed {
			return
		}
		closed = true
		if t.spanDepth--; t.spanDepth == 0 {
			t.retention += time.Since(t.spanOpened)
		}
	}
}

// noteAlreadyCurrent records that the live push wrote nothing because origin held the tip.
func (t *publishTrace) noteAlreadyCurrent(already bool) {
	if t != nil {
		t.alreadyCurrent = already
	}
}

// noteBusy records that the publish was answered as skipped because the run's retention lock was
// not obtained, which the result itself reports as a plain not_descendant skip.
func (t *publishTrace) noteBusy() {
	if t != nil {
		t.skipReason = busyReason
	}
}

// brokerAttempt is one numbered broker call within a publish.
type brokerAttempt struct {
	t       *publishTrace
	n       int
	phase   string
	started time.Time
}

// brokerCall logs the start of the next broker call. The caller ends it with brokerAttempt.end.
func (t *publishTrace) brokerCall(phase string) *brokerAttempt {
	if t == nil {
		return nil
	}
	t.attempts++
	if phase == publishPhaseSend {
		t.sent = true
	}
	a := &brokerAttempt{t: t, n: t.attempts, phase: phase, started: time.Now()}
	slog.Info("broker attempt start", a.fields()...)
	return a
}

func (a *brokerAttempt) fields() []any {
	return []any{"path", a.t.path, "publish_id", a.t.id, "run_id", a.t.runID.String(), "attempt", a.n, "phase", a.phase}
}

// onFetched is the pushbroker OnFetched hook of this call (nil, so inert, for a nil attempt).
func (a *brokerAttempt) onFetched() func(pushbroker.FetchReport) {
	if a == nil {
		return nil
	}
	return func(r pushbroker.FetchReport) {
		slog.Info("broker attempt fetched", append(a.fields(),
			"fetch_ms", r.Duration.Milliseconds(), "scratch_bytes", r.ScratchBytes)...)
	}
}

// end logs the call's end with a fixed result token and adds its time to broker_ms.
func (a *brokerAttempt) end(result string) {
	if a == nil {
		return
	}
	elapsed := time.Since(a.started)
	a.t.broker += elapsed
	slog.Info("broker attempt end", append(a.fields(), "duration_ms", elapsed.Milliseconds(), "result", logToken(result))...)
}

// brokerErrClass maps a broker error to a fixed result token. Never the error's text. The scratch
// classes come first (busy, then I/O): a disk error is joined with the error the broker would
// otherwise have returned, so a definitive sentinel tested first would log a transient fault as a
// definitive refusal (broker_scratch.go).
func brokerErrClass(err error) string {
	switch {
	case err == nil:
		return "ok"
	case brokerScratchClassOf(err) == brokerScratchBusy:
		return "scratch_busy"
	case brokerScratchClassOf(err) == brokerScratchIO:
		return "scratch_io"
	case errors.Is(err, pushbroker.ErrNotDescendant):
		return "not_descendant"
	case errors.Is(err, pushbroker.ErrWorkflowScopeRejected):
		return "workflow_scope"
	case errors.Is(err, pushbroker.ErrCIConfigGuard):
		return "ci_config_guard"
	case errors.Is(err, pushbroker.ErrTipMissing):
		return "tip_missing"
	case errors.Is(err, pushbroker.ErrPackTooLarge):
		return "pack_too_large"
	case errors.Is(err, pushbroker.ErrPackInvalid), errors.Is(err, pushbroker.ErrInvalidRef):
		return "pack_invalid"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	return "error"
}

// brokerPushResult is the result token of a live broker push.
func brokerPushResult(res pushbroker.Result, err error) string {
	if err == nil && res.AlreadyCurrent {
		return outcomeAlreadyCurrent
	}
	return brokerErrClass(err)
}

// logToken limits an outcome or reason to a short character set (lowercase letters, digits, "_"
// and "-"; any other byte becomes "_") and a maximum length. It does not check membership in a
// vocabulary: an input outside the services' own fixed tokens still reaches the log line, only
// reshaped. Callers must therefore pass fixed-vocabulary tokens (a constant, or a reason code the
// service produced), never text taken from a request, a forge response or an error.
func logToken(s string) string {
	const maxLen = 48
	b := make([]byte, 0, min(len(s), maxLen))
	for i := 0; i < len(s) && len(b) < maxLen; i++ {
		switch c := s[i]; {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '_', c == '-':
			b = append(b, c)
		default:
			b = append(b, '_')
		}
	}
	return string(b)
}

func skippedOutcome(reason string) string { return outcomeSkippedPrefix + logToken(reason) }

// liveOutcome maps the live checkpoint publish's answer to its end event's outcome token.
func (t *publishTrace) liveOutcome(res PublishResult, err error) string {
	switch {
	case err != nil:
		return outcomeError
	case res.Skipped != "":
		if t != nil && t.skipReason != "" {
			return skippedOutcome(t.skipReason)
		}
		return skippedOutcome(res.Skipped)
	case res.Published && t != nil && t.alreadyCurrent:
		return outcomeAlreadyCurrent
	case res.Published:
		return outcomePublished
	}
	return skippedOutcome("unspecified")
}

// publicationOutcome maps a held or terminal answer to its end event's outcome token. doneState is
// the state that means the ref is at the tip ("created" for a held publication, "published" for a
// terminal one); reason qualifies a state that is not done (a refusal reason, or forge_unavailable).
// A done state this call reached without sending is the ref already being current, and a call that
// sent but did not reach a done state left its outcome unknown, which is the error token.
func (t *publishTrace) publicationOutcome(doneState, state, reason string) string {
	sent := t != nil && t.sent
	switch {
	case state == doneState && sent:
		return outcomePublished
	case state == doneState:
		return outcomeAlreadyCurrent
	case state == "refused" && reason == "":
		return skippedOutcome("refused")
	case reason != "":
		return skippedOutcome(reason)
	case sent:
		return outcomeError
	}
	return skippedOutcome(state)
}

// heldOutcome is the end event's outcome for PublishHeld.
func (t *publishTrace) heldOutcome(res HeldPublishResult, err error) string {
	var refusal *HeldRefusal
	switch {
	case errors.As(err, &refusal):
		return skippedOutcome(refusal.Reason)
	case errors.Is(err, ErrBrokerScratchBusy):
		return skippedOutcome(busyReason)
	case err != nil:
		return outcomeError
	}
	return t.publicationOutcome("created", res.State, res.Reason)
}

// terminalOutcome is the end event's outcome for PublishTerminal.
func (t *publishTrace) terminalOutcome(res TerminalPublishResult, err error) string {
	var refusal *TerminalRefusal
	switch {
	case errors.As(err, &refusal):
		return skippedOutcome(refusal.Reason)
	case errors.Is(err, ErrBrokerScratchBusy):
		return skippedOutcome(busyReason)
	case err != nil:
		return outcomeError
	}
	return t.publicationOutcome("published", res.State, res.Reason)
}
