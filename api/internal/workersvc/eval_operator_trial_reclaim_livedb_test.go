package workersvc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// eval_operator_trial_reclaim_livedb_test.go is issue #4900's generation-2 reclaim of an organization-funded
// eval trial whose claim finish could not take the definition fence: the finisher releases the undelivered
// claim to queued (keeping the worker and the generation), and the next claim delivers it at generation 2
// with the original wall deadline. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres;
// run via ./e2e/run-store-it.sh.

// wantQueuedRelease asserts the undelivered release: the run is queued at generation gen with the worker
// kept and the claim not released, the trial is still running at the baseline deadline, and nothing settled.
func (f *opEvalClaim) wantQueuedRelease(t *testing.T, gen int64, baseline time.Time) {
	t.Helper()
	run := mustRun(t, f.env, f.runID())
	if run.Status != "queued" || run.ClaimGeneration != gen || run.WorkerID != pgconv.UUID(f.workerID) ||
		run.ClaimReleasedAt.Valid || run.HoldReason.Valid || run.FirstStartedAt.Valid {
		t.Fatalf("released run: status=%s generation=%d worker kept=%t released=%t hold=%v started=%t, want queued at generation %d with the worker kept, unreleased, no hold, never started",
			run.Status, run.ClaimGeneration, run.WorkerID == pgconv.UUID(f.workerID), run.ClaimReleasedAt.Valid, run.HoldReason, run.FirstStartedAt.Valid, gen)
	}
	trial, err := f.env.q.GetEvalTrialByRun(f.env.ctx, f.trial.RunID)
	if err != nil || trial.Status != "running" || !trial.WallDeadlineAt.Valid || !trial.WallDeadlineAt.Time.Equal(baseline) {
		t.Fatalf("trial = %q deadline %v (%v), want running at the baseline deadline %v", trial.Status, trial.WallDeadlineAt, err, baseline)
	}
	if len(f.settled) != 0 {
		t.Fatalf("settlements = %+v, want none", f.settled)
	}
}

