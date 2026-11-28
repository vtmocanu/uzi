package workersvc

import (
	"context"
	"encoding/json"
	"errors"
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
	pf.rotate()
	return admitEvalCandidateForClaim(t, pf.cdFix, store.CreateEvalCandidateParams{
		Label: "a", Harness: "claude", Model: "haiku", Effort: "medium", Trials: 1,
		ProviderID: pgconv.UUID(pf.provider), ProviderRevision: pgtype.Int4{Int32: 1, Valid: true},
		ProviderKeyMode: pgconv.TextOrNull("user_key"), ProviderKeySecretID: pgconv.UUID(pf.key),
		ProviderKeyRev: pgtype.Int8{Int64: pf.keyRev(t), Valid: true},
	})
}

func admitEvalCandidateForClaim(t *testing.T, fx *cdFix, params store.CreateEvalCandidateParams) store.EvalTrial {
	t.Helper()
	ctx := fx.env.ctx
	tx, err := fx.env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := store.LockSecretMutationShared(ctx, tx, fx.userID); err != nil {
		t.Fatal(err)
	}
	q := fx.env.q.WithTx(tx)
	eval, err := q.CreateEval(ctx, store.CreateEvalParams{
		OwnerUserID: fx.userID, RepoID: fx.repoID, IdempotencyKey: "trial-fixture",
		IssueIid: 42, IssueTitle: "frozen title", IssueBody: "frozen body",
		IssueDigest: strings.Repeat("b", 64), BaseSha: strings.Repeat("a", 40),
		MaxTrials: 1, TrialWallSeconds: 7200, AdmissionSummary: []byte("{}"),
	})
	if err != nil {
		t.Fatal(err)
	}
	params.EvalID = eval.ID
	candidate, err := q.CreateEvalCandidate(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	trial, err := q.CreateEvalTrial(ctx, store.CreateEvalTrialParams{CandidateID: candidate.ID, Ordinal: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.ConfirmEval(ctx, store.ConfirmEvalParams{
		ID: eval.ID, OwnerUserID: fx.userID, Revision: eval.Revision,
	}); err != nil {
		t.Fatal(err)
	}
	trial, err = q.AdmitEvalTrial(ctx, store.AdmitEvalTrialParams{TrialID: trial.ID, OwnerUserID: fx.userID})
	if err != nil {
		t.Fatal(err)
	}
	if candidate.VendorSecretID.Valid {
		if err := fx.svc.BindEvalVendorCredential(ctx, q, fx.userID, uuid.UUID(trial.RunID.Bytes), candidate); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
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

func TestEvalVendorCodexPoolBudgetLiveDB(t *testing.T) {
	pf := newPCFix(t)
	ctx := pf.env.ctx
	pf.env.exec("UPDATE users SET codex_account_mode = 'auto' WHERE id = $1", pf.userID)
	pf.env.exec(`INSERT INTO user_secrets (user_id, kind, label, ciphertext, sealed_with, auto_eligible)
		SELECT $1, 'codex_auth', 'pool-fixture-' || i, decode('01','hex'), 'master', true
		FROM generate_series(1, 1025) i`, pf.userID)
	withinBudget, err := pf.env.q.EvalCodexPoolWithinBudget(ctx, pf.userID)
	if err != nil || !withinBudget.Valid || withinBudget.Bool {
		t.Fatalf("oversize pool budget=%v err=%v", withinBudget, err)
	}
	if _, err := pf.svc.ResolveEvalVendorCredential(ctx, pf.env.q, pf.userID, HarnessCodex); !errors.Is(err, ErrNoCredentialForHarness) {
		t.Fatalf("oversize pool credential resolution: %v", err)
	}
	pf.env.exec("UPDATE user_secrets SET auto_eligible = false WHERE user_id = $1 AND label = 'pool-fixture-1025'", pf.userID)
	if withinBudget, err := pf.env.q.EvalCodexPoolWithinBudget(ctx, pf.userID); err != nil || !withinBudget.Valid || withinBudget.Bool {
		t.Fatalf("non-pooled alias also counts towards scoring budget: %v, %v", withinBudget, err)
	}
	pf.env.exec("DELETE FROM user_secrets WHERE user_id = $1 AND label = 'pool-fixture-1025'", pf.userID)
	if withinBudget, err := pf.env.q.EvalCodexPoolWithinBudget(ctx, pf.userID); err != nil || !withinBudget.Valid || !withinBudget.Bool {
		t.Fatalf("boundary pool budget=%v err=%v", withinBudget, err)
	}
}

func TestEvalTrialProviderRefusalFailsLiveDB(t *testing.T) {
	for _, when := range []string{"before assembly", "after assembly"} {
		t.Run(when, func(t *testing.T) {
			pf := newPCFix(t)
			trial := admitEvalTrialForClaim(t, pf)
			enableEvalClaim(pf)
			stubEvalClaimRefusal(t, pf.svc, "provider_binding_stale")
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

func stubEvalClaimRefusal(t *testing.T, svc *Service, reasonFragment string) {
	t.Helper()
	svc.SetEvalTrialSettler(func(ctx context.Context, tx pgx.Tx, _ store.Worker, _ store.Eval, trial store.EvalTrial, run store.Run, status, reason string) error {
		if status != "failed" || !strings.Contains(reason, reasonFragment) {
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
}

func TestEvalTrialVendorBindingClaimLiveDB(t *testing.T) {
	for _, harness := range []Harness{HarnessClaude, HarnessCodex} {
		t.Run(string(harness), func(t *testing.T) {
			for _, scenario := range []string{"new default", "deleted before assembly", "enablement changed after assembly"} {
				t.Run(scenario, func(t *testing.T) {
					testEvalVendorBindingClaim(t, harness, scenario)
				})
			}
		})
	}
}

func testEvalVendorBindingClaim(t *testing.T, harness Harness, scenario string) {
	t.Helper()
	fx := newCDFix(t)
	ctx := fx.env.ctx
	original, replacement, mode, model := fx.defTok, fx.otherTok, evalClaudeAuthMode, "haiku"
	caps := []string{capability.EvalTrialV1}
	const originalKey = "eval-original-key"
	if harness == HarnessCodex {
		original = fx.env.seedStaticAPIKey(t, fx.userID, "original", originalKey)
		replacement = fx.env.seedStaticAPIKey(t, fx.userID, "replacement", "eval-replacement-key")
		makeCodexDefault(t, fx.env, original)
		mode, model = codexAuthModeAPIKey, "gpt-6-sol"
		caps = append(caps, capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3)
	}
	trial := admitEvalCandidateForClaim(t, fx, store.CreateEvalCandidateParams{
		Label: "a", Harness: string(harness), Model: model, Effort: "medium", Trials: 1,
		VendorSecretID: pgconv.UUID(original), VendorAuthMode: pgconv.TextOrNull(mode),
		VendorEnablementRev: pgtype.Int8{Int64: 0, Valid: true},
	})
	fx.env.exec(`UPDATE workers SET protocol_capabilities = protocol_capabilities || $2::text[] WHERE id = $1`, fx.workerID, caps)
	fx.env.exec(`UPDATE user_secrets SET is_default=false WHERE id=$1`, original)
	fx.env.exec(`UPDATE user_secrets SET is_default=true WHERE id=$1`, replacement)
	const reason = "eval vendor binding stale"
	stubEvalClaimRefusal(t, fx.svc, reason)
	switch scenario {
	case "deleted before assembly":
		fx.env.exec(`DELETE FROM user_secrets WHERE id=$1`, original)
	case "enablement changed after assembly":
		fx.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, payload *ClaimPayload, err error) {
			if err != nil || payload == nil {
				t.Fatalf("assembly before enablement change: payload=%t err=%v", payload != nil, err)
			}
			fx.setEnabled(original, false)
			fx.setEnabled(original, true)
		}}
	}
	payload, err := fx.svc.Claim(ctx, fx.worker(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	run := mustRun(t, fx.env, uuid.UUID(trial.RunID.Bytes))
	if scenario == "new default" {
		if payload == nil {
			t.Fatal("claim did not return a payload")
		}
		if harness == HarnessClaude && (payload.Secrets.AnthropicOAuthToken == "" || run.AnthropicSecretID != pgconv.UUID(original)) ||
			harness == HarnessCodex && (payload.Secrets.Codex == nil || payload.Secrets.Codex.AccessToken != originalKey) {
			t.Fatal("claim did not spend the draft's alias")
		}
		return
	}
	if payload != nil || run.Status != "failed" || run.FailOrigin.String != "credential_unavailable" ||
		!run.ClaimReleasedAt.Valid || !strings.Contains(run.FailureReason.String, reason) {
		t.Fatalf("stale claim: payload=%t status=%s origin=%s reason=%s",
			payload != nil, run.Status, run.FailOrigin.String, run.FailureReason.String)
	}
}
