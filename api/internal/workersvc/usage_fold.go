package workersvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// AppendMessages persists a worker's batched messages (idempotent on
// (run_id, seq)) and advances the run's last_seq high-water mark. The worker
// must own the run.
//
// It is a thin RECORDER around appendMessages (PRD #108 M4): the persistence work
// is unchanged and lives below, and this layer exists only to feed the per-run
// failure streak the health detector and the auto-stop evaluator read. The split
// is what lets the counter see EVERY failure return of a function that has five of
// them, instead of the one a caller happens to remember to instrument.
//
// The recording rules and the reasons they are rules, not defaults, are on each
// arm of the switch; the invariant they all serve is persistfail.go's ownership
// tripwire.
func (s *Service) AppendMessages(ctx context.Context, wkr store.Worker, runID uuid.UUID, msgs []IncomingMessage) error {
	return s.appendAndRecord(ctx, wkr, runID, msgs, nil)
}

// AppendMessagesForClaim is AppendMessages with the caller's claim generation threaded to the
// FENCE (PRD #1247 M5, D3). A CAPABILITY worker stamps its claim_generation on every message
// batch; the fenced InsertRunMessage / UpdateRunLastSeq then persist ONLY while the run is at
// that generation with an unreleased claim, so a message batch from a RELEASED or RECLAIMED old
// flight persists nothing and cannot advance last_seq. A legacy caller may omit generation only
// before reconciliation. The transaction-bound claim guard checks durable reconciliation history
// before any message write. WorkerRunMessages passes the decoded batch generation here.
func (s *Service) AppendMessagesForClaim(ctx context.Context, wkr store.Worker, runID uuid.UUID, msgs []IncomingMessage, claimGen *int64) error {
	return s.appendAndRecord(ctx, wkr, runID, msgs, claimGen)
}

func (s *Service) appendAndRecord(ctx context.Context, wkr store.Worker, runID uuid.UUID, msgs []IncomingMessage, claimGen *int64) error {
	obs, err := s.appendMessages(ctx, wkr, runID, msgs, claimGen)
	s.recordAppendObservation(ctx, wkr, runID, obs, err)
	return err
}

