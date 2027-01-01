package workersvc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/secretscrub"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Held-work publication, step A (issues #2545, #3030): the exact terminal custodian uploads one pack and the
// API creates refs/uzi-held/<run-id>/<generation> with the stored connection credential. The
// worker names only the tip, the generation and the coverage digest; the repository, user,
// worker, ref and credential are all derived here from the hold and the run.
//
// The create is sent AT MOST ONCE per (run, generation): a monotonic create_invoked_at marker is
// committed before the network call, and every request that does not win that marker only
// reconciles (lists the ref). An unknown outcome is never terminal on an absent ref.

const (
	// HeldServiceBudget is the one deadline the service work of a step-A request runs under (lock
	// wait, the pack pre-verify, tx1, the push and its read-back, tx2). The handler starts it
	// after the body is read and passes it in the context (see PublishHeld).
	HeldServiceBudget = 150 * time.Second

	// heldPublishMaxConcurrent caps the step-A requests in flight process-wide: each holds an
	// up-to-64 MiB pack and a forge connection (the MaxConcurrentWrites precedent).
	heldPublishMaxConcurrent = 4

	// heldListTimeout bounds one reconcile listing.
	heldListTimeout = 10 * time.Second

	// heldOutcomeWriteTimeout bounds the tx2 write on a context detached from the (possibly
	// expired) service deadline, so a create the push outlived is still recorded.
	heldOutcomeWriteTimeout = 10 * time.Second

	// heldUnknownRetryAfter is when the sweeper first reconciles a create whose outcome is unknown.
	heldUnknownRetryAfter = time.Hour

	// heldLastErrorMax bounds the stored last_error (the column CHECK is 512 characters).
	heldLastErrorMax = 400
)

// Step-A reason codes. The first group is the stored refusal_reason vocabulary (the column's
// CHECK); the second group is wire-only (never stored).
const (
	HeldReasonNotFailed          = "not_failed"
	HeldReasonExcludedOrigin     = "excluded_origin"
	HeldReasonGenerationMismatch = "generation_mismatch"
	HeldReasonIdentityChanged    = "identity_changed"
	HeldReasonCreateRefused      = "create_refused"

	HeldReasonUnsupported      = "unsupported"
	HeldReasonHoldMissing      = "hold_missing"
	HeldReasonForgeUnavailable = "forge_unavailable"
	HeldReasonPackInvalid      = "pack_invalid"
	HeldReasonPackTooLarge     = "pack_too_large"
	HeldReasonTipMissing       = "tip_missing"
	HeldReasonCIConfigGuard    = "ci_config_guard"
)

// HeldRefusal is a step-A refusal that the worker must not retry as is. It carries a reason code
// only; the handler maps the reason to a status.
type HeldRefusal struct{ Reason string }

func (e *HeldRefusal) Error() string { return "held publication refused: " + e.Reason }

// HeldPublishRequest is the worker-controlled part of step A. Nothing else comes from the worker.
type HeldPublishRequest struct {
	Tip        string
	Generation int64
	Coverage   string
}

// HeldPublishResult is the step-A answer. State is the publication's state after the request; a
// non-empty Reason qualifies it (create_refused, or forge_unavailable when a reconcile listing
// could not be made).
type HeldPublishResult struct {
	PublicationID uuid.UUID
	Ref           string
	Tip           string
	State         string
	Reason        string
}

// heldReader is the optional query surface step A needs beyond Store, satisfied by *store.Queries.
type heldReader interface {
	GetHeldPublicationHold(context.Context, store.GetHeldPublicationHoldParams) (store.RecoveryCustodyHold, error)
	GetHeldPublicationByRunGeneration(context.Context, store.GetHeldPublicationByRunGenerationParams) (store.RunHeldPublication, error)
	proceededReader
}

// AcquireHeldPublishSlot reserves one shared held/terminal upload slot without waiting.
// A worker may hold at most one slot. The authenticated worker ID is supplied by the
// handler before the gate and body read; its deferred release covers every exit path.
func (s *Service) AcquireHeldPublishSlot(workerID uuid.UUID) (release func(), ok bool) {
	s.heldSlotsMu.Lock()
	defer s.heldSlotsMu.Unlock()
	if _, busy := s.heldSlotWorkers[workerID]; busy {
		return nil, false
	}
	select {
	case s.heldSlots <- struct{}{}:
		s.heldSlotWorkers[workerID] = struct{}{}
		var once sync.Once
		return func() {
			once.Do(func() {
				s.heldSlotsMu.Lock()
				defer s.heldSlotsMu.Unlock()
				delete(s.heldSlotWorkers, workerID)
				<-s.heldSlots
			})
		}, true
	default:
		return nil, false
	}
}