func TestEvalOperatorTrialReclaimLiveDB(t *testing.T) {
	t.Run("exhausted fence releases the claim and the reclaim delivers once", func(t *testing.T) {
		defer func(d time.Duration) { finishRunClaimRetryDelay = d }(finishRunClaimRetryDelay)
		finishRunClaimRetryDelay = time.Millisecond
		f := newOpEvalClaim(t)
		ctx := f.env.ctx
		var baseline time.Time
		var gen1Run store.Run
		var gen1Payload *ClaimPayload
		f.svc.claimHooks = &claimTestHooks{
			beforeAssembly: func(_ context.Context, run store.Run) {
				if run.ClaimGeneration != 1 {
					return
				}
				trial, err := f.env.q.GetEvalTrialByRun(ctx, f.trial.RunID)
				if err != nil || !trial.WallDeadlineAt.Valid {
					t.Errorf("deadline after the claim transaction = %v (%v), want stamped", trial.WallDeadlineAt, err)
					return
				}
				baseline = trial.WallDeadlineAt.Time
			},
			afterAssembly: func(_ context.Context, run store.Run, payload *ClaimPayload, assemblyErr error) {
				if run.ClaimGeneration != 1 {
					return
				}
				if assemblyErr != nil || payload == nil {
					t.Errorf("generation-1 assembly = (payload present %t, %v), want the assembled payload", payload != nil, assemblyErr)
				}
				gen1Run, gen1Payload = run, payload
			},
		}
		release := f.d.holdEdit()
		defer release()

		payload, err := f.claim(t)
		if err != nil || payload != nil {
			t.Fatalf("Claim under the held fence = (delivered=%t, %v), want no delivery and no error", payload != nil, err)
		}
		if baseline.IsZero() || gen1Payload == nil {
			t.Fatal("the generation-1 hooks did not capture the baseline deadline and the assembled payload")
		}
		f.gw.wantRequests(t, 0, f.d.plain)
		f.wantQueuedRelease(t, 1, baseline)

		release()
		payload, err = f.claim(t)
		f.wantDelivered(t, payload, err)
		if payload.ClaimGeneration != 2 || payload.EvalTrial == nil || !payload.EvalTrial.WallDeadlineAt.Equal(baseline) {
			t.Fatalf("reclaim payload generation %d deadline %v, want generation 2 at the baseline %v", payload.ClaimGeneration, payload.EvalTrial, baseline)
		}
		f.gw.wantRequests(t, 1, f.d.plain)
		trial, terr := f.env.q.GetEvalTrialByRun(ctx, f.trial.RunID)
		if terr != nil || !trial.WallDeadlineAt.Time.Equal(baseline) {
			t.Fatalf("deadline after the reclaim = %v (%v), want the baseline %v", trial.WallDeadlineAt, terr, baseline)
		}

		// A replay of the generation-1 finish against the generation-2 claim is idle and changes nothing.
		before := mustRun(t, f.env, f.runID())
		replayed, rerr := f.svc.finishRunClaim(ctx, gen1Run, gen1Payload, nil, claimRecoveryIdentity{workerID: f.workerID})
		if rerr != nil || replayed != nil {
			t.Fatalf("generation-1 replay = (delivered=%t, %v), want idle", replayed != nil, rerr)
		}
		after := mustRun(t, f.env, f.runID())
		if after.Status != before.Status || after.ClaimGeneration != 2 || after.UpdatedAt != before.UpdatedAt || len(f.settled) != 0 {
			t.Fatalf("replay changed the run: %s gen %d (was %s), %d settlements", after.Status, after.ClaimGeneration, before.Status, len(f.settled))
		}

		gen2, gen1 := int64(2), int64(1)
		wkr := f.worker(t)
		run, applied, serr := f.svc.SetState(ctx, wkr, f.runID(), StateRequest{State: "running", ClaimGeneration: &gen2})
		if serr != nil || !applied || run.Status != "running" || run.ClaimGeneration != 2 {
			t.Fatalf("generation-2 running report = (%s gen %d, applied %t, %v), want applied", run.Status, run.ClaimGeneration, applied, serr)
		}
		msg := []IncomingMessage{{Seq: 1, Kind: "text", Payload: []byte(`{"text":"hi"}`)}}
		if err := f.svc.AppendMessagesForClaim(ctx, wkr, f.runID(), msg, &gen2); err != nil {
			t.Fatalf("generation-2 append: %v", err)
		}
		msg1 := []IncomingMessage{{Seq: 2, Kind: "text", Payload: []byte(`{"text":"stale"}`)}}
		if err := f.svc.AppendMessagesForClaim(ctx, wkr, f.runID(), msg1, &gen1); !errors.Is(err, ErrStaleClaim) {
			t.Fatalf("generation-1 append err = %v, want ErrStaleClaim", err)
		}
		reason := "boom"
		_, applied, serr = f.svc.SetState(ctx, wkr, f.runID(), StateRequest{State: "failed", FailureReason: &reason, ClaimGeneration: &gen1})
		if applied || !errors.Is(serr, ErrStaleClaim) {
			t.Fatalf("generation-1 terminal report = (applied %t, %v), want ErrStaleClaim", applied, serr)
		}
		if run := mustRun(t, f.env, f.runID()); run.Status != "running" || len(f.settled) != 0 {
			t.Fatalf("after the stale terminal report: run %s with %d settlements, want running and none", run.Status, len(f.settled))
		}
		payload, err = f.claim(t)
		if err != nil || payload != nil {
			t.Fatalf("further Claim = (delivered=%t, %v), want nothing", payload != nil, err)
		}
		f.gw.wantRequests(t, 1, f.d.plain)
	})

	// A worker that cannot take a generation-2 claim is never offered an organization-funded trial, even at
	// generation 0 (ClaimRun's capability gate), so a release could never strand it. Cited coverage of the
	// other half of the gate, a vendor-key trial's initial claim delivering to a worker without the
	// capability: TestEvalTrialVendorBindingClaimLiveDB (new default) and TestEvalTrialClaimLiveDB.
	t.Run("operator-key trial is not claimable without the reclaim capability", func(t *testing.T) {
		f := newOpEvalClaim(t)
		f.env.exec(`UPDATE workers SET protocol_capabilities = array_remove(protocol_capabilities, $2) WHERE id = $1`,
			f.workerID, capability.EvalTrialReclaimV1)
		payload, err := f.claim(t)
		if err != nil || payload != nil {
			t.Fatalf("Claim by a worker without the capability = (delivered=%t, %v), want nothing", payload != nil, err)
		}
		if run := mustRun(t, f.env, f.runID()); run.Status != "queued" || run.ClaimGeneration != 0 {
			t.Fatalf("run = %s generation %d, want untouched queued generation 0", run.Status, run.ClaimGeneration)
		}
		f.env.exec(`UPDATE workers SET protocol_capabilities = array_append(protocol_capabilities, $2) WHERE id = $1`,
			f.workerID, capability.EvalTrialReclaimV1)
		payload, err = f.claim(t)
		f.wantDelivered(t, payload, err)
	})

	t.Run("a failure before the release commits leaves the claim", func(t *testing.T) {
		defer func(d time.Duration) { finishRunClaimRetryDelay = d }(finishRunClaimRetryDelay)
		finishRunClaimRetryDelay = time.Millisecond
		f := newOpEvalClaim(t)
		boom := errors.New("release hook failure")
		f.svc.claimHooks = &claimTestHooks{beforeReleaseCommit: func(context.Context) error { return boom }}
		release := f.d.holdEdit()
		defer release()
		payload, err := f.claim(t)
		if payload != nil || !errors.Is(err, boom) || !isLockNotAvailable(err) {
			t.Fatalf("Claim = (delivered=%t, %v), want no delivery and the contention joined with the hook failure", payload != nil, err)
		}
		run := mustRun(t, f.env, f.runID())
		if run.Status != "claimed" || run.ClaimGeneration != 1 || run.ClaimReleasedAt.Valid || len(f.settled) != 0 {
			t.Fatalf("run = %s generation %d released=%t with %d settlements, want claimed at generation 1, unreleased, none", run.Status, run.ClaimGeneration, run.ClaimReleasedAt.Valid, len(f.settled))
		}
		f.gw.wantRequests(t, 0, f.d.plain)
	})

	t.Run("grant revoked while queued refuses the reclaim", func(t *testing.T) {
		defer func(d time.Duration) { finishRunClaimRetryDelay = d }(finishRunClaimRetryDelay)
		finishRunClaimRetryDelay = time.Millisecond
		f := newOpEvalClaim(t)
		release := f.d.holdEdit()
		defer release()
		if payload, err := f.claim(t); err != nil || payload != nil {
			t.Fatalf("Claim under the held fence = (delivered=%t, %v), want a quiet release", payload != nil, err)
		}
		release()
		f.d.revoke()
		payload, err := f.claim(t)
		f.wantRefused(t, payload, err, "provider_not_granted")
		f.wantContained(t)
	})

	t.Run("registration settles a reclaimed trial and leaves a queued release", func(t *testing.T) {
		defer func(d time.Duration) { finishRunClaimRetryDelay = d }(finishRunClaimRetryDelay)
		finishRunClaimRetryDelay = time.Millisecond
		f := newOpEvalClaim(t)
		ctx := f.env.ctx
		settleOnRegister := func() int {
			t.Helper()
			tx, err := f.env.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			runs, err := f.svc.settleEvalTrialsOnRegister(ctx, tx, f.worker(t))
			if err != nil {
				t.Fatalf("settleEvalTrialsOnRegister: %v", err)
			}
			return len(runs)
		}
		release := f.d.holdEdit()
		defer release()
		if payload, err := f.claim(t); err != nil || payload != nil {
			t.Fatalf("Claim under the held fence = (delivered=%t, %v), want a quiet release", payload != nil, err)
		}
		if n := settleOnRegister(); n != 0 || len(f.settled) != 0 {
			t.Fatalf("registration settled %d runs (%d settlements) against a queued release, want none", n, len(f.settled))
		}
		release()
		payload, err := f.claim(t)
		f.wantDelivered(t, payload, err)
		if n := settleOnRegister(); n != 1 || len(f.settled) != 1 || f.settled[0].reason != evalWorkerLost {
			t.Fatalf("registration settled %d runs with %+v, want the one reclaimed trial as worker_lost", n, f.settled)
		}
	})

	t.Run("the sweep never settles a queued release before its wall", func(t *testing.T) {
		defer func(d time.Duration) { finishRunClaimRetryDelay = d }(finishRunClaimRetryDelay)
		finishRunClaimRetryDelay = time.Millisecond
		f := newOpEvalClaim(t)
		ctx := f.env.ctx
		// The stamped deadline is immutable, so the wall is shortened before the first claim stamps it.
		f.env.exec(`UPDATE evals SET trial_wall_seconds = 5 WHERE id = $1`, f.trial.EvalID)
		stale := pgtype.Interval{Microseconds: time.Minute.Microseconds(), Valid: true}
		var picked []evalSweepCandidate
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, run store.Run, _ *ClaimPayload, _ error) {
			if run.ClaimGeneration != 1 {
				return
			}
			// The claim is held at generation 1 with its worker silent: a stale-heartbeat candidate.
			f.env.exec(`UPDATE workers SET last_heartbeat_at = now() - interval '1 hour' WHERE id = $1`, f.workerID)
			var err error
			if picked, err = f.svc.evalSweepCandidates(ctx, stale); err != nil {
				t.Errorf("evalSweepCandidates: %v", err)
			}
		}}
		release := f.d.holdEdit()
		defer release()
		if payload, err := f.claim(t); err != nil || payload != nil {
			t.Fatalf("Claim under the held fence = (delivered=%t, %v), want a quiet release", payload != nil, err)
		}
		if len(picked) != 1 || picked[0].runID != f.runID() {
			t.Fatalf("candidates before the release = %+v, want the claimed trial", picked)
		}
		run, applied, err := f.svc.sweepEvalTrial(ctx, picked[0], stale)
		if err != nil || applied || run.Status != "queued" || len(f.settled) != 0 {
			t.Fatalf("sweep of the released candidate = (%s, applied %t, %v) with %d settlements, want unapplied", run.Status, applied, err, len(f.settled))
		}
		again, err := f.svc.evalSweepCandidates(ctx, stale)
		if err != nil || len(again) != 0 {
			t.Fatalf("candidates for a queued release inside its wall = %+v (%v), want none", again, err)
		}

		// Past its wall the release is settled, and only then.
		trial, terr := f.env.q.GetEvalTrialByRun(ctx, f.trial.RunID)
		if terr != nil || !trial.WallDeadlineAt.Valid {
			t.Fatalf("trial deadline = %v (%v), want stamped", trial.WallDeadlineAt, terr)
		}
		time.Sleep(time.Until(trial.WallDeadlineAt.Time) + 100*time.Millisecond)
		again, err = f.svc.evalSweepCandidates(ctx, stale)
		if err != nil || len(again) != 1 || again[0].runID != f.runID() {
			t.Fatalf("candidates for a queued release past its wall = %+v (%v), want the trial", again, err)
		}
		run, applied, err = f.svc.sweepEvalTrial(ctx, again[0], stale)
		if err != nil || !applied || run.Status != "failed" || len(f.settled) != 1 ||
			f.settled[0].status != "failed" || f.settled[0].reason != evalWallExceeded {
			t.Fatalf("sweep past the wall = (%s, applied %t, %v) with %+v, want failed/wall_exceeded", run.Status, applied, err, f.settled)
		}
	})

	t.Run("health names the reclaim capability for an organization-funded trial", func(t *testing.T) {
		f := newOpEvalClaim(t)
		reason := func() string {
			return f.svc.queuedReason(f.env.ctx, time.Now(), store.ListActiveRunsForHealthRow{
				ID: f.runID(), UserID: f.userID, Kind: runkind.EvalTrial,
				ModelProviderKeyMode: pgtype.Text{String: providerKeyModeOperator, Valid: true},
			}, healthThresholds{custodyLimitOK: true, custodyLimit: 10})
		}
		f.env.exec(`UPDATE workers SET protocol_capabilities = array_remove(protocol_capabilities, $2) WHERE id = $1`,
			f.workerID, capability.EvalTrialReclaimV1)
		if got := reason(); got != reasonNoEvalTrialReclaimWorker {
			t.Fatalf("queued reason without the capability = %q, want %q", got, reasonNoEvalTrialReclaimWorker)
		}
		f.env.exec(`UPDATE workers SET protocol_capabilities = array_append(protocol_capabilities, $2) WHERE id = $1`,
			f.workerID, capability.EvalTrialReclaimV1)
		if got := reason(); got == reasonNoEvalTrialReclaimWorker || got == reasonNoEvalTrialCapableWorker {
			t.Fatalf("queued reason with a capable worker = %q, want neither eval capability reason", got)
		}
	})
}

