package workersvc

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func admitEvalTrialForClaim(t *testing.T, pf *pcFix) store.EvalTrial {
	t.Helper()
	ctx, q := pf.env.ctx, pf.env.q
	eval, err := q.CreateEval(ctx, store.CreateEvalParams{
		OwnerUserID: pf.userID, RepoID: pf.repoID, IdempotencyKey: "trial-fixture",
		IssueIid: 42, IssueTitle: "frozen title", IssueBody: "frozen body",
		IssueDigest: strings.Repeat("b", 64), BaseSha: strings.Repeat("a", 40),
		MaxTrials: 1, TrialWallSeconds: 7200, AdmissionSummary: []byte("{}"),
	})
	if err != nil {
		t.Fatal(err)
	}
	pf.rotate()
	candidate, err := q.CreateEvalCandidate(ctx, store.CreateEvalCandidateParams{
		EvalID: eval.ID, Label: "a", Harness: "claude", Model: "haiku", Effort: "medium", Trials: 1,
		ProviderID: pgconv.UUID(pf.provider), ProviderRevision: pgtype.Int4{Int32: 1, Valid: true},
		ProviderKeyMode: pgconv.TextOrNull("user_key"), ProviderKeySecretID: pgconv.UUID(pf.key),
		ProviderKeyRev: pgtype.Int8{Int64: pf.keyRev(t), Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	trial, err := q.CreateEvalTrial(ctx, store.CreateEvalTrialParams{CandidateID: candidate.ID, Ordinal: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.ConfirmEval(ctx, store.ConfirmEvalParams{
		ID: eval.ID, OwnerUserID: pf.userID, Revision: eval.Revision,
	}); err != nil {
		t.Fatal(err)
	}
	trial, err = q.AdmitEvalTrial(ctx, store.AdmitEvalTrialParams{TrialID: trial.ID, OwnerUserID: pf.userID})
	if err != nil {
		t.Fatal(err)
	}
	return trial
}

func enableEvalClaim(pf *pcFix) {
	pf.env.exec(`UPDATE workers SET protocol_capabilities = array_append(protocol_capabilities, $2) WHERE id = $1`,
		pf.workerID, capability.EvalTrialV1)
}

func TestEvalTrialClaimLiveDB(t *testing.T) {
	pf := newPCFix(t)
	trial := admitEvalTrialForClaim(t, pf)
	id := uuid.UUID(trial.RunID.Bytes)
	ctx := pf.env.ctx
	if payload, err := pf.svc.Claim(ctx, pf.worker(t), nil); err != nil || payload != nil {
		t.Fatalf("legacy worker claim: payload=%t err=%v", payload != nil, err)
	}
	if reason := pf.svc.queuedReason(ctx, time.Now(), store.ListActiveRunsForHealthRow{
		ID: id, UserID: pf.userID, Kind: runkind.EvalTrial,
	}, healthThresholds{custodyLimitOK: true, custodyLimit: 10}); reason != "no worker that supports eval trials is online" {
		t.Fatalf("queued health reason = %q", reason)
	}
	enableEvalClaim(pf)
	payload, err := pf.svc.Claim(ctx, pf.worker(t), nil)
	if err != nil || payload == nil {
		t.Fatalf("capable worker claim: payload=%t err=%v", payload != nil, err)
	}
	run := mustRun(t, pf.env, id)
	stamped, err := pf.env.q.GetEvalTrialByRun(ctx, trial.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if payload.RunID != id.String() || payload.EvalTrial == nil || payload.EvalTrial.BaseSHA != trial.BaseSha ||
		!run.ClaimedAt.Valid || run.FirstStartedAt.Valid || !stamped.DeadlineAt.Valid ||
		!stamped.DeadlineAt.Time.Equal(run.ClaimedAt.Time.Add(2*time.Hour)) ||
		!payload.EvalTrial.WallDeadlineAt.Equal(stamped.DeadlineAt.Time) {
		t.Fatal("claim did not return the pinned base and deadline stamped at claim")
	}
	if payload.Secrets.ForgePAT != "" || payload.Secrets.ForgeFetchPAT == "" || payload.Repo.CloneURL == "" ||
		payload.IssueIID != nil || payload.IssueTitle != "frozen title" || payload.IssueDescription != "frozen body" {
		t.Fatal("claim did not separate fetch credentials or preserve the frozen clone and issue context")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	wire := string(raw)
	for _, field := range []string{`"forge_pat":""`, `"forge_fetch_pat":`, `"eval_trial":{`, `"base_sha":`, `"wall_deadline_at":`} {
		if !strings.Contains(wire, field) {
			t.Errorf("claim wire missing %s", field)
		}
	}
	for _, field := range []string{`"memory":`, `"decisions_memo":`} {
		if strings.Contains(wire, field) {
			t.Errorf("claim wire includes %s", field)
		}
	}
}

func TestEvalTrialProviderRefusalFailsLiveDB(t *testing.T) {
	for _, when := range []string{"before assembly", "after assembly"} {
		t.Run(when, func(t *testing.T) {
			pf := newPCFix(t)
			trial := admitEvalTrialForClaim(t, pf)
			enableEvalClaim(pf)
			pf.svc.SetEvalTrialSettler(func(ctx context.Context, tx pgx.Tx, _ store.Worker, _ store.Eval, trial store.EvalTrial, run store.Run, status, reason string) error {
				if status != "failed" || !strings.Contains(reason, "provider_binding_stale") {
					t.Fatalf("claim refusal settlement = %s / %s", status, reason)
				}
				_, err := tx.Exec(ctx, `UPDATE runs SET status = 'failed', failure_reason = $2,
				    finished_at = now(), claim_released_at = now() WHERE id = $1`, run.ID, reason)
				if err != nil {
					return err
				}
				_, err = tx.Exec(ctx, `UPDATE eval_trials SET status = $2, finished_at = now(),
				    usage_finalized_at = now(), usage_snapshot = '{}', cost_status = 'unreported'
				    WHERE id = $1`, trial.ID, status)
				return err
			})
			if when == "before assembly" {
				pf.rotate()
			} else {
				pf.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, _ *ClaimPayload, err error) {
					if err != nil {
						t.Fatalf("assembly before refusal: %v", err)
					}
					pf.rotate()
				}}
			}
			payload, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
			if err != nil || payload != nil {
				t.Fatalf("refused trial claim: payload=%t err=%v", payload != nil, err)
			}
			run := mustRun(t, pf.env, uuid.UUID(trial.RunID.Bytes))
			settled, err := pf.env.q.GetEvalTrialByRun(pf.env.ctx, trial.RunID)
			if err != nil || settled.Status != "failed" || !settled.UsageFinalizedAt.Valid || !run.ClaimReleasedAt.Valid {
				t.Fatalf("refusal left trial or claim open: trial=%s err=%v", settled.Status, err)
			}
			if run.Status != "failed" || run.HoldReason.Valid || run.FailOrigin.String != "credential_unavailable" ||
				!strings.Contains(run.FailureReason.String, "provider_binding_stale") {
				t.Fatalf("refused trial was not failed terminally: status=%s hold=%v origin=%v reason=%v",
					run.Status, run.HoldReason, run.FailOrigin, run.FailureReason)
			}
		})
	}
}