// heldHoldKinds are the run kinds ClaimRun opens a custody hold for.
var heldHoldKinds = []string{runkind.Issue, runkind.CIFix, runkind.SelfImprove, runkind.Prompt, runkind.Task, runkind.MRRework}

// heldScope is the D1 scope check, shared by the unlocked gate and tx1. hold is the zero value
// when none exists. It returns nil when step A may proceed for this run and hold.
func heldScope(wkr store.Worker, run store.Run, hold store.RecoveryCustodyHold, found bool, req HeldPublishRequest) *HeldRefusal {
	refuse := func(reason string) *HeldRefusal { return &HeldRefusal{Reason: reason} }
	v2 := slices.Contains(wkr.ProtocolCapabilities, capability.RecoveryHeldPublicationV2)
	if run.Status != "failed" && (!v2 || (run.Status != "cancelled" && run.Status != "completed")) {
		return refuse(HeldReasonNotFailed)
	}
	if run.FailOrigin.Valid && (run.FailOrigin.String == "push_secret_blocked" || run.FailOrigin.String == "worker_residue_blocked") {
		return refuse(HeldReasonExcludedOrigin)
	}
	if !slices.Contains(heldHoldKinds, run.Kind) {
		return refuse(HeldReasonUnsupported)
	}
	if req.Generation <= 0 || run.ClaimGeneration < req.Generation || (!v2 && run.ClaimGeneration != req.Generation) {
		return refuse(HeldReasonGenerationMismatch)
	}
	if !found || hold.State != "open" || !hold.InventoryGuarded || !hold.LiveWorkerID.Valid ||
		uuid.UUID(hold.LiveWorkerID.Bytes) != wkr.ID || hold.OriginalWorkerID != wkr.ID ||
		hold.RunID != run.ID || hold.LiveRunID != pgconv.UUID(run.ID) || hold.Generation != req.Generation {
		return refuse(HeldReasonHoldMissing)
	}
	if !v2 && run.WorkerID != pgconv.UUID(hold.OriginalWorkerID) {
		return refuse(HeldReasonGenerationMismatch)
	}
	if !hold.RepoID.Valid || run.RepoID != hold.RepoID || hold.UserID != wkr.UserID || run.UserID != wkr.UserID {
		return refuse(HeldReasonIdentityChanged)
	}
	return nil
}

// heldIdentityMatches reports whether an existing publication row is the one this request
// names. The row's identity is immutable, so a mismatch is a different publication (or a worker
// that changed its mind) and never overwrites it.
func heldIdentityMatches(pub store.RunHeldPublication, hold store.RecoveryCustodyHold, wkr store.Worker, runID uuid.UUID, req HeldPublishRequest) bool {
	return pub.RunID == runID && pub.Generation == req.Generation && pub.HoldID == hold.ID &&
		pub.UserID == wkr.UserID && pub.WorkerID == wkr.ID && hold.RepoID.Valid &&
		pub.RepoID == uuid.UUID(hold.RepoID.Bytes) && pub.Ref == pushbroker.HeldRef(runID, req.Generation) &&
		pub.Tip == req.Tip && pub.CoverageDigest == req.Coverage
}

func heldResult(pub store.RunHeldPublication) HeldPublishResult {
	res := HeldPublishResult{PublicationID: pub.ID, Ref: pub.Ref, Tip: pub.Tip, State: pub.State}
	if pub.State == "refused" && pub.RefusalReason.Valid {
		res.Reason = pub.RefusalReason.String
	}
	return res
}

type heldAdmission struct {
	run  store.Run
	hold store.RecoveryCustodyHold
	pub  *store.RunHeldPublication
}