// releaseCodexTrialUnderEdit drives the first claim into real definition-row contention and captures
// the undelivered assembly for the reclaim assertions.
func (f *opEvalClaim) releaseCodexTrialUnderEdit(t *testing.T) (store.Run, *ClaimPayload) {
	t.Helper()
	defer func(d time.Duration) { finishRunClaimRetryDelay = d }(finishRunClaimRetryDelay)
	finishRunClaimRetryDelay = time.Millisecond
	release := f.d.holdEdit()
	defer release()
	defer func() { f.svc.claimHooks = nil }()

	var abandonedRun store.Run
	var abandonedPayload *ClaimPayload
	f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, run store.Run, p *ClaimPayload, err error) {
		if err != nil || p == nil || p.EvalTrial == nil || p.Secrets.Provider == nil {
			t.Fatalf("generation-1 assembly missing trial or provider: %v", err)
		}
		if run.ClaimGeneration != 1 || p.EvalTrial.WallDeadlineAt.IsZero() || p.Secrets.Provider.Credential != f.d.plain {
			t.Fatal("generation-1 assembly did not carry the original wall and opened key")
		}
		assertOrganizationEvalSignal(t, p, f.d)
		abandonedRun, abandonedPayload = run, p
	}}

	ctx, cancel := context.WithTimeout(f.env.ctx, 5*time.Second)
	defer cancel()
	p, err := f.svc.Claim(ctx, f.worker(t), nil)
	f.gw.workerSends(t, p)
	if p != nil || err != nil || abandonedPayload == nil {
		t.Fatalf("claim under held edit: assembled=%t delivered=%t error=%v, want assembled and quietly released",
			abandonedPayload != nil, p != nil, err)
	}
	fences := f.trace.named(evalFenceMarker)
	if len(fences) != finishRunClaimAttempts {
		t.Fatalf("definition fence attempts=%d, want %d", len(fences), finishRunClaimAttempts)
	}
	for i, r := range fences {
		if !isLockNotAvailable(r.err) {
			t.Fatalf("definition fence attempt %d: error=%v, want SQLSTATE 55P03", i+1, r.err)
		}
	}
	if reads, opens := sinkReads(f.trace), sinkOpens(f.trace); reads != 1 || opens != 1 {
		t.Fatalf("abandoned claim made %d key reads (%d matched), want one open", reads, opens)
	}
	f.gw.wantRequests(t, 0, f.d.plain)
	f.wantQueuedRelease(t, 1, abandonedPayload.EvalTrial.WallDeadlineAt)
	return abandonedRun, abandonedPayload
}