// Recording re-locks after the append transaction (including a failed/aborted one)
// has ended. The observed generation is never replaced with the new locked value.
func (s *Service) recordAppendObservation(ctx context.Context, wkr store.Worker, runID uuid.UUID, obs appendObservation, err error) {
	// Unowned or generation-refused reports grant no authority and are not
	// persistence failures; recording them could build a spurious kill streak.
	if !obs.resolved || errors.Is(err, ErrMissingClaimGeneration) || errors.Is(err, ErrStaleClaim) {
		return
	}
	if s.txBeginner != nil {
		_, run, tx, lockErr := s.beginClaimMutation(ctx, wkr, runID, &obs.generation)
		if lockErr != nil {
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if run.ClaimGeneration != obs.generation || run.ClaimReleasedAt.Valid {
			return
		}
		obs.status = run.Status
	}
	switch {
	case obs.status != "running":
		// NOT RUNNING — checked BEFORE the success arm on purpose, and stated as one
		// rule rather than as a terminal special case: A STREAK IS EVIDENCE ABOUT ONE
		// RUNNING ATTEMPT, so leaving `running` ends that attempt's claim on it.
		//
		// This single arm retires a whole class of defect instead of one path of it:
		//
		//   - TERMINAL. worker_id survives the terminal transition and neither
		//     GetRunOwnedByWorker nor this method filters on status, so a late or
		//     hostile POST would resurrect a streak on a dead run one tick after
		//     eviction — and on the SUCCESS path would keep a terminal run in M5's
		//     comparison set indefinitely for one deduplicated append every few minutes.
		//   - REQUEUED. The evaluator evicts too, but it only ever sees CANDIDATES
		//     (streak >= autoStopStreak and the window elapsed), so a SUB-THRESHOLD
		//     streak crossed a requeue untouched — and kept growing, since this method
		//     went on recording against a queued run. Measured: 12 carried across, then
		//     the fresh attempt killed after 8 new failures, with the entire window leg
		//     satisfied by the DEAD attempt's firstAt. A streak must pass through 12 to
		//     reach 20, so which side of the threshold an OOM lands on is close to a
		//     coin flip; half that population landed here.
		//   - Every OTHER path that resets status without a hook, including Register's
		//     requeue path, which wires no eviction hook and so can never have one.
		//
		// Sweep's two requeue-site evictions and the evaluator's are now belt and
		// braces rather than the mechanism, which is the safer arrangement: this arm
		// needs no candidacy test and no enumeration of the paths.
		//
		// 🔴 AND IT HAS A SECOND EFFECT, WHICH IS DELIBERATE. Sitting above the
		// success arm means recordSuccess fires ONLY for running runs, so this also
		// narrows M5's G4 COMPARISON SET to running runs. Measured, per status:
		//
		//	running            joins lastOK  -> counts as a peer
		//	awaiting_approval  does not      -> does not count
		//	claimed            does not      -> does not count
		//	queued             does not      -> does not count
		//	completed          does not      -> does not count
		//
		// So a run parked at the approval gate that IS successfully persisting
		// messages — alive and doing real work by any ordinary reading — no longer
		// vouches for the write path. That is intended on both counts: it is the
		// fail-safe direction (fewer peers ⇒ fewer kills), and it keeps the earlier
		// hardening's rule intact, that warming the comparison set should cost a live
		// run doing real work rather than a parked or finished one.
		//
		// Written down because the three bullets above are all about STREAKS, and a
		// reader restoring recordSuccess for a parked run would be undoing something
		// deliberate with nothing in the place they would look to say so. Pinned by
		// TestAppendMessagesComparisonSetIsRunningRunsOnly.
		s.persistFail.evict(runID, obs.generation)
	case err == nil:
		s.persistFail.recordSuccess(runID, s.now(), obs.generation)
	default:
		s.persistFail.recordFailure(runID, classifyPersistFail(err), obs.lastSeq, s.now(), obs.generation)
	}
}

// appendObservation is what the recorder needs from one append attempt and cannot
// get from the error alone: whether ownership resolved at all, whether the run was
// already terminal, and the run's message high-water mark AS THIS ATTEMPT SAW IT.
//
// lastSeq is max(runs.last_seq, maxStored) — the PRD's "max(seq) has not advanced"
// evidence. It reads runs.last_seq rather than a SELECT max(seq) FROM run_messages
// because UpdateRunLastSeq is `last_seq = GREATEST(last_seq, @seq)` over maxStored,
// which counts deduplicated rows too, so the column is a faithful high-water mark
// that is already on the row this path holds and costs no extra query.
type appendObservation struct {
	generation int64
	// resolved is true once runOwnedByWorker has returned a run — i.e. once the
	// caller is known to own this run. Nothing may be recorded while it is false.
	resolved bool
	// status is the run's status as this attempt read it. Carried whole rather than
	// as a derived `terminal bool` on purpose: the recorder's rule is "is this run
	// RUNNING", and a boolean named for one of the several non-running cases invites
	// the next reader to treat that case as the rule. One field cannot disagree
	// with itself.
	status  string
	lastSeq int32
}

// NoteOversizeBatch records a 413 against the run's persistence-failure streak.
//
// It exists because a 413 is answered in handler.WorkerRunMessages BEFORE
// AppendMessages is ever called, so an oversize batch is otherwise invisible to
// the recorder. That is not academic: a pre-0.10.1 worker's retry batch GROWS (PRD
// #108 M0 defect 4), so the incident's own long tail rotates 500 → 413 and then
// stays 413 forever. Without this hook, both M4's flag and M5's kill go blind in
// exactly that steady state.
//
// It re-checks ownership ITSELF — the one recording hook not already below
// runOwnedByWorker — because an unowned record is a cross-tenant kill primitive.
// Best-effort: a lookup failure records nothing.
//
// With transactions wired, beginClaimMutation locks the worker and run, then
// reads the reconciliation audit before recording. Legacy tests without a
// transaction beginner retain their ownership lookup.
func (s *Service) NoteOversizeBatch(ctx context.Context, wkr store.Worker, runID uuid.UUID) {
	// No generation can be trusted before the oversized body is decoded. Under
	// the run lock, an audited run therefore refuses this recorder entirely.
	_, run, tx, err := s.beginClaimMutation(ctx, wkr, runID, nil)
	if err != nil {
		return
	}
	if tx != nil {
		defer func() { _ = tx.Rollback(ctx) }()
	}
	// THE SAME RULE AS THE RECORDER'S, and it must stay the same rule. This hook was
	// left on the old terminal-only check when AppendMessages moved to
	// `status != "running"`, so the two recording sites disagreed with each other —
	// one recording on any non-running run, one unless terminal. That is a worse
	// divergence than the `terminal bool` the observation type was changed to avoid,
	// because the boolean at least meant the same thing in both places.
	//
	// It was reachable, and through the case that forced the status narrowing to
	// begin with: /state is a different route and does not wedge, so a run reports
	// its plan and parks at `awaiting_approval` while a pre-0.10.1 batcher keeps
	// re-POSTing its grown batch and takes a 413 each time. Measured: streak 20 built
	// entirely at the gate, `window_seconds=95`, then the human approves and the
	// first sweep after the run returns to `running` kills it — and `oversize` IS a
	// killable class, so nothing downstream stopped it.
	if run.ClaimReleasedAt.Valid {
		return
	}
	if run.Status != "running" {
		s.persistFail.evict(runID, run.ClaimGeneration)
		return
	}
	s.persistFail.recordFailure(runID, persistFailOversize, run.LastSeq, s.now(), run.ClaimGeneration)
}

// appendMessages is AppendMessages' persistence half. It returns the observation
// the recorder needs alongside the error; every early return therefore carries the
// state observed so far.
//
// ONLY the InsertRunMessage error is eligible for the ErrUnstorableMessage (→
// 400) classification, and that narrowness is the point rather than an oversight.
// This function returns store errors from three places — the insert,
// UpdateRunLastSeq and foldRunUsage — and 400 on this route tells the worker
// "this batch is permanently poisoned, stop retrying it". Only the insert's error
// is evidence for that claim. Reporting a failure from elsewhere as the batch's
// fault makes the worker drop messages that were never the problem: data loss
// from a misattributed error. The narrow shape has in-repo precedent in
// handler/secrets.go's constraint-name check, for the same reason.
//
// 🔴 THE ASSUMPTION THIS RESTS ON, AND WHEN IT BREAKS:
//
//	EVERY worker-controlled value that reaches the store on this path does so
//	through the sanitized InsertRunMessage.
//
// If you add a store call here that writes a worker-controlled value, or add such
// a value to one of the two existing calls, THAT VALUE IS NO LONGER COVERED —
// silently. It gets a 500, the worker retries it forever, and this PRD's exact
// wedge reappears in a new location with no signal. Revisit this placement in the
// same change, and extend the audit below rather than assuming it still holds.
//
// The audit as it stands, per non-insert call:
//
//   - UpdateRunLastSeq — takes the run id and an int32 seq. No worker text.
//   - CountRunInitFramesBefore — foldRunUsage's per-frame leg-index READ (PRD
//     #1079). It takes only the run id (a uuid) and an int32 seq (the frame's own
//     seq: worker-supplied in the request body, already validated > 0 in the loop above), and it READS a
//     COUNT rather than writing anything — no worker-controlled text or value
//     reaches the store through it, and a read cannot poison a row. So its error is
//     correctly returned RAW (500): a failure is a genuine server error the worker
//     should retry, never a "batch poisoned" 400. A CLEARED suspect, written out for
//     the same reason as foldRunUsage below — it is the fold's other store call and
//     the check is what keeps this placement defensible.
//   - CountRunLineageRestartsBefore — foldRunUsage's per-frame lineage-index READ
//     (ADR-1562). Identical shape and clearance to CountRunInitFramesBefore above: run
//     id (uuid) + the worker-supplied, validated int32 seq, a COUNT read, no worker-controlled value written
//     and a read cannot poison a row, so its error is returned RAW (500).
//   - foldRunUsage → UpsertRunUsage — every column it writes, checked one by one
//     because "I cannot think of a case" is not the same as "there is no case".
//     Read this as a CLEARED suspect, not a live hazard: it is written out because
//     it is the call that looks most dangerous and the check is what makes the
//     placement defensible, not because it can currently produce these codes.
//     `model` IS worker-controlled (a JSON object key out of the payload), and
//     `session_id` is too (the worker reports it; the runs row only relays it), so
//     BOTH are handled on TWO axes, not one. Byte VALIDITY: sanitation writes
//     through the index in a pass that completes before foldRunUsage iterates msgs,
//     so the model name the fold inserts is already NUL-free — pinned by
//     TestWorkerMessagesUsageFoldSeesSanitizedModelNamesLiveDB, which reddens if
//     that ordering inverts. LENGTH: both are members of run_usage's composite PK,
//     whose btree index entry caps at 2704 bytes, so foldRunUsage caps each with
//     truncateRunes before the upsert (maxUsageSessionRunes) — without which an over-long
//     value raises SQLSTATE 54000, which is NOT in unstorableSQLSTATEs and would
//     wedge the run one sink over (pinned by the UsageFoldCapsOversized*LiveDB
//     tests). `session_id`'s earlier acceptance into the runs row is not evidence
//     here: that column is unindexed `text`, and acceptance there says nothing
//     about indexability inside this composite PK — which is why relaying it is not
//     on its own sufficient. `run_id` is a uuid. The token columns are bigint and
//     take an int64, which always fits. `cost_usd` is numeric(12,6) and numericUSD
//     clamps to that domain (its own comment names 22003 as the poison-loop trigger
//     it exists to prevent). `usage_basis` (ADR-1562) is NOT worker text: the fold
//     resolves it to one of two fixed literals ('per_leg'/'session_cumulative') before
//     the upsert, so no worker string reaches the CHECK-closed column. `lineage_index`
//     is a server-side int32 count (CountRunLineageRestartsBefore), bounded like
//     lineage_epoch, so it always fits and satisfies its >= 0 CHECK.
//   - foldRunUsage → foldUsageTailStamps (issue #2014, ADR-2014 D4/D11) — the estimated
//     tail's leg identity and coverage writes (UpsertRunUsageLegInit, UpsertRunUsageLegCoverage,
//     UpsertRunUsageTailState). A second CLEARED suspect, on the same ground as UpsertRunUsage:
//     it runs AFTER the metered fold; a cap hit never fails the append, but a database error does
//     (500, the worker re-delivers), so it is cleared by validation alone. Every worker-controlled value
//     it reads out of the frame payload is validated BEFORE any write and a bad one is SKIPPED,
//     never an error: `leg_id` must parse as a non-nil UUID; `sdk_session_id` is NUL-stripped,
//     rune-capped (maxUsageIDRunes, matching its CHECK) and must be non-empty; `usage_through`
//     must be an integer in 0..MaxInt32 (its column is int4 with a >= 0 CHECK); `usage_basis`
//     reduces to one boolean. The frame's seq is WORKER-supplied (IncomingMessage.Seq from the request body,
//     validated > 0 above), so leg order (init_seq) is worker-controlled within its own run; the
//     claim generation is the fenced one. The legs cap (maxUsageLegsPerRun) is applied under
//     the per-run advisory lock, which is the FIRST statement of the stamp transaction, so an
//     oversized or hostile stream of distinct leg ids is bounded and sets record_cap_reached
//     instead of growing the table. The write runs in its own transaction; a database error fails the
//     append (a 500, never a 400) and the worker re-delivers, which is safe because every write
//     is idempotent or monotone (run_messages ON CONFLICT DO NOTHING, UpsertRunUsage GREATEST,
//     LegInit COALESCE, LegCoverage GREATEST/OR) and a failed stamp transaction rolls back whole.
//
// A broader wrap was considered and rejected: with the above holding it catches
// nothing extra, while reintroducing exactly the misattribution this narrowness
// exists to prevent.
func (s *Service) appendMessages(ctx context.Context, wkr store.Worker, runID uuid.UUID, msgs []IncomingMessage, claimGen *int64) (appendObservation, error) {
	if s.txBeginner == nil {
		return s.appendMessagesLocked(ctx, wkr, runID, msgs, claimGen, nil)
	}
	child, run, tx, err := s.beginClaimMutationWithUsage(ctx, wkr, runID, claimGen, true)
	if err != nil {
		return appendObservation{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	child.bcast = nil
	child.lifecycle = nil
	var inserted []IncomingMessage
	obs, err := child.appendMessagesLocked(ctx, wkr, runID, msgs, claimGen, &inserted)
	if err != nil {
		return obs, err
	}
	if (run.Kind == runkind.EvalTrial || run.Kind == runkind.EvalGrade) && run.Harness != harnessCodex {
		if stamps := collectUsageStamps(inserted); len(stamps) > 0 {
			if err := applyUsageStampsLocked(ctx, store.New(tx), runID, stamps); err != nil {
				return obs, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return obs, err
	}
	// Usage-tail stamps derive from the committed frames and own their transaction.
	// The child has no transaction beginner, so they cannot nest under the run lock.
	if run.Kind != runkind.EvalTrial && run.Kind != runkind.EvalGrade {
		if err := s.foldUsageTailStamps(ctx, run, msgs); err != nil {
			return obs, err
		}
	}
	if s.bcast != nil {
		now := s.now()
		for _, m := range inserted {
			s.bcast.PublishMessage(runID, m.Seq, m.Kind, m.Agent, m.AgentInstance, m.AgentLabel, []byte(m.Payload), now)
		}
	}
	return obs, nil
}

func (s *Service) appendMessagesLocked(ctx context.Context, wkr store.Worker, runID uuid.UUID, msgs []IncomingMessage, claimGen *int64, committedMessages *[]IncomingMessage) (appendObservation, error) {
	run, err := s.runOwnedByWorker(ctx, runID, wkr)
	if err != nil {
		return appendObservation{}, err
	}
	obs := appendObservation{resolved: true, status: run.Status, lastSeq: run.LastSeq, generation: run.ClaimGeneration}
	if run.Kind == runkind.EvalTrial {
		if claimGen == nil {
			return obs, ErrMissingClaimGeneration
		}
		if committedMessages == nil || *claimGen != run.ClaimGeneration || run.ClaimGeneration < 1 ||
			run.ClaimReleasedAt.Valid || run.StopKind.Valid ||
			(run.Status != "claimed" && run.Status != "running" && run.Status != "limit_wait") {
			return obs, ErrStaleClaim
		}
	}

	// Generation-zero chats retain legacy supplied-mismatch compatibility. Fresh chat claims
	// advance the generation, so honor any supplied generation throughout insertion, stale
	// detection, high-water updates and usage attribution. Omitted chat generations remain
	// compatible with the current chat runner, independently of worker capability flags.
	effectiveClaimGen := claimGen
	if run.Kind == runkind.Chat && run.ClaimGeneration == 0 {
		effectiveClaimGen = nil
	}
	// PRD #1247 M5a-1 rework (auditor fail-open finding): FAIL CLOSED for a CAPABILITY worker. The
	// per-query InsertRunMessage/UpdateRunLastSeq fence engages only when the batch STAMPS a
	// generation, so a worker advertising credential_switch_v1 could bypass it by OMITTING it and
	// persist unfenced. A capability worker MUST stamp its claim_generation, so an omission is
	// refused. An unreconciled legacy run may omit generation; the outer locked claim guard
	// already rejects omission after reconciliation, independently of capability.
	// Checked AFTER ownership resolves so ErrRunNotOwned (a foreign worker) still takes precedence.
	// A CHAT run is exempt via effectiveClaimGen (nil) plus the explicit run.Kind guard.
	if effectiveClaimGen == nil && run.Kind != runkind.Chat && slices.Contains(wkr.ProtocolCapabilities, capability.CredentialSwitchV1) {
		return obs, ErrMissingClaimGeneration
	}
	// Validate the whole batch before persisting any of it: a single invalid
	// message rejects the batch with nothing written, so a [valid, valid, invalid]
	// batch never leaves the first two half-persisted.
	//
	// appendMessages rolls back failed batches when a transaction beginner is wired.
	// Without one, an insert failure can leave earlier messages committed; retries
	// deduplicate those rows by (run_id, seq).
	for i := range msgs {
		m := &msgs[i]
		if m.Seq <= 0 || m.Kind == "" || m.Kind == "cross_check" || len(m.Payload) == 0 || !json.Valid(m.Payload) {
			return obs, ErrInvalidMessage
		}
		// A kind of nothing but NUL escapes passes the emptiness check above — it is
		// non-empty on the wire — and would then strip to "" in the sanitation pass,
		// which `text NOT NULL` accepts happily. Check the POST-STRIP value HERE, in
		// the validation pass, rather than after stripping: an empty kind is exactly
		// what that check exists to reject, and rejecting it here keeps both batch
		// invariants intact — nothing is written, and nothing is logged as laundered.
		// The double stripNUL costs one strings.Count on the fast path.
		if stripped, _ := stripNUL(m.Kind); stripped == "" || stripped == "cross_check" {
			return obs, ErrInvalidMessage
		}
	}
	// SECOND pass for sanitation, separate from validation on purpose. The
	// count-and-log requirement (PRD #108 Risk 3) exists so a future NUL-emitting
	// tool stays visible, and folding it into the loop above would report only up
	// to the first invalid message — the batches most worth understanding are
	// exactly the ones that would go unreported. Split this way, a batch rejected
	// by validation logs nothing (nothing was laundered, because nothing is
	// stored) and a batch that proceeds logs every message it altered.
	//
	// It writes through the index (not a range copy), so the capped and sanitized
	// values are what the insert, the WS broadcast and the usage fold all see —
	// otherwise the stored row and the live frame would disagree, and the fold
	// would still be reading the unstorable bytes.
	for i := range msgs {
		m := &msgs[i]
		var c stripCounts
		// Strictly AFTER the json.Valid check above: the scanner presumes
		// well-formed JSON, and today's invalid-JSON→400 arm must keep answering
		// first.
		m.Payload, c = sanitizePayloadJSON(m.Payload)
		// FOUR text sinks, not three. `kind` is worker-supplied and lands in a bare
		// `text NOT NULL` column whose vocabulary lives in a COMMENT with no CHECK
		// constraint (00020_workers_runs.sql), and it decodes into a Go string exactly
		// like the other three — so a u0000 escape becomes a real 0x00 and Postgres
		// answers 22021. Ordinary tool output cannot produce it (kind comes from a
		// fixed SDK-frame vocabulary), so this needs a hostile or buggy worker — which
		// is precisely the threat model that produced sanitizeSelfReported on this
		// same route. Stripped BEFORE the log below, so the log line reports a clean
		// kind rather than smuggling the NUL into the operator's terminal.
		var nKind, nAgent, nInstance, nLabel int
		m.Kind, nKind = stripNUL(m.Kind)
		m.Agent, nAgent = stripNUL(m.Agent)
		m.AgentInstance, nInstance = stripNUL(m.AgentInstance)
		m.AgentLabel, nLabel = stripNUL(m.AgentLabel)
		c.textNUL = nKind + nAgent + nInstance + nLabel
		// Cap `kind` HERE, before the warn log below echoes it (and the second log on
		// a permanently-unstorable insert): an unbounded kind is an unbounded log
		// write, not only an unbounded column. Capped after the strip so the cap
		// counts runes the row will actually hold; `agent` is capped further down.
		if requiresOrganizationEvalOutputGuard(run) && (c.any() ||
			m.Kind == KindProgressNote || m.Kind == KindSummaryUsage) {
			// These transformations can join string fragments after worker screening.
			return obs, ErrInvalidMessage
		}
		m.Kind = truncateRunes(m.Kind, maxKindRunes)
		// PRD #2603: a progress_note payload is rebuilt from only its allowed keys (text stripped
		// of control and format runes and capped, milestone_id, model_usage) AFTER the byte
		// sanitation above and on the final stripped kind, so the stored row, the WS frame and
		// the usage fold all see the same normalised note, whose usage entries carry the cost
		// resolved for this run's harness.
		if m.Kind == KindProgressNote {
			m.Payload = normalizeProgressNotePayload(m.Payload, usageCostLane(run))
		}
		// Issue #2686: a summary_usage payload is rebuilt the same way, from only {pass,
		// model_usage}, so `event` and `usage` can never reach the usage tail or the web fold.
		if m.Kind == KindSummaryUsage {
			m.Payload = normalizeSummaryUsagePayload(m.Payload, usageCostLane(run))
		}
		if c.any() {
			slog.Warn("workersvc: sanitized unstorable bytes out of a worker message",
				"run_id", runID.String(), "seq", m.Seq, "kind", m.Kind,
				"payload_nul_dropped", c.payloadNUL,
				"payload_unpaired_surrogates_replaced", c.payloadSurrogate,
				"payload_invalid_utf8_replaced", c.payloadBadUTF8,
				"text_column_nul_dropped", c.textNUL)
		}
		// Strip BEFORE truncating, so each rune cap is counted over the NUL-free
		// string the row will actually hold.
		m.Agent = truncateRunes(m.Agent, maxAgentRunes)
		m.AgentInstance = truncateRunes(m.AgentInstance, maxAgentInstanceRunes)
		m.AgentLabel = truncateRunes(m.AgentLabel, maxAgentLabelRunes)
	}
	// maxStored is the high-water mark of what ACTUALLY reached the table,
	// including rows the insert deduplicated (rows == 0 means this (run_id, seq)
	// was already persisted by an earlier delivery — stored is stored).
	if err := s.clampCredentialEpochOrdinals(ctx, run, msgs); err != nil {
		return obs, err
	}
	var maxStored int32
	var insertErr error
	inserted := make([]IncomingMessage, 0, len(msgs))
	for _, m := range msgs {
		res, err := s.q.InsertRunMessage(ctx, store.InsertRunMessageParams{
			RunID:         runID,
			Seq:           m.Seq,
			Kind:          m.Kind,
			Agent:         pgconv.TextOrNull(m.Agent),
			AgentInstance: pgconv.TextOrNull(m.AgentInstance),
			AgentLabel:    pgconv.TextOrNull(m.AgentLabel),
			Payload:       []byte(m.Payload),
			// PRD #1247 M5 (D3): the per-query generation fence. nil (legacy worker) inserts
			// unconditionally; a present generation gates the insert on the run still being at
			// that generation with an unreleased claim.
			ClaimGeneration: pgconv.Int8Ptr(effectiveClaimGen),
			// Issue #4201: the clamped in-generation switch epoch (clampCredentialEpochOrdinals).
			CredentialEpochOrdinal: pgconv.Int4Ptr32(m.CredentialEpochOrdinal),
		})
		if err != nil {
			// The ONLY classified error on this path. See the tripwire on
			// AppendMessages before widening this to another store call.
			insertErr = classifyStoreError(err)
			// The one diagnostic line for this event, emitted HERE because this is
			// the only place that holds the seq and kind alongside the SQLSTATE. The
			// code only, never pgErr.Message: for 22P02 and 22021 that text quotes a
			// fragment of the offending value (measured: `invalid byte sequence for
			// encoding "UTF8": 0xff`), which is worker-controlled bytes in a log line.
			var pgErr *pgconn.PgError
			code := ""
			if errors.As(err, &pgErr) {
				code = pgErr.Code
			}
			if errors.Is(insertErr, ErrUnstorableMessage) {
				slog.Warn("workersvc: message permanently unstorable",
					"run_id", runID.String(), "seq", m.Seq, "kind", m.Kind, "sqlstate", code)
			}
			break
		}
		// BLOCKING-4 rework: distinguish a benign duplicate from a GENERATION-FENCE REJECTION. A
		// capability worker's batch that fenced out (generation_live == false) persisted NOTHING —
		// the run was released or reclaimed under this old flight — so return "stale" BEFORE
		// advancing the high-water mark and BEFORE foldRunUsage, which would otherwise mutate
		// run_usage with an OLD generation's frames after release/reclaim. Both the fence rejection
		// and a benign duplicate used to look like rows == 0; only the former is stale. A legacy
		// (nil generation) caller is not fenced HERE (the effectiveClaimGen != nil short-circuit), so
		// this never fires for it; PRD #1497 M1 (D16) tightened InsertRunMessage so a nil-generation
		// append on a RELEASED claim persists nothing (generation_live == false) at the SQL layer.
		if effectiveClaimGen != nil && !res.GenerationLive {
			return obs, ErrStaleClaim
		}
		if m.Seq > maxStored {
			maxStored = m.Seq
		}
		// A live-generation insert that added no row is a duplicate (run_id, seq) — a worker
		// re-delivery, already stored. Only broadcast genuinely new messages so a retry never
		// double-emits over WS.
		if res.Inserted {
			inserted = append(inserted, m)
		}
	}
	// The high-water mark AS OBSERVED, whether or not the insert loop broke and
	// whether or not the UpdateRunLastSeq below runs. This is what the streak's
	// no-progress reset compares (PRD #108 M4).
	//
	// The partial apply the comment above the validation loop flags, worked through:
	// on a batch whose Nth message the database refuses, rows 1..N-1 commit and this
	// advances the mark ONCE. It is frozen from the next attempt onward, because the
	// loop breaks at the same message every time so maxStored can never exceed the
	// value it already set. Whether that costs a streak reset depends on whether an
	// entry already existed — this line runs BEFORE the recorder sees the failure, so
	// a run whose first-ever failure is the partial apply is recorded at the advanced
	// mark and never resets at all. Either way it can only DELAY a kill by one
	// failure; it can never cause a false one.
	//
	// Where it genuinely helps: a 0.10.1+ worker bisecting the poison out re-groups
	// the batch, so messages after it DO land, this advances repeatedly, and the
	// streak keeps resetting — the server correctly declines to kill a run whose
	// client is already handling it.
	if maxStored > obs.lastSeq {
		obs.lastSeq = maxStored
	}
	// Advance the high-water mark to what landed, BEFORE propagating any insert
	// error. Leaving it stale is not cosmetic: on resume the worker restarts from
	// runs.last_seq and re-emits those seq numbers carrying DIFFERENT content, the
	// idempotent insert answers rows == 0, the server reads that as a re-delivery,
	// and the new content is silently dropped and never broadcast. That was
	// unreachable before PRD #108 (a failing insert was the anomaly) and is routine
	// after it, which is why it is fixed here rather than left to the transaction
	// Phase 2 will consider.
	if maxStored > run.LastSeq {
		// Fenced on the same predicate (PRD #1247 M5, D3): a released/reclaimed old flight must
		// not advance last_seq, which would strand the reclaiming flight's re-emitted seqs behind
		// a stale high-water mark. Since PRD #1497 D16 UpdateRunLastSeq carries a STANDALONE
		// `claim_released_at IS NULL` conjunct, so a nil generation advances only on a LIVE
		// (unreleased) claim — a released claim is now rejected even for a generation-less (legacy)
		// report; a live claim still honours a NULL generation.
		//
		// PRD #2603 / issue #2686: a batch of ONLY progress_note or summary_usage messages
		// (onlyUsageSideChannel) advances last_seq WITHOUT bumping
		// last_activity_at. A Now-summary is the worker talking about the run, not the run
		// working, so it must not turn a stalled run healthy, show a Now line on it, or make the
		// stall nudge flap. Any other message in the batch restores the normal bump.
		if _, err := s.q.UpdateRunLastSeq(ctx, store.UpdateRunLastSeqParams{ID: runID, Seq: maxStored, ClaimGeneration: pgconv.Int8Ptr(effectiveClaimGen), QuietActivity: onlyUsageSideChannel(run, msgs)}); err != nil {
			if insertErr != nil {
				return obs, insertErr // the insert failure is the more informative of the two
			}
			return obs, err
		}
	}
	if insertErr != nil {
		return obs, insertErr
	}
	// PRD #1247 M9 (D7): stamp the per-call fenced generation onto every frame before folding, so
	// each leg is attributed to the epoch it was produced under (the join
	// run_usage.claim_generation -> run_credential_epochs). All frames in ONE appendMessages call
	// share the ONE fenced generation this batch stamped — uniform per-call assignment is correct
	// (the fence already guaranteed they belong to this claim, or the batch would have been
	// rejected above). effectiveClaimGen is nil for an unstamped report or generation-zero chat, folding NULL
	// provenance exactly as before. The stamp is on the fold input only; InsertRunMessage above
	// persisted the SAME generation onto each row's own column independently.
	for i := range msgs {
		msgs[i].ClaimGeneration = effectiveClaimGen
	}
	// Fold every DELIVERED result frame's usage into run_usage (PRD #40 Decision 2)
	// — over `msgs`, NOT `inserted`: a seq-deduped re-delivery (crash retry) must
	// still re-run the fold, which is exactly what makes at-least-once delivery plus
	// the idempotent GREATEST merge converge to correct totals with no crash window.
	// Malformed/absent usage is skipped inside; a DB error propagates so the worker
	// re-delivers and the fold retries. No terminal-status guard — a result frame
	// that lands after a mid-flight cancel still folds (pre-cancel spend is real
	// spend, Decision 4).
	//
	// Exception, issue #4842: a cross-check Codex run also meters codex_usage_checkpoint
	// status frames, and for it the fold input is the exact `inserted` slice (the frames
	// this call actually persisted, re-stamped with the fenced generation because they were
	// copied before the stamp above). A resend of an already-stored seq carries different
	// content than the row that won ON CONFLICT DO NOTHING, so folding the resend would
	// meter usage that no persisted frame holds and that RefoldRunUsage could never
	// reproduce. Persisted-only input keeps the incremental fold and the refold equal.
	// On the legacy non-transactional path, a crash between the insert and this fold now
	// leaves that frame (including a cross-check final result) unfolded: a redelivery
	// inserts nothing, so it folds nothing.
	if checkpointEligible(run) {
		for i := range inserted {
			inserted[i].ClaimGeneration = effectiveClaimGen
		}
		if err := foldUsageFrames(ctx, s.q, run, inserted); err != nil {
			return obs, err
		}
		// Kept for parity with foldRunUsage; a no-op for eligible (Codex) runs because
		// foldUsageTailStamps returns early on harness codex.
		if err := s.foldUsageTailStamps(ctx, run, msgs); err != nil {
			return obs, err
		}
	} else if run.Kind == runkind.EvalTrial {
		// A successful insert and its usage fold commit together for evals.
		// A duplicate sequence can never replace the original frame's usage.
		for i := range inserted {
			inserted[i].ClaimGeneration = effectiveClaimGen
		}
		if err := s.foldRunUsage(ctx, run, inserted); err != nil {
			return obs, err
		}
	} else if err := s.foldRunUsage(ctx, run, msgs); err != nil {
		return obs, err
	}
	if committedMessages != nil {
		*committedMessages = inserted
	}
	// Fan out after the log + high-water mark are durably advanced, so a browser
	// that reacts by replaying from last_seq sees a consistent state.
	if s.bcast != nil {
		now := s.now()
		for _, m := range inserted {
			s.bcast.PublishMessage(runID, m.Seq, m.Kind, m.Agent, m.AgentInstance, m.AgentLabel, []byte(m.Payload), now)
		}
	}
	return obs, nil
}

// usageFoldQuerier is the store surface foldUsageFrames writes through. Both the
// workersvc Store interface (via s.q, the incremental path) and *store.Queries (via
// s.q.WithTx(tx), M3's history refold) satisfy it, so the same fold body serves both
// callers and they cannot disagree about the epoch (both READ it from run_messages
// through CountRunInitFramesBefore).
type usageFoldQuerier interface {
	UpsertRunUsage(ctx context.Context, arg store.UpsertRunUsageParams) error
	CountRunInitFramesBefore(ctx context.Context, arg store.CountRunInitFramesBeforeParams) (int64, error)
	CountRunLineageRestartsBefore(ctx context.Context, arg store.CountRunLineageRestartsBeforeParams) (int64, error)
}

// foldRunUsage upserts run_usage for every delivered result frame in the batch
// (PRD #40 Decision 2). It is called with ALL delivered messages, not just the
// newly-inserted ones, so a seq-deduped re-delivery re-runs the fold — the GREATEST
// merge in UpsertRunUsage makes that idempotent. It is a thin wrapper over
// foldUsageFrames writing through s.q (the incremental store); M3's history refold
// calls foldUsageFrames directly through a tx-bound querier over a run's full history.
// Malformed/absent usage is skipped (never fails the append); a DB error propagates so
// the append fails and the worker re-delivers.
//
// After the unchanged metered fold it also records the leg identity and coverage stamps for the
// estimated usage tail (ADR-2014 D4, D11) through foldUsageTailStamps. That extension lives HERE,
// in the incremental wrapper, and deliberately NOT inside foldUsageFrames: RefoldRunUsage runs
// foldUsageFrames inside its own transaction after DeleteRunUsage, and the stamp writes take the
// per-run usage advisory lock first in a transaction of their own, so putting them in the shared
// body would make the refold take that lock after a row write. A bad stamp is skipped
// and a cap hit commits without failing the append; a database error from foldUsageTailStamps
// fails the append (500) so the worker re-delivers, and every write is idempotent on re-delivery.
func (s *Service) foldRunUsage(ctx context.Context, run store.Run, msgs []IncomingMessage) error {
	if err := foldUsageFrames(ctx, s.q, run, msgs); err != nil {
		return err
	}
	return s.foldUsageTailStamps(ctx, run, msgs)
}

// foldUsageFrames folds every result frame in `frames` into run_usage, keyed per SDK
// query() LEG (PRD #1079). A leg is one SDK process, marked by its persisted `init`
// frame; a result frame's lineage_epoch is the position-absolute count of `init`
// frames of the run with a lower seq (CountRunInitFramesBefore), read from the table
// AFTER the batch's inserts have committed. Because that count is a pure function of
// (run_id, seq), a re-delivered frame recomputes the same epoch and lands in the same
// row whatever else has landed since, so idempotency holds by construction and the
// incremental path (this batch's frames) and M3's refold (the whole history) are the
// same computation. session_id is sourced from the run row (the frame payload carries
// none); it stays in the key as the cross-worker row-splitter (a fresh process also
// emits a fresh init, so the two agree). GREATEST in UpsertRunUsage then only de-dups
// re-delivery of the SAME leg.
//
// ADR-1562: each result frame also carries a usage_basis and a lineage_index. usage_basis
// is 'session_cumulative' iff the payload marker is EXACTLY that string AND the run is not
// Codex (the marker is never honoured on Codex — its frames are always per_leg); anything
// else is per_leg. lineage_index is the run's session index for this frame, read per frame
// via CountRunLineageRestartsBefore (fresh_session:true inits before it, excluding the
// run's first). Both are pure functions of (run_id, seq)/payload, so re-delivery recomputes
// the same values; the run_usage_totals view (00244) uses them to high-water-fold a resumed
// session's cumulative legs instead of summing them.
func foldUsageFrames(ctx context.Context, q usageFoldQuerier, run store.Run, frames []IncomingMessage) error {
	// Fold work runs — issue AND ci_fix both spend the user's tokens working a card
	// or a pipeline end to end — and exclude ONLY chat. Chat-run spend is explicitly
	// OUT of scope for PRD #40 ("Counting tokens spent outside runs, e.g. the PRD #39
	// chat agent"), yet mapResult is shared with the chat executor so a chat run's
	// result frames now carry usage too; skip the whole fold for kind='chat' rather
	// than let chat consumption leak into run_usage. This is an exclude-list (skip
	// chat), NOT an allowlist of {issue, ci_fix}, so a future WORK-run kind folds by
	// default — matching the success criterion "every run started after this shows
	// tokens" (a new non-work kind would need adding here, the same as chat).
	if run.Kind == runkind.Chat {
		return nil
	}
	var sessionID string
	if run.SessionID.Valid {
		sessionID = run.SessionID.String
	}
	// Cap the composite-PK text columns before any upsert (see maxUsageSessionRunes
	// for the 54000/2704-byte reasoning). session_id is capped once here; model is
	// capped per-frame inside the loop, since each frame carries its own.
	sessionID = truncateRunes(sessionID, maxUsageSessionRunes)
	for _, m := range frames {
		// PRD #2603: a Now-summary note carries the usage of the small-model call that wrote it.
		// It is folded under its own run_usage key (see foldProgressNoteUsage) and is NOT a
		// result frame, so it takes this branch before the status/error gate below.
		if m.Kind == KindProgressNote {
			if err := foldProgressNoteUsage(ctx, q, run, sessionID, m); err != nil {
				return err
			}
			continue
		}
		// Issue #2686: a summary pass's usage folds under summary_pass:<model>, likewise not a
		// result frame.
		if m.Kind == KindSummaryUsage {
			if err := foldSummaryUsage(ctx, q, run, sessionID, m); err != nil {
				return err
			}
			continue
		}
		// Result frames are only ever kind status (success) or error; skip the
		// rest without paying an unmarshal for every text/tool_use message.
		if m.Kind != "status" && m.Kind != "error" {
			continue
		}
		var p resultUsagePayload
		if err := json.Unmarshal(m.Payload, &p); err != nil {
			continue // malformed payload → skip, never fail the append
		}
		// A result frame, or (issue #4842) a checkpoint status frame of an eligible run.
		metered := p.Event == "result" || (m.Kind == "status" && p.Event == codexUsageCheckpointEvent && checkpointEligible(run))
		if !metered || len(p.ModelUsage) == 0 {
			continue // not a metered frame, or no per-model usage to fold
		}
		// The frame's leg index: the count of persisted `init` frames of this run
		// before it in seq order. One indexed read per result frame — result frames
		// are one per iteration, so a handful per run, never per message. Read from
		// the table (not derived from `frames`) so the incremental path and M3's
		// refold read the SAME value the migration's idx_run_messages_init serves.
		legCount, err := q.CountRunInitFramesBefore(ctx, store.CountRunInitFramesBeforeParams{
			RunID: run.ID,
			Seq:   m.Seq,
		})
		if err != nil {
			return fmt.Errorf("count init frames before seq %d (run %s): %w", m.Seq, run.ID, err)
		}
		// The count is bounded by the run's legs (a handful), so it always fits int32;
		// the explicit bound co-locates the proof with the cast for gosec/CodeQL.
		var frameEpoch int32
		if legCount >= 0 && legCount <= math.MaxInt32 {
			frameEpoch = int32(legCount)
		} else {
			frameEpoch = math.MaxInt32
		}
		// The frame's lineage (session) index (ADR-1562): the count of fresh_session:true
		// init frames before it, excluding the run's first init. Same shape and bound as
		// frameEpoch — a pure function of (run_id, seq), a handful per run — so its cast is
		// proven identically for gosec/CodeQL.
		restartCount, err := q.CountRunLineageRestartsBefore(ctx, store.CountRunLineageRestartsBeforeParams{
			RunID: run.ID,
			Seq:   m.Seq,
		})
		if err != nil {
			return fmt.Errorf("count lineage restarts before seq %d (run %s): %w", m.Seq, run.ID, err)
		}
		var frameLineage int32
		if restartCount >= 0 && restartCount <= math.MaxInt32 {
			frameLineage = int32(restartCount)
		} else {
			frameLineage = math.MaxInt32
		}
		// The reading marker (ADR-1562): honour 'session_cumulative' ONLY when the payload
		// value is exactly that string AND the run is not Codex. A Codex frame is always
		// per_leg (its modelUsage is per query() call), so the marker is ignored there even
		// if a worker stamps it. Everything else (absent, any other value, pre-#1562 frame)
		// is per_leg.
		usageBasis := usageBasisPerLeg
		if p.UsageBasis == usageBasisSessionCumulative && run.Harness != harnessCodex {
			usageBasis = usageBasisSessionCumulative
		}
		for model, mu := range p.ModelUsage {
			if model == "" {
				continue
			}
			model = truncateRunes(model, maxUsageModelRunes)
			// The row's harness is DERIVED from the persisted run harness (PRD #1332 M5A / D2),
			// never from a worker-supplied field. The cost status is then resolved conservatively
			// (D5): Claude stays metered under THIS model's provider costUSD (marker ignored), while
			// Codex HONORS the agent's closed per-model costStatus marker — subscription/metered when
			// the agent asserts it, unreported for any missing/unknown/inconsistent marker.
			//
			// The marker and amount are decoded INDEPENDENTLY of the frame's json.Unmarshal (m4):
			// resolveCostStatusMarker / resolveCostUSD tolerate a non-string / non-numeric token on
			// one sibling model, so a single malformed field no longer discards every other model's
			// usage in the same frame. deriveUsageCost then applies m5's rule: a Codex 'metered'
			// marker whose amount is absent or invalid (costPresent=false, NaN, ±Inf, <0) resolves
			// to 'unreported' with cost 0 rather than a clamped, bogus metered dollar figure.
			marker := resolveCostStatusMarker(mu.CostStatus)
			emittedCostUSD, costPresent := resolveCostUSD(mu.CostUSD)
			costStatus, costUSD := deriveUsageCost(usageCostLane(run), marker, emittedCostUSD, costPresent)
			if err := q.UpsertRunUsage(ctx, store.UpsertRunUsageParams{
				RunID:               run.ID,
				SessionID:           sessionID,
				Model:               model,
				LineageEpoch:        frameEpoch,
				InputTokens:         nonNegTokens(mu.InputTokens),
				CacheReadTokens:     nonNegTokens(mu.CacheReadInputTokens),
				CacheCreationTokens: nonNegTokens(mu.CacheCreationInputTokens),
				OutputTokens:        nonNegTokens(mu.OutputTokens),
				CostUsd:             costUSD,
				Harness:             run.Harness,
				CostStatus:          costStatus,
				// ADR-1562: the per-leg reading marker and the run's session index for this
				// frame. usageBasis is the run-derived resolution above (never a raw worker
				// string reaching the store — only the two fixed literals), lineage_index is
				// the pure (run_id, seq) count. On conflict usage_basis upgrades one-way and
				// lineage_index is kept (both sides equal), so re-delivery is idempotent.
				UsageBasis:   usageBasis,
				LineageIndex: frameLineage,
				// PRD #1247 M9 (D7): attribute this leg to the epoch the FRAME was produced under
				// (the incremental path stamps effectiveClaimGen onto every frame; the refold reads
				// each frame's persisted run_messages.claim_generation). COALESCE in UpsertRunUsage
				// keeps an established non-null provenance, so a straggler re-delivery never
				// re-attributes an already-attributed leg. nil ⇒ NULL provenance (legacy frame).
				ClaimGeneration: pgconv.Int8Ptr(m.ClaimGeneration),
				// Issue #4201: the in-generation switch epoch of the frame. Set-once provenance
				// in UpsertRunUsage, like claim_generation.
				CredentialEpochOrdinal: pgconv.Int4Ptr32(m.CredentialEpochOrdinal),
			}); err != nil {
				return fmt.Errorf("fold run usage (run %s, model %s): %w", run.ID, model, err)
			}
		}
	}
	return nil
}

// numericUSD builds a numeric(12,6) cost from the SDK's float dollar amount by
// quantizing to microdollars (Int = round(usd*1e6), Exp = -6) — deterministic and
// free of the float-string-parse ambiguity of Scan. Out-of-range costs (never
// expected) are clamped into the column's domain rather than poisoning the fold:
// NaN/negative/-Inf → 0, and anything above the ceiling (incl. +Inf) → the ceiling.
func numericUSD(usd float64) pgtype.Numeric {
	switch {
	case math.IsNaN(usd) || usd < 0:
		usd = 0
	case usd > maxCostUSD: // also catches +Inf
		usd = maxCostUSD
	}
	return pgtype.Numeric{Int: big.NewInt(int64(math.Round(usd * 1e6))), Exp: -6, Valid: true}
}

// numericToFloat64 renders a pgtype.Numeric (a summed cost_usd) as a float64 — the
// inverse of numericUSD, and the workersvc-local twin of handler.numericToFloat
// (workersvc cannot import the handler package: handler already imports workersvc, so
// that would be a cycle). Folds to 0 on an invalid/unset numeric or a conversion
// failure; costs are always finite and non-negative here. Used by the judge lane's D7
// target-cost-context claim field (PRD #1429 M3).
func numericToFloat64(n pgtype.Numeric) float64 {
	if !n.Valid {
		return 0
	}
	f, err := n.Float64Value()
	if err != nil || !f.Valid {
		return 0
	}
	return f.Float64
}

// Harness and cost-status literals, matching the run_usage.harness / run_usage.cost_status
// CHECK vocabularies (migration 00226) and runs.harness. Kept here (not a shared package)
// because C1 is the only writer of these into run_usage; the pure D11 resolver (C3) and the
// C4b cost projection add their own use of the same tokens.
const (
	harnessClaude = "claude"
	harnessCodex  = "codex"

	costStatusSubscription = "subscription"
	costStatusMetered      = "metered"
	costStatusUnreported   = "unreported"

	// usage_basis literals (ADR-1562), matching run_usage.usage_basis's CHECK vocabulary
	// (migration 00244). per_leg is the ADR-1079 default; session_cumulative is honoured
	// only for a Claude frame whose worker marker is exactly that string.
	usageBasisPerLeg            = "per_leg"
	usageBasisSessionCumulative = "session_cumulative"

	// costLaneProviderUnpriced is the cost-derivation "harness" of a provider-bound run (PRD #4320
	// P7). It is never stored: run_usage.harness keeps the run's real harness. deriveUsageCost and
	// resolveProgressNoteCost resolve it to cost_status 'unreported', cost 0 whatever the worker
	// reported, because a custom gateway's price is not Anthropic's and an SDK-computed dollar figure
	// or a standard-table price would read as a real metered total. Tokens are kept.
	costLaneProviderUnpriced = "claude_provider_unpriced"
)

// usageCostLane is the harness argument deriveUsageCost, resolveProgressNoteCost and the progress
// note normalizers take for run: costLaneProviderUnpriced for a provider-bound run (keyed on
// model_provider_key_mode, set once at create), else the run's harness unchanged.
func usageCostLane(run store.Run) string {
	if run.ModelProviderKeyMode.Valid {
		return costLaneProviderUnpriced
	}
	return run.Harness
}

// costMarkerInvalid is the sentinel resolveCostStatusMarker returns for a costStatus that is
// PRESENT but not a JSON string (e.g. `false`, `{}`, an array, a number). A JSON `null` is NOT
// invalid: it is treated as ABSENT (→ "", the same as an omitted key). It is deliberately NOT
// one of the closed cost-status literals, so deriveUsageCost's switch routes it through the
// default arm to 'unreported' for Codex — exactly as a missing or unknown marker is — while
// staying DISTINCT from "" (absent) for a reader or test that wants to tell the two apart. It
// never reaches the store: deriveUsageCost emits only its three fixed literals.
const costMarkerInvalid = "invalid-cost-status-type"

// resolveCostStatusMarker decodes the agent's per-model costStatus marker from its raw JSON
// (PRD #1332 M5A / m4). Decoding it here, off a json.RawMessage, rather than as a typed struct
// field is what stops a non-string token on ONE sibling model from failing the whole frame's
// json.Unmarshal and discarding every other model's usage. The trichotomy:
//   - ABSENT  — nil/empty RawMessage (the key was omitted: a pre-C4b or Claude frame), OR a JSON
//     `null` literal (json.Unmarshal into a string is a no-op that leaves "") → "";
//   - VALID   — a JSON string → that string verbatim (deriveUsageCost's closed switch validates it);
//   - INVALID — present but not a JSON string (false, {}, an array, a number) → the costMarkerInvalid
//     sentinel, which deriveUsageCost maps to 'unreported' for Codex.
func resolveCostStatusMarker(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return costMarkerInvalid
	}
	return s
}

// resolveCostUSD decodes the agent's per-model costUSD from its raw JSON (PRD #1332 M5A / m4),
// tolerating a non-numeric or non-finite value instead of rejecting the whole frame:
//   - ABSENT  — nil/empty RawMessage, OR a JSON `null` literal → present=false (amount 0);
//   - VALID   — a finite JSON number → (that value, true);
//   - INVALID — a non-numeric token (string, bool, object) or a non-finite JSON number
//     → present=false. A finite value above the storage domain remains present here so Claude keeps
//     its historical clamp; deriveUsageCost rejects it for Codex.
//
// deriveUsageCost then treats an absent or invalid amount under a Codex 'metered' marker as
// 'unreported' (m5), so a metered row never carries a bogus or clamped dollar figure. Claude
// ignores present and folds numericUSD(amount) as before (an absent amount is 0, unchanged).
func resolveCostUSD(raw json.RawMessage) (value float64, present bool) {
	// A JSON `null` is the 4-byte literal `null` (len 4, non-nil), and it is ABSENT — not a
	// metered $0. It MUST short-circuit BEFORE the Unmarshal: json.Unmarshal([]byte("null"),
	// &float64) is a no-op that returns a nil error and leaves v at 0, so without this it would
	// resolve to (0, present=true) and let deriveUsageCost fabricate a metered $0 Codex row
	// (violating D5's "an absent costUSD is unreported, never metered zero"). Mirrors how
	// resolveCostStatusMarker yields the absent result for a `null` costStatus.
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return 0, false
	}
	var v float64
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, false
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// deriveUsageCost maps a run's persisted harness and the agent's per-model cost marker to the
// (cost_status, cost_usd) a folded run_usage row carries (PRD #1332 M5A / D2, D5). The HARNESS is
// always DERIVED from runs.harness (never a worker-supplied field) — the security-critical binding
// stays server-authoritative; only the cost STATUS consults the agent's closed marker, and only for
// Codex. It is a pure function so the full marker matrix is unit-testable without a database.
//
//   - Claude (harness != codex): 'metered' under the existing provider-reported costUSD, marker
//     IGNORED. This is D5's backward-compat rule — "a Claude row with the existing numeric costUSD
//     and no marker resolves to metered" — so Claude accounting is unchanged. An unexpected harness
//     (impossible under the runs CHECK) also lands here, preserving accounting rather than zeroing.
//   - Codex (harness == codex): HONOR the closed marker the agent emits per model (D5).
//     'subscription' → cost_status='subscription', cost_usd=0 (stored legacy usage has no
//     estimate; tokens remain, and zero is a placeholder rather than a metered $0). 'metered' → cost_status='metered',
//     cost_usd = the agent's price-table amount (emittedCostUSD) — but ONLY when that amount is
//     genuinely present and usable (costPresent, finite, >= 0, and within numeric(12,6)); an ABSENT
//     or INVALID metered amount resolves to cost_status='unreported',
//     cost_usd=0 (m5), because numericUSD would otherwise silently clamp the bogus value into a
//     metered row that reads as a real dollar total. ANYTHING ELSE — missing, empty, unknown or
//     inconsistent marker — → cost_status='unreported', cost_usd=0 ("a Codex row with a missing,
//     unknown or inconsistent marker resolves to unreported").
//
// costPresent is resolveCostUSD's present flag (m4): false when the agent omitted costUSD or
// emitted a non-numeric/non-finite token for it. It gates ONLY the Codex 'metered' arm; Claude
// ignores it and folds numericUSD(emittedCostUSD) exactly as before (an absent amount is 0).
//
// The marker is worker-controlled, but it never reaches the store verbatim: this closed switch
// emits only the three fixed literals. Forcing cost_usd to 0 for EVERY non-metered row is what
// keeps the insert within 00226's run_usage_nonmetered_zero_check (cost_status='metered' OR
// cost_usd=0) — only 'metered' ever carries a non-zero cost, whatever the harness.
func deriveUsageCost(harness, marker string, emittedCostUSD float64, costPresent bool) (costStatus string, costUSD pgtype.Numeric) {
	if harness == costLaneProviderUnpriced {
		return costStatusUnreported, numericUSD(0)
	}
	if harness != harnessCodex {
		return costStatusMetered, numericUSD(emittedCostUSD)
	}
	switch marker {
	case costStatusSubscription:
		return costStatusSubscription, numericUSD(0)
	case costStatusMetered:
		// A metered marker is honored only with a present, finite, non-negative amount; an
		// absent, invalid, or above-domain amount cannot be a real metered dollar figure, so
		// fail safe to 'unreported' rather than let numericUSD clamp it into a metered row (m5).
		if !costPresent || math.IsNaN(emittedCostUSD) || math.IsInf(emittedCostUSD, 0) || emittedCostUSD < 0 || emittedCostUSD > maxCostUSD {
			return costStatusUnreported, numericUSD(0)
		}
		return costStatusMetered, numericUSD(emittedCostUSD)
	default:
		return costStatusUnreported, numericUSD(0)
	}
}

// nonNegTokens clamps a token count to >= 0 at fold time. GREATEST only protects an
// existing row; a fresh (run_id, session_id, model) key inserts whatever arrives, so
// a negative count (buggy/hostile worker) would otherwise land verbatim.
func nonNegTokens(n int64) int64 {
	if n < 0 {
		return 0
	}
	return n
}

// onlyUsageSideChannel reports whether a non-empty batch holds nothing but progress_note
// (PRD #2603) or summary_usage (issue #2686) messages: such a batch is accounting written by
// a side-channel model call and must not count as run activity. For a checkpoint-eligible run
// (issue #4842) a status frame whose event is codex_usage_checkpoint is accounting too; a mixed
// batch, or any other run, is unchanged.
func onlyUsageSideChannel(run store.Run, msgs []IncomingMessage) bool {
	if len(msgs) == 0 {
		return false
	}
	eligible := checkpointEligible(run)
	for _, m := range msgs {
		if m.Kind == KindProgressNote || m.Kind == KindSummaryUsage {
			continue
		}
		if eligible && isUsageCheckpointFrame(m) {
			continue
		}
		return false
	}
	return true
}

// codexUsageCheckpointEvent is the payload event of a cross-check checker's cumulative usage
// checkpoint (issue #4842): a status frame, never a result, so the leg-boundary readers that key
// on event "result" ignore it.
const codexUsageCheckpointEvent = "codex_usage_checkpoint"

// checkpointEligible reports whether run is one whose usage checkpoints are metered: a Codex
// cross-check checker. Every other run keeps result-only metering.
func checkpointEligible(run store.Run) bool {
	return (run.Kind == runkind.CrossCheck || run.Kind == runkind.EvalGrade) && run.Harness == harnessCodex
}

// isUsageCheckpointFrame reports whether m is a status frame carrying the checkpoint event.
func isUsageCheckpointFrame(m IncomingMessage) bool {
	if m.Kind != "status" {
		return false
	}
	var p struct {
		Event string `json:"event"`
	}
	if err := json.Unmarshal(m.Payload, &p); err != nil {
		return false
	}
	return p.Event == codexUsageCheckpointEvent
}

// unattributedCredentialEpoch is the credential_epoch_ordinal stored for a frame whose claimed
// epoch the server cannot vouch for (issue #4201): its usage belongs to no committed switch epoch
// and the run view reports it in the unattributed bucket instead of guessing.
const unattributedCredentialEpoch int32 = -1

// clampCredentialEpochOrdinals rewrites each message's CredentialEpochOrdinal to what the append
// path may store. It runs under the claim mutation's run lock, the same lock the apply holds while
// it commits an epoch, so the ceiling it reads cannot move underneath the batch: a frame is stored
// at its sent ordinal only when that epoch is already committed for the run's current generation,
// otherwise -1 (permanently unattributed, with a warning). An absent ordinal stays absent, and a
// chat run (which never switches in place) never attributes.
func (s *Service) clampCredentialEpochOrdinals(ctx context.Context, run store.Run, msgs []IncomingMessage) error {
	var ceiling *int32
	for i := range msgs {
		m := &msgs[i]
		if m.CredentialEpochOrdinal == nil {
			continue
		}
		if run.Kind == runkind.Chat {
			m.CredentialEpochOrdinal = nil
			continue
		}
		sent := *m.CredentialEpochOrdinal
		if sent == 0 {
			continue
		}
		if sent > 0 {
			if ceiling == nil {
				n, err := s.q.MaxCommittedCredentialEpochOrdinal(ctx, store.MaxCommittedCredentialEpochOrdinalParams{RunID: run.ID, ClaimGeneration: run.ClaimGeneration})
				if err != nil {
					return fmt.Errorf("max committed credential epoch ordinal: %w", err)
				}
				ceiling = &n
			}
			if sent <= *ceiling {
				continue
			}
		}
		slog.Warn("workersvc: worker message names an uncommitted credential epoch; storing it unattributed",
			"run_id", run.ID.String(), "seq", m.Seq, "generation", run.ClaimGeneration, "sent_ordinal", sent)
		un := unattributedCredentialEpoch
		m.CredentialEpochOrdinal = &un
	}
	return nil
}