// heldAdmit is the unlocked pre-body admission: no forge call and no write. It checks, in
// order, the run's owner and lane (plus current worker ownership for V1), the switch
// and worker capability, exact custody scope, any existing publication row, then the
// publicationExcluded refusal unless that row's create was already sent.
func (s *Service) heldAdmit(ctx context.Context, wkr store.Worker, runID uuid.UUID, req HeldPublishRequest) (heldAdmission, error) {
	var run store.Run
	var err error
	if slices.Contains(wkr.ProtocolCapabilities, capability.RecoveryHeldPublicationV2) {
		run, err = s.q.GetRunByIDForUser(ctx, store.GetRunByIDForUserParams{ID: runID, UserID: wkr.UserID})
		if errors.Is(err, pgx.ErrNoRows) {
			err = ErrRunNotOwned
		}
		if err == nil && ((run.Kind == "cross_check" && run.ClaimGeneration == 0) || laneMismatch(runID, run.EgressProfileID.Valid, wkr)) {
			err = ErrRunNotOwned
		}
	} else {
		run, err = s.runOwnedByWorker(ctx, runID, wkr)
	}
	if err != nil {
		return heldAdmission{}, err
	}
	if !s.p.HeldPublication || (!slices.Contains(wkr.ProtocolCapabilities, capability.RecoveryHeldPublicationV1) && !slices.Contains(wkr.ProtocolCapabilities, capability.RecoveryHeldPublicationV2)) {
		return heldAdmission{}, &HeldRefusal{Reason: HeldReasonUnsupported}
	}
	rd, ok := s.q.(heldReader)
	if !ok {
		return heldAdmission{}, errors.New("held publication: queries are not wired")
	}
	hold, err := rd.GetHeldPublicationHold(ctx, store.GetHeldPublicationHoldParams{
		RunID: runID, UserID: wkr.UserID, WorkerID: wkr.ID, Generation: req.Generation,
	})
	found := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return heldAdmission{}, fmt.Errorf("held publication hold: %w", err)
	}
	if refusal := heldScope(wkr, run, hold, found, req); refusal != nil {
		return heldAdmission{}, refusal
	}
	adm := heldAdmission{run: run, hold: hold}
	pub, err := rd.GetHeldPublicationByRunGeneration(ctx, store.GetHeldPublicationByRunGenerationParams{RunID: runID, Generation: req.Generation})
	switch {
	case err == nil:
		adm.pub = &pub
	case !errors.Is(err, pgx.ErrNoRows):
		return heldAdmission{}, fmt.Errorf("held publication row: %w", err)
	}
	// Issue #5338: a create already sent still reconciles.
	if adm.pub == nil || !adm.pub.CreateInvokedAt.Valid {
		excluded, err := publicationExcluded(ctx, rd, wkr, run)
		if err != nil {
			return heldAdmission{}, err
		}
		if excluded {
			return heldAdmission{}, &HeldRefusal{Reason: HeldReasonExcludedOrigin}
		}
	}
	return adm, nil
}

// HeldPublishGate is the pre-body gate. It reads no body and makes no forge call unless the
// publication's create was already invoked, in which case the answer is reconcile-only and the
// returned result is non-nil: the caller returns it without reading the body. A nil result with
// a nil error means the request may upload its pack.
func (s *Service) HeldPublishGate(ctx context.Context, wkr store.Worker, runID uuid.UUID, req HeldPublishRequest) (*HeldPublishResult, error) {
	adm, err := s.heldAdmit(ctx, wkr, runID, req)
	if err != nil {
		return nil, err
	}
	if adm.pub == nil {
		return nil, nil
	}
	if !heldIdentityMatches(*adm.pub, adm.hold, wkr, runID, req) {
		return nil, &HeldRefusal{Reason: HeldReasonIdentityChanged}
	}
	if !adm.pub.CreateInvokedAt.Valid {
		return nil, nil
	}
	res := s.heldReconcile(ctx, *adm.pub)
	return &res, nil
}