func TestCodexOrganizationEvalTrialReclaimLiveDB(t *testing.T) {
	t.Run("same worker reclaims at the original wall", func(t *testing.T) {
		f := newOpEvalClaimFor(t, harnessCodex)
		abandonedRun, abandonedPayload := f.releaseCodexTrialUnderEdit(t)
		wall := abandonedPayload.EvalTrial.WallDeadlineAt

		owner := f.worker(t)
		peerID := seedSnapshotWorker(t, f.env, f.userID, "nonce-"+uuid.NewString())
		f.env.exec(`UPDATE workers SET protocol_capabilities=$2 WHERE id=$1`, peerID, owner.ProtocolCapabilities)
		// Expire ordinary affinity while keeping the wall and Codex claim provenance intact.
		f.env.exec(`UPDATE runs SET updated_at=$2 WHERE id=$1`,
			f.runID(), f.svc.now().Add(-f.svc.p.WorkerAffinityCeiling-time.Minute))
		p, err := f.svc.Claim(f.env.ctx, wkrRow(t, f.env, peerID), nil)
		f.gw.workerSends(t, p)
		if p != nil || err != nil {
			t.Fatalf("claim by equally capable peer past affinity: delivered=%t error=%v, want idle", p != nil, err)
		}
		f.wantQueuedRelease(t, 1, wall)
		f.gw.wantRequests(t, 0, f.d.plain)

		p, err = f.claim(t)
		f.wantDelivered(t, p, err)
		assertOrganizationEvalSignal(t, p, f.d)
		if p.ClaimGeneration != 2 || !p.EvalTrial.WallDeadlineAt.Equal(wall) {
			t.Fatalf("reclaim generation=%d wall=%v, want generation 2 at %v", p.ClaimGeneration, p.EvalTrial.WallDeadlineAt, wall)
		}
		trial, err := f.env.q.GetEvalTrialByRun(f.env.ctx, f.trial.RunID)
		if err != nil || trial.Status != "running" || !trial.WallDeadlineAt.Valid || !trial.WallDeadlineAt.Time.Equal(wall) {
			t.Fatalf("reclaimed trial: status=%q wall=%v error=%v, want running at %v", trial.Status, trial.WallDeadlineAt, err, wall)
		}

		identity := claimRecoveryIdentity{workerID: owner.ID, workerRegistration: owner.SnapshotRegisterNonce}
		p, err = f.svc.finishRunClaim(f.env.ctx, abandonedRun, abandonedPayload, nil, identity)
		if p != nil || err != nil {
			t.Fatalf("replayed abandoned finish: delivered=%t error=%v, want idle", p != nil, err)
		}
		run := mustRun(t, f.env, f.runID())
		if run.Status != "claimed" || run.ClaimGeneration != 2 || len(f.settled) != 0 {
			t.Fatalf("after stale finish: status=%s generation=%d settlements=%d, want claimed at 2", run.Status, run.ClaimGeneration, len(f.settled))
		}
		f.gw.wantRequests(t, 1, f.d.plain)
		f.wantContained(t)
	})

	t.Run("grant revoked between release and reclaim", func(t *testing.T) {
		f := newOpEvalClaimFor(t, harnessCodex)
		other := f.otherGrantee(t)
		f.releaseCodexTrialUnderEdit(t)
		f.d.revoke()
		f.wantStillGranted(t, other)

		p, err := f.claim(t)
		f.wantRefused(t, p, err, "provider_not_granted")
		run := mustRun(t, f.env, f.runID())
		if run.ClaimGeneration != 2 || sinkReads(f.trace) != 1 {
			t.Fatalf("refused reclaim: generation=%d cumulative key reads=%d, want generation 2 and only the abandoned claim's read",
				run.ClaimGeneration, sinkReads(f.trace))
		}
		f.wantContained(t)
	})

	t.Run("first_started_at alone prevents reclaim", func(t *testing.T) {
		f := newOpEvalClaimFor(t, harnessCodex)
		f.releaseCodexTrialUnderEdit(t)
		// Keep the real queued release, its valid provenance, grant and worker. Change only first_started_at.
		f.env.exec(`UPDATE runs SET first_started_at=clock_timestamp() WHERE id=$1`, f.runID())
		before := mustRun(t, f.env, f.runID())
		if !before.FirstStartedAt.Valid || before.StopKind.Valid {
			t.Fatal("expected a started, unstopped queued release")
		}
		p, err := f.claim(t)
		if p != nil || err != nil {
			t.Fatalf("claim of previously started trial: delivered=%t error=%v, want idle", p != nil, err)
		}
		after := mustRun(t, f.env, f.runID())
		if after.Status != before.Status || after.ClaimGeneration != before.ClaimGeneration ||
			after.UpdatedAt != before.UpdatedAt || sinkReads(f.trace) != 1 || len(f.settled) != 0 {
			t.Fatalf("started trial changed on poll: status=%s generation=%d key reads=%d settlements=%d",
				after.Status, after.ClaimGeneration, sinkReads(f.trace), len(f.settled))
		}
		f.gw.wantRequests(t, 0, f.d.plain)
	})
}
