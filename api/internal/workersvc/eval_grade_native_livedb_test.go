package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const gradeFixtureKey = "grade-fixture-api-key"

func seedNativeGrade(t *testing.T, f *cdFix, harness string) (runID, aliasID uuid.UUID) {
	t.Helper()
	e := f.env
	runID = uuid.New()
	aliasID, mode := f.defTok, evalClaudeAuthMode
	caps := []string{capability.EvalGradeV1}
	if harness == harnessCodex {
		aliasID, mode = e.seedStaticAPIKey(t, f.userID, "grader", gradeFixtureKey), codexAuthModeAPIKey
		caps = append(caps, capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexRuntimeV4)
	}
	e.exec("UPDATE workers SET protocol_capabilities=protocol_capabilities || $2::text[] WHERE id=$1", f.workerID, caps)
	e.exec(`INSERT INTO runs (id, user_id, repo_id, kind, issue_title, issue_description, status, report_only, harness)
		VALUES ($1,$2,$3,'eval_grade','Grade fixture','','queued',true,$4)`, runID, f.userID, f.repoID, harness)
	if harness == harnessCodex {
		if err := f.svc.FreezeCodexBinding(e.ctx, f.userID, runID, aliasID, mode); err != nil {
			t.Fatal(err)
		}
	} else {
		e.exec("UPDATE runs SET credential_override_mode='pinned', credential_override_secret_id=$2 WHERE id=$1", runID, aliasID)
	}
	seedNativeGradeLedger(t, e, f.userID, f.repoID, runID, gradeVendorPin{Secret: aliasID, Mode: mode})
	return runID, aliasID
}

func seedNativeGradeLedger(t *testing.T, e codexTestEnv, owner, repo, runID uuid.UUID, binding gradeVendorPin) {
	t.Helper()
	pin, err := json.Marshal(binding) //nolint:gosec // The pin contains a fixture UUID, auth mode and revision.
	if err != nil {
		t.Fatal(err)
	}
	e.exec(`WITH parent AS (
		INSERT INTO evals (owner_user_id, repo_id, idempotency_key, issue_iid, issue_title, issue_body,
			issue_digest, base_sha, max_trials, admission_summary, status, confirmed_at, grade_config)
		VALUES ($1,$2,'native-grade',1,'fixture','',repeat('b',64),repeat('a',40),1,'{}','grading',now(),$4)
		RETURNING id,base_sha
	), candidate AS (
		INSERT INTO eval_candidates (eval_id,label,harness,model,effort,trials)
		SELECT id,'a','claude','haiku','medium',1 FROM parent RETURNING id,eval_id
	), trial AS (
		INSERT INTO eval_trials (eval_id,candidate_id,ordinal,base_sha,status,finished_at)
		SELECT p.id,c.id,1,p.base_sha,'completed',now() FROM parent p JOIN candidate c ON c.eval_id=p.id
		RETURNING id,eval_id
	)
	INSERT INTO eval_gradings (eval_id,trial_id,reviewer,run_id,deadline_at)
	SELECT eval_id,id,'lead',$3,clock_timestamp()+interval '15 minutes' FROM trial`, owner, repo, runID, pin)
	t.Cleanup(func() { e.exec("DELETE FROM eval_gradings WHERE run_id=$1", runID) })
}

type gradeCiphertextHook struct {
	*store.Queries
	beforeRead func() error
}

func (q gradeCiphertextHook) GetUserSecretCiphertextByID(ctx context.Context, arg store.GetUserSecretCiphertextByIDParams) (store.GetUserSecretCiphertextByIDRow, error) {
	if err := q.beforeRead(); err != nil {
		return store.GetUserSecretCiphertextByIDRow{}, err
	}
	return q.Queries.GetUserSecretCiphertextByID(ctx, arg)
}