// heldReconcile reports the publication's state after listing the ref, and records created when
// the ref is at the tip. It never sends a create, never deletes, and never turns an absent ref
// into a terminal state. A listing it cannot make leaves the state as it is, with a retryable
// reason.
func (s *Service) heldReconcile(ctx context.Context, pub store.RunHeldPublication) HeldPublishResult {
	res := heldResult(pub)
	if pub.State != "invoked" && pub.State != "create_unknown" {
		return res
	}
	lctx, cancel := context.WithTimeout(ctx, heldListTimeout)
	defer cancel()
	f, err := s.heldRemote(lctx, pub.RunID)
	if err != nil {
		res.Reason = HeldReasonForgeUnavailable
		return res
	}
	tips, err := s.heldListFn(lctx, f.ListOptions(), pub.Ref)
	if err != nil {
		res.Reason = HeldReasonForgeUnavailable
		return res
	}
	if tips[pub.Ref] != pub.Tip {
		return res
	}
	rec, err := s.heldRecordOutcome(ctx, pub.ID, "created", "", "", time.Time{})
	if err != nil {
		slog.Warn("held publication: recording a reconciled create failed", "run", pub.RunID, "error", secretscrub.Scrub(err.Error()))
		return res
	}
	return heldResult(rec)
}

// heldRecordOutcome is tx2: a CAS on state in (invoked, create_unknown) to the given outcome,
// on a context detached from ctx's cancellation and bounded by heldOutcomeWriteTimeout. When the
// CAS finds no row (another request already recorded an outcome) the current row is returned.
func (s *Service) heldRecordOutcome(ctx context.Context, id uuid.UUID, state, refusal, lastErr string, next time.Time) (store.RunHeldPublication, error) {
	if s.txBeginner == nil {
		return store.RunHeldPublication{}, errors.New("held publication: transactions are not wired")
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), heldOutcomeWriteTimeout)
	defer cancel()
	tx, err := s.txBeginner.Begin(wctx)
	if err != nil {
		return store.RunHeldPublication{}, err
	}
	defer func() { _ = tx.Rollback(wctx) }()
	qt := store.New(tx)
	pub, err := qt.RecordHeldCreateOutcome(wctx, store.RecordHeldCreateOutcomeParams{
		ID: id, State: state,
		RefusalReason: pgtype.Text{String: refusal, Valid: refusal != ""},
		LastError:     pgtype.Text{String: lastErr, Valid: lastErr != ""},
		NextAttemptAt: pgtype.Timestamptz{Time: next, Valid: !next.IsZero()},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		cur, gerr := qt.GetHeldPublication(wctx, id)
		if gerr != nil {
			return store.RunHeldPublication{}, gerr
		}
		return cur, nil
	}
	if err != nil {
		return store.RunHeldPublication{}, err
	}
	if s.heldOutcomeHook != nil {
		if err := s.heldOutcomeHook(); err != nil {
			return store.RunHeldPublication{}, err
		}
	}
	if err := tx.Commit(wctx); err != nil {
		return store.RunHeldPublication{}, err
	}
	return pub, nil
}

// PublishHeld is step A after the body was read. ctx must carry the ONE step-A service deadline
// (HeldServiceBudget, started by the handler after the body read): it covers the pack
// pre-verify, tx1, the push and its read-back. The outcome write (tx2) runs on a detached
// context so a create that outlived ctx is still recorded.
//
// Past admission (heldAdmit), every return logs one "broker publish end" for the "broker publish
// start" that admission earned (publish_trace.go).
func (s *Service) PublishHeld(ctx context.Context, wkr store.Worker, runID uuid.UUID, req HeldPublishRequest, pack []byte) (HeldPublishResult, error) {
	tr := newPublishTrace(publishPathHeld, runID, wkr.ID, len(pack))
	res, err := s.publishHeld(ctx, wkr, runID, req, pack, tr)
	tr.end(tr.heldOutcome(res, err))
	return res, err
}

// publishHeld is PublishHeld's body; it logs tr's start once admission is complete.
func (s *Service) publishHeld(ctx context.Context, wkr store.Worker, runID uuid.UUID, req HeldPublishRequest, pack []byte, tr *publishTrace) (HeldPublishResult, error) {
	adm, err := s.heldAdmit(ctx, wkr, runID, req)
	if err != nil {
		return HeldPublishResult{}, err
	}
	tr.start(adm.run.RepoID)
	coordinates, err := publicationCoordinates(adm.run)
	if err != nil {
		return HeldPublishResult{}, &HeldRefusal{Reason: HeldReasonIdentityChanged}
	}
	var workBranch, checkpointKey string
	if coordinates != nil {
		workBranch, checkpointKey = coordinates.WorkBranch, coordinates.CheckpointKey
	}
	if adm.pub != nil {
		if !heldIdentityMatches(*adm.pub, adm.hold, wkr, runID, req) {
			return HeldPublishResult{}, &HeldRefusal{Reason: HeldReasonIdentityChanged}
		}
		if adm.pub.CreateInvokedAt.Valid {
			return s.heldReconcile(ctx, *adm.pub), nil
		}
	}

	// Pack pre-verify, read-only. Every forge call goes through heldRemote (SSRF gate first).
	rc, err := s.q.GetRunClaimContext(ctx, runID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return HeldPublishResult{}, &HeldRefusal{Reason: HeldReasonForgeUnavailable}
		}
		return HeldPublishResult{}, fmt.Errorf("held publication claim context: %s", secretscrub.Scrub(err.Error()))
	}
	forgeConn, err := s.heldRemote(ctx, runID)
	if err != nil {
		slog.Warn("held publication: forge connection unavailable", "run", runID, "error", secretscrub.Scrub(err.Error()))
		return HeldPublishResult{}, &HeldRefusal{Reason: HeldReasonForgeUnavailable}
	}
	opts := pushbroker.HeldPackOptions{
		RunID: runID, Generation: req.Generation, WorkBranch: workBranch, CheckpointKey: checkpointKey, DefaultBranch: rc.DefaultBranch.String,
		Tip: req.Tip, Pack: pack,
		CIConfigGuard: adm.run.CiConfigGuard, CIConfigPaths: adm.run.CiConfigPaths,
	}
	forgeConn.ApplyTo(&opts)
	prepareCall := tr.brokerCall(publishPhasePrepare)
	opts.OnFetched = prepareCall.onFetched()
	prepared, err := s.heldPrepareFn(ctx, opts)
	prepareCall.end(brokerErrClass(err))
	// A successful preparation owns the open scratch request (its directory and its charge against
	// the budget) until Close. The send never reads that store, so keeping it open only extends the
	// scratch occupancy through the send; every return below, a refusal before the send included,
	// closes it. Close is nil-safe and safe on a zero value, which is what a test seam returns.
	defer prepared.Close()
	if err != nil {
		// The scratch classes come first (busy, then I/O): a disk error is joined with the error the
		// preparation would otherwise have returned, so a definitive sentinel tested first would store a
		// refusal for a transient fault (broker_scratch.go). Busy returns BEFORE heldInvoke, so the
		// request leaves no publication row and no invoke marker; I/O is the retryable refusal below.
		class := brokerScratchClassOf(err)
		if class == brokerScratchBusy {
			logBrokerScratchRefusal(publishPathHeld, runID, adm.run.RepoID, err)
			return HeldPublishResult{}, ErrBrokerScratchBusy
		}
		if class == brokerScratchNone {
			switch {
			case errors.Is(err, pushbroker.ErrPackTooLarge):
				return HeldPublishResult{}, &HeldRefusal{Reason: HeldReasonPackTooLarge}
			case errors.Is(err, pushbroker.ErrPackInvalid), errors.Is(err, pushbroker.ErrInvalidRef):
				return HeldPublishResult{}, &HeldRefusal{Reason: HeldReasonPackInvalid}
			case errors.Is(err, pushbroker.ErrTipMissing):
				return HeldPublishResult{}, &HeldRefusal{Reason: HeldReasonTipMissing}
			case errors.Is(err, pushbroker.ErrCIConfigGuard):
				return HeldPublishResult{}, &HeldRefusal{Reason: HeldReasonCIConfigGuard}
			}
		}
		slog.Warn("held publication: pack pre-verify failed", "run", runID, "error", heldErrText(err, forgeConn.PAT))
		return HeldPublishResult{}, &HeldRefusal{Reason: HeldReasonForgeUnavailable}
	}

	pub, winner, err := s.heldInvoke(ctx, wkr, runID, req)
	if err != nil {
		return HeldPublishResult{}, err
	}
	if !winner {
		return s.heldReconcile(ctx, pub), nil
	}

	// The marker is committed; nothing below can be undone by a rollback.
	if s.heldBeforeSendHook != nil {
		s.heldBeforeSendHook()
	}
	// A settlement observed here suppresses the send but preserves the invocation marker.
	// A failed read also fails closed. Reconciliation owns this unknown outcome; never resend.
	hold, herr := s.q.(heldReader).GetHeldPublicationHold(ctx, store.GetHeldPublicationHoldParams{
		RunID: runID, UserID: wkr.UserID, WorkerID: wkr.ID, Generation: req.Generation,
	})
	if herr != nil || hold.ID != pub.HoldID || hold.State != "open" || !hold.InventoryGuarded ||
		hold.OriginalWorkerID != wkr.ID || hold.LiveWorkerID != pgconv.UUID(wkr.ID) ||
		hold.LiveRunID != pgconv.UUID(runID) || hold.RepoID != pgconv.UUID(pub.RepoID) {
		return heldResult(pub), nil
	}
	sendCall := tr.brokerCall(publishPhaseSend)
	outcome, sendErr := s.heldSendFn(ctx, prepared)
	// The send is over: give the scratch back before the outcome write (which can wait on the
	// database) rather than at return. The deferred Close above is then a no-op.
	prepared.Close()
	sendCall.end(outcome.String())
	var (
		state, refusal, lastErr string
		next                    time.Time
	)
	switch outcome {
	case pushbroker.HeldCreateCreated:
		state = "created"
	case pushbroker.HeldCreateRefused:
		state, refusal = "refused", HeldReasonCreateRefused
	default:
		state, next = "create_unknown", s.now().Add(heldUnknownRetryAfter)
	}
	if sendErr != nil {
		lastErr = heldErrText(sendErr, forgeConn.PAT)
	}
	rec, err := s.heldRecordOutcome(ctx, pub.ID, state, refusal, lastErr, next)
	if err != nil {
		// The row stays invoked: reconcile-only from here on, and never another send.
		slog.Warn("held publication: recording the create outcome failed", "run", runID, "outcome", outcome.String(), "error", secretscrub.Scrub(err.Error()))
		return heldResult(pub), nil
	}
	return heldResult(rec), nil
}