func TestEvalGradeNativeClaimAssemblyLiveDB(t *testing.T) {
	readErr := errors.New("transient ciphertext lookup failure")
	for _, tc := range []struct {
		name, harness string
		wantErr       error
	}{
		{name: "claude alias disabled", harness: harnessClaude},
		{name: "claude alias rotated during open", harness: harnessClaude},
		{name: "claude alias disabled during open", harness: harnessClaude},
		{name: "codex alias disabled", harness: harnessCodex},
		{name: "claude ciphertext missing", harness: harnessClaude},
		{name: "claude ciphertext lookup failed", harness: harnessClaude, wantErr: readErr},
		{name: "registration changed before recording failure", harness: harnessClaude, wantErr: pgx.ErrNoRows},
		{name: "run started before recording failure", harness: harnessClaude, wantErr: errClaimRecoveryStale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCDFix(t)
			runID, aliasID := seedNativeGrade(t, f, tc.harness)
			switch tc.name {
			case "claude alias disabled", "codex alias disabled":
				f.setEnabled(aliasID, false)
			case "claude alias rotated during open", "claude alias disabled during open":
				sealed, err := f.env.box.Seal([]byte("rotated-grade-fixture"))
				if err != nil {
					t.Fatal(err)
				}
				f.svc.q = gradeCiphertextHook{f.env.q, func() error {
					ctx := f.env.ctx
					tx, err := f.env.pool.Begin(ctx)
					if err != nil {
						return err
					}
					defer func() { _ = tx.Rollback(ctx) }()
					if err := store.LockSecretMutation(ctx, tx, f.userID); err != nil {
						return err
					}
					q := store.New(tx)
					if tc.name == "claude alias rotated during open" {
						_, err = q.RotateUserSecret(ctx, store.RotateUserSecretParams{
							ID: aliasID, UserID: f.userID, Ciphertext: sealed, SealedWith: "master",
						})
					} else {
						_, err = q.SetSecretEnablement(ctx, store.SetSecretEnablementParams{ID: aliasID, UserID: f.userID, Enabled: false})
					}
					if err != nil {
						return err
					}
					return tx.Commit(ctx)
				}}
			case "claude ciphertext missing":
				f.svc.q = gradeCiphertextHook{f.env.q, func() error { return pgx.ErrNoRows }}
			case "claude ciphertext lookup failed":
				f.svc.q = gradeCiphertextHook{f.env.q, func() error { return readErr }}
			case "registration changed before recording failure":
				f.svc.q = gradeCiphertextHook{f.env.q, func() error {
					f.env.exec("UPDATE workers SET snapshot_register_nonce=$2 WHERE id=$1", f.workerID, uuid.NewString())
					return pgx.ErrNoRows
				}}
			case "run started before recording failure":
				f.svc.q = gradeCiphertextHook{f.env.q, func() error {
					f.env.exec("UPDATE runs SET status='running' WHERE id=$1", runID)
					return pgx.ErrNoRows
				}}
			}
			payload, err := f.svc.Claim(f.env.ctx, f.worker(t), nil)
			if payload != nil || !errors.Is(err, tc.wantErr) {
				t.Fatalf("claim delivered payload=%t, error=%v, want no payload, error=%v", payload != nil, err, tc.wantErr)
			}
			run := mustRun(t, f.env, runID)
			if run.ClaimGeneration != 1 || run.WorkerID.Bytes != f.workerID || run.ClaimReleasedAt.Valid {
				t.Fatalf("expected exact unreleased claim, got generation=%d worker=%v released=%t",
					run.ClaimGeneration, run.WorkerID, run.ClaimReleasedAt.Valid)
			}
			if tc.wantErr != nil {
				wantStatus := "claimed"
				if errors.Is(tc.wantErr, errClaimRecoveryStale) {
					wantStatus = "running"
				}
				if run.Status != wantStatus || run.FailOrigin.Valid || run.FailureReason.Valid {
					t.Fatalf("lookup or stale claim failure changed the run to %s (%v, %v)", run.Status, run.FailOrigin, run.FailureReason)
				}
			} else if run.Status != "failed" || run.FailOrigin.String != "credential_unavailable" || run.FailureReason.String != "reviewer_unavailable" {
				t.Fatalf("run status=%s origin=%v reason=%v", run.Status, run.FailOrigin, run.FailureReason)
			}
		})
	}
}

func TestEvalGradeNativeCodexReleaseLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wantErr error
	}{
		{name: "active"},
		{name: "registration replaced", wantErr: ErrCodexRunNotActivelyClaimed},
		{name: "released", wantErr: ErrCodexRunNotActivelyClaimed},
		{name: "cancelled", wantErr: ErrCodexRunNotActivelyClaimed},
		{name: "worker token rotated", wantErr: ErrCodexRunNotActivelyClaimed},
		{name: "claim generation changed", wantErr: ErrCodexRunNotActivelyClaimed},
		{name: "capability epoch changed", wantErr: ErrCodexCapabilityEpoch},
		{name: "registration replaced during open", wantErr: ErrCodexRunNotActivelyClaimed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCDFix(t)
			runID, _ := seedNativeGrade(t, f, harnessCodex)
			wkr := f.worker(t)
			e := f.env
			payload, err := f.svc.Claim(e.ctx, wkr, nil)
			if err != nil || payload == nil || payload.RunID != runID.String() || payload.EvalGrade == nil ||
				payload.EvalGrade.CodexCapability == "" || payload.EvalGrade.CodexAuthMode != codexAuthModeAPIKey {
				t.Fatalf("expected grade release capability from claim, delivered payload=%t, error=%v", payload != nil, err)
			}
			switch tc.name {
			case "registration replaced":
				e.exec("UPDATE workers SET snapshot_register_nonce=$2 WHERE id=$1", wkr.ID, uuid.NewString())
				// Even a request from the current registration cannot inherit the claim.
				wkr = f.worker(t)
			case "released":
				e.exec("UPDATE runs SET claim_released_at=now() WHERE id=$1", runID)
			case "cancelled":
				e.exec("UPDATE runs SET status='cancelled' WHERE id=$1", runID)
			case "worker token rotated":
				token := uuid.New()
				e.exec("UPDATE workers SET token_hash=$2 WHERE id=$1", wkr.ID, token[:])
			case "claim generation changed":
				e.exec("UPDATE runs SET claim_generation=claim_generation+1 WHERE id=$1", runID)
			case "capability epoch changed":
				e.mintCap(t, runID, wkr.ID)
			case "registration replaced during open":
				f.svc.q = gradeCiphertextHook{e.q, func() error {
					e.exec("UPDATE workers SET snapshot_register_nonce=$2 WHERE id=$1", wkr.ID, uuid.NewString())
					return nil
				}}
			}
			result, err := f.svc.ReleaseCodexCredential(e.ctx, wkr, runID, payload.EvalGrade.CodexCapability)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("release error=%v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil {
				if result.AccessToken != gradeFixtureKey || result.AuthMode != codexAuthModeAPIKey ||
					result.Generation != nil || result.ChatGPTAccountID != "" {
					t.Fatal("active grade did not release the expected API-key result")
				}
			} else if result != (CodexReleaseResult{}) {
				t.Fatal("refused grade release returned credential material or metadata")
			}
		})
	}
}

// Single and pairwise native subscription transports call the same release
// operation. Replace the claimant registration while the account is read.
func TestEvalGradeSubscriptionRechecksRegistrationLiveDB(t *testing.T) {
	e := setupCodexLiveDB(t)
	for _, mode := range []string{"single", "pairwise"} {
		t.Run(mode, func(t *testing.T) {
			f := newRefreshFixture(t, e, &fakeRefreshClient{})
			run := mustRun(t, e, f.runID)
			e.exec("UPDATE runs SET kind='eval_grade', harness='codex', issue_iid=NULL, branch=NULL, report_only=true, claim_generation=1 WHERE id=$1", f.runID)
			seedNativeGradeLedger(t, e, f.userID, uuid.UUID(run.RepoID.Bytes), f.runID,
				gradeVendorPin{Secret: f.aliasID, Mode: codexAuthModeSubscription})
			e.exec(`UPDATE workers SET snapshot_register_nonce='subscription-grade',
				protocol_capabilities=protocol_capabilities || ARRAY['eval_grade_v1','eval_grade_pairwise_v1']
				WHERE id=$1`, f.workerID)
			e.exec("UPDATE eval_gradings SET claiming_registration_nonce='subscription-grade' WHERE run_id=$1", f.runID)
			if mode == "pairwise" {
				e.exec("UPDATE eval_gradings SET mode='pairwise', comparison_order=1 WHERE run_id=$1", f.runID)
			}
			wkr, err := e.q.GetWorkerForUpdate(e.ctx, f.workerID)
			if err != nil {
				t.Fatal(err)
			}
			cap := e.mintCap(t, f.runID, f.workerID)
			released, err := f.svc.ReleaseCodexCredential(e.ctx, wkr, f.runID, cap)
			if err != nil || released.AccessToken != f.accessToken || released.AuthMode != codexAuthModeSubscription {
				t.Fatalf("active subscription release failed: %v", err)
			}
			accountRead := false
			f.svc.q = releaseHookStore{Queries: e.q, onAccountRead: func() {
				accountRead = true
				e.exec("UPDATE workers SET snapshot_register_nonce='replacement' WHERE id=$1", f.workerID)
			}}
			released, err = f.svc.ReleaseCodexCredential(e.ctx, wkr, f.runID, cap)
			if !accountRead || !errors.Is(err, ErrCodexRunNotActivelyClaimed) || released != (CodexReleaseResult{}) {
				t.Fatalf("replacement during subscription release: account read=%t err=%v", accountRead, err)
			}
		})
	}
}