// heldInvoke is tx1: with the worker, run, hold and publication locked in that order it
// re-checks D1, inserts or loads the publication, refuses a different identity, and decides the
// single winner of the create by the rows MarkHeldCreateInvoked affects. The marker is committed
// before it returns. winner is false for every request that did not set the marker.
func (s *Service) heldInvoke(ctx context.Context, wkr store.Worker, runID uuid.UUID, req HeldPublishRequest) (pub store.RunHeldPublication, winner bool, err error) {
	if s.txBeginner == nil {
		return pub, false, errors.New("held publication: transactions are not wired")
	}
	tx, err := s.txBeginner.Begin(ctx)
	if err != nil {
		return pub, false, fmt.Errorf("held publication begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	qt := store.New(tx)
	lockedWorker, err := qt.GetWorkerForUpdate(ctx, wkr.ID)
	if err != nil {
		return pub, false, fmt.Errorf("held publication worker lock: %w", err)
	}
	if lockedWorker.UserID != wkr.UserID {
		return pub, false, ErrRunNotOwned
	}
	wkr = lockedWorker
	if !s.p.HeldPublication || (!slices.Contains(wkr.ProtocolCapabilities, capability.RecoveryHeldPublicationV1) && !slices.Contains(wkr.ProtocolCapabilities, capability.RecoveryHeldPublicationV2)) {
		return pub, false, &HeldRefusal{Reason: HeldReasonUnsupported}
	}
	var run store.Run
	if slices.Contains(wkr.ProtocolCapabilities, capability.RecoveryHeldPublicationV2) {
		run, err = qt.GetRunByIDForUpdate(ctx, runID)
	} else {
		run, err = qt.GetRunOwnedByWorkerForUpdate(ctx, store.GetRunOwnedByWorkerForUpdateParams{ID: runID, WorkerID: pgconv.UUID(wkr.ID)})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return pub, false, ErrRunNotOwned
	}
	if err != nil {
		return pub, false, fmt.Errorf("held publication run lock: %w", err)
	}
	if run.UserID != wkr.UserID || (run.Kind == "cross_check" && run.ClaimGeneration == 0) || laneMismatch(runID, run.EgressProfileID.Valid, wkr) {
		return pub, false, ErrRunNotOwned
	}
	hold, err := qt.GetFinalInventoryHold(ctx, store.GetFinalInventoryHoldParams{
		RunID: runID, UserID: wkr.UserID, WorkerID: wkr.ID, Generation: req.Generation,
	})
	found := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return pub, false, fmt.Errorf("held publication hold lock: %w", err)
	}
	if refusal := heldScope(wkr, run, hold, found, req); refusal != nil {
		return pub, false, refusal
	}
	// Identity comes from the hold and the run, never from the worker.
	pub, err = qt.UpsertHeldPublication(ctx, store.UpsertHeldPublicationParams{
		RunID: runID, Generation: req.Generation, HoldID: hold.ID, UserID: wkr.UserID,
		RepoID: uuid.UUID(hold.RepoID.Bytes), WorkerID: wkr.ID,
		Ref: pushbroker.HeldRef(runID, req.Generation), Tip: req.Tip, CoverageDigest: req.Coverage,
	})
	if err != nil {
		return pub, false, fmt.Errorf("held publication upsert: %w", err)
	}
	if !heldIdentityMatches(pub, hold, wkr, runID, req) {
		return pub, false, &HeldRefusal{Reason: HeldReasonIdentityChanged}
	}
	if !pub.CreateInvokedAt.Valid {
		// Issue #5338: asked again under the run lock; a refusal rolls the new row back.
		excluded, xerr := publicationExcluded(ctx, qt, wkr, run)
		if xerr != nil {
			return pub, false, xerr
		}
		if excluded {
			return pub, false, &HeldRefusal{Reason: HeldReasonExcludedOrigin}
		}
		marked, merr := qt.MarkHeldCreateInvoked(ctx, pub.ID)
		switch {
		case merr == nil:
			pub, winner = marked, true
		case !errors.Is(merr, pgx.ErrNoRows):
			return pub, false, fmt.Errorf("held publication marker: %w", merr)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return pub, false, fmt.Errorf("held publication commit: %w", err)
	}
	return pub, winner, nil
}

// SanitizeHeldText is sanitizeHeldText for callers outside the package (the owner DTOs).
func SanitizeHeldText(s string) string { return sanitizeHeldText(s) }

// heldANSIRe matches CSI and OSC escape sequences (same expression as recovery's ansiSeqRe).
var heldANSIRe = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)")

// heldDropUnsafe DELETES every CSI and OSC escape sequence and unsafe rune: invalid UTF-8, C0/C1 controls
// (newline and tab included), the format (Cf), line and paragraph separator (Zl, Zp) and
// nonspacing mark (Mn) classes, and the zero-width Hangul fillers. It mirrors
// recovery.dropUnsafeRunes; it is copied because recovery's in-package tests import workersvc,
// so importing it here would be a cycle. Deleting, not replacing with a space, is the point: a
// credential split by an invisible character is rejoined, so the redactors that run next see it
// whole instead of two pieces each below their minimum length.
func heldDropUnsafe(s string) string {
	s = heldANSIRe.ReplaceAllString(s, "")
	var b strings.Builder
	for _, r := range s {
		if r == utf8.RuneError || unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Mn) ||
			r == 0x115f || r == 0x1160 || r == 0x3164 || r == 0xffa0 {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// heldRedact makes untrusted text (a remote's ng reason, a transport error) safe to store, log
// and show. Order matters: unsafe runes and ANSI sequences are deleted first, then the exact
// connection PAT (itself cleaned the same way; skipped when empty) is replaced with
// "[redacted]", then secretscrub redacts a recognised secret family, then whitespace runs
// collapse to one space and the result is bounded to heldLastErrorMax runes. A PAT split by an
// invisible or control rune is rejoined and replaced; one split by a visible character (a space)
// or by a CSI whose final byte consumes one of its characters is not.
func heldRedact(s, pat string) string {
	out := heldDropUnsafe(s)
	if p := heldDropUnsafe(pat); p != "" {
		out = strings.ReplaceAll(out, p, "[redacted]")
	}
	out = strings.Join(strings.Fields(secretscrub.Scrub(out)), " ")
	if r := []rune(out); len(r) > heldLastErrorMax {
		out = string(r[:heldLastErrorMax])
	}
	return out
}

// sanitizeHeldText is heldRedact without a connection PAT: it removes unsafe characters and
// scrubs recognised secret families, but cannot know an opaque credential.
func sanitizeHeldText(s string) string { return heldRedact(s, "") }
