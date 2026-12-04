package handler

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/evalgrade"
	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/forgesvc"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
	"github.com/vtmocanu/uzi/api/internal/settings/settingstest"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

type holdoutCompletionFixture struct {
	h       *Handler
	pool    *pgxpool.Pool
	routes  holdoutRouteFixture
	model   holdoutReportModelWorker
	owner   uuid.UUID
	token   string
	draft   evalsvc.View
	receipt uuid.UUID
}

func newHoldoutCompletionFixture(t *testing.T, aTrials int32, capUSD *float64) holdoutCompletionFixture {
	t.Helper()
	h, _, pool := cliLiveDB(t)
	owner := cliSeedUser(t, pool, false)
	repo := cliSeedOwnedRepo(t, pool, owner)
	token := cliMintToken(t, pool, owner, "user")
	base := strings.Repeat("a", 40)
	h.cfg.WorkerHostingEnabled = true
	h.cfg.ControllerTokenSHA256 = jointoken.Hash(testControllerToken)
	h.cfg.ForgeAllowedBaseURLs = []string{"https://forge.e2e"}
	forges := forgesvc.NewWithForgeBuilder(h.q, h.box, time.Second, nil,
		func(forge.Type, string, string, time.Duration) (forge.Forge, error) {
			return &holdoutTrialForge{base: base}, nil
		})
	wsvc := workersvc.New(h.q, h.box, workersvc.Params{
		CustodyHoldLimit: defaultCustodyLimit(), RunMaxIterations: 10, PlanMaxRevisions: 2,
		SkillMaxBytes: 65536, SkillsMaxPerRun: 20,
	})
	wsvc.SetVault(h.vault)
	wsvc.SetTxBeginner(pool)
	h = New(pool, h.q, h.cfg, h.box, forges, wsvc, nil, h.hub, h.settings)

	pat, err := forges.EncryptToken("synthetic-completion-forge")
	if err != nil {
		t.Fatal(err)
	}
	credential, err := h.box.Seal([]byte("synthetic-completion-model"))
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, "UPDATE forge_connections SET token_ciphertext=$2 WHERE user_id=$1", owner, pat)
	cliMustExec(t, pool, `INSERT INTO user_secrets (user_id,kind,label,ciphertext,sealed_with,is_default)
		VALUES ($1,'anthropic_token','completion fixture',$2,'master',true)`, owner, credential)
	modelToken, modelHash, err := jointoken.Generate()
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, `INSERT INTO workers (user_id,name,token_hash,status) VALUES ($1,'completion model worker',$2,'online')`, owner, modelHash)

	settingstest.Set(t, pool, evalsvc.HoldoutsEnabledKey, "true")
	image := fmt.Sprintf("sha256:%x", sha256.Sum256(owner[:]))
	cliMustExec(t, pool, "INSERT INTO eval_holdout_images (digest) VALUES ($1)", image)
	t.Cleanup(func() {
		cliMustExec(t, pool, `DELETE FROM eval_holdout_provisions WHERE attempt_id IN
			(SELECT a.id FROM eval_holdout_attempts a JOIN evals e ON e.id=a.eval_id WHERE e.owner_user_id=$1)`, owner)
		cliMustExec(t, pool, "DELETE FROM eval_holdout_attempts WHERE eval_id IN (SELECT id FROM evals WHERE owner_user_id=$1)", owner)
		cliMustExec(t, pool, "DELETE FROM evals WHERE owner_user_id=$1", owner)
		cliMustExec(t, pool, "DELETE FROM runs WHERE user_id=$1", owner)
		cliMustExec(t, pool, "DELETE FROM workers WHERE user_id=$1", owner)
		cliMustExec(t, pool, "DELETE FROM eval_holdout_images WHERE digest=$1", image)
	})
	router := controllerRoutes(h)
	f := holdoutCompletionFixture{
		h: h, pool: pool, owner: owner, token: token,
		model: holdoutReportModelWorker{router: router, token: modelToken},
		routes: holdoutRouteFixture{router: router, image: image, manifest: fmt.Sprintf(
			`{"version":1,"files":[],"build_argv":["build"],"test_argv":["test","{UZI_JUNIT_PATH}"],"image_digest":%q,"assertion":"Suite.Case"}`, image)},
	}
	f.model.call(t, http.MethodPost, "/register", 0,
		`{"version":"test","template":"base","protocol_capabilities":["eval_trial_v1","eval_grade_v1","eval_grade_pairwise_v1","run_env_v1"]}`, http.StatusOK)
	body, err := json.Marshal(evalsvc.CreateRequest{
		RepoID: repo, IssueIID: 42, BaseSHA: base, IdempotencyKey: "holdout-completion",
		Publish: "local", SpendThresholdUSD: capUSD,
		LeadReviewer: &evalsvc.ReviewerRequest{Harness: "claude", Model: "opus"},
		Candidates: []evalsvc.Candidate{
			{Label: "a", Harness: "claude", Model: "sonnet", Trials: aTrials},
			{Label: "b", Harness: "claude", Model: "sonnet", Trials: 1},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.draft = decodeHoldoutReply[evalsvc.View](t, f.call(t, http.MethodPost, "/api/evals", string(body), http.StatusCreated))
	path := "/api/evals/" + f.draft.ID.String() + "/holdout"
	meta := decodeHoldoutReply[evalsvc.HoldoutMetadata](t, f.call(t, http.MethodPut, path, f.routes.manifest, http.StatusOK))
	f.draft.Revision = meta.Revision
	receipt := decodeHoldoutReply[evalsvc.HoldoutMetadata](t, f.call(t, http.MethodPost, path+"/verify", "", http.StatusAccepted))
	if receipt.AttemptID == nil {
		t.Fatal("verification did not return an attempt")
	}
	f.receipt = *receipt.AttemptID
	// Begin at the durable red receipt, as in the result-settlement matrix.
	cliMustExec(t, pool, "UPDATE eval_holdout_attempts SET state='finished' WHERE id=$1", f.receipt)
	cliMustExec(t, pool, "INSERT INTO eval_holdout_results (attempt_id,verdict,elapsed_ms) VALUES ($1,'red',1)", f.receipt)
	return f
}

func (f holdoutCompletionFixture) call(t *testing.T, method, path, body string, want int) *httptest.ResponseRecorder {
	t.Helper()
	rec := bearerReqBody(f.routes.router, method, path, f.token, body)
	if rec.Code != want {
		t.Fatalf("owner %s %s: got %d, want %d, body %s", method, path, rec.Code, want, rec.Body.String())
	}
	return rec
}

func (f holdoutCompletionFixture) confirm(t *testing.T) evalsvc.View {
	t.Helper()
	body := fmt.Sprintf(`{"revision":%d,"confirm_grading":true,"confirm_pairwise_grading":true}`, f.draft.Revision)
	path := "/api/evals/" + f.draft.ID.String() + "/confirm"
	return decodeHoldoutReply[evalsvc.View](t, f.call(t, http.MethodPost, path, body, http.StatusOK))
}

func (f holdoutCompletionFixture) advance(t *testing.T) {
	t.Helper()
	if err := f.h.evalSvc.Advance(t.Context(), f.owner, f.draft.ID); err != nil {
		t.Fatal(err)
	}
}

func (f holdoutCompletionFixture) report(t *testing.T, status string) evalsvc.Report {
	t.Helper()
	path := "/api/evals/" + f.draft.ID.String() + "/report"
	r := decodeHoldoutReply[evalsvc.Report](t, f.call(t, http.MethodGet, path, "", http.StatusOK))
	if r.Status != status {
		t.Fatalf("owner report status = %q, want %q", r.Status, status)
	}
	// The timestamp is part of the durable completion fence.
	row, err := f.h.q.GetEvalForOwner(t.Context(), store.GetEvalForOwnerParams{ID: f.draft.ID, OwnerUserID: f.owner})
	if err != nil || row.FinishedAt.Valid != (status == "completed" || status == "failed") {
		t.Fatalf("status %q: finished_at = %v, err = %v", status, row.FinishedAt, err)
	}
	return r
}

// Seed the frozen-artifact boundary so these completion cases don't rebuild
// the Git artifacts. The separate report test covers authenticated upload.
func (f holdoutCompletionFixture) freeze(t *testing.T, trial evalsvc.TrialView) {
	t.Helper()
	patch := []byte(fmt.Sprintf("diff --git a/sample.txt b/sample.txt\n--- a/sample.txt\n+++ b/sample.txt\n@@ -1 +1 @@\n-old\n+candidate %s\n", trial.Candidate))
	cliMustExec(t, f.pool, `UPDATE runs SET status='completed',finished_at=clock_timestamp()
		WHERE id=(SELECT run_id FROM eval_trials WHERE id=$1)`, trial.ID)
	cliMustExec(t, f.pool, `UPDATE eval_trials SET status='completed',finished_at=clock_timestamp(),
		usage_finalized_at=clock_timestamp(),usage_snapshot='{}',cost_status='unreported',
		artifact_receipt_id=$2,artifact_worker_id=$3,artifact_claim_generation=1,artifact_digest=$4,
		tree_sha=repeat('d',40),patch_sha256=$4,patch=$5,patch_size=$6 WHERE id=$1`,
		trial.ID, uuid.New(), uuid.New(), fmt.Sprintf("%x", sha256.Sum256(patch)), patch, len(patch))
}

func (f holdoutCompletionFixture) pendingHoldout(t *testing.T, trial uuid.UUID) uuid.UUID {
	t.Helper()
	var attempt uuid.UUID
	if err := f.pool.QueryRow(t.Context(), `SELECT id FROM eval_holdout_attempts
		WHERE eval_id=$1 AND trial_id=$2 AND state='pending'`, f.draft.ID, trial).Scan(&attempt); err != nil {
		t.Fatalf("pending holdout for %s: %v", trial, err)
	}
	return attempt
}

func (f holdoutCompletionFixture) claimHoldout(t *testing.T, attempt uuid.UUID) (*placedHoldoutRouteFixture, evalsvc.HoldoutClaim) {
	t.Helper()
	p := f.routes.place(t, attempt, true)
	claim := decodeHoldoutReply[evalsvc.HoldoutClaim](t, p.worker(t, http.MethodPost, "/claim", 0, "", http.StatusOK))
	return p, claim
}

func (f holdoutCompletionFixture) stage(t *testing.T, p *placedHoldoutRouteFixture, claim evalsvc.HoldoutClaim) {
	t.Helper()
	attempt := p.provision.AttemptID
	cliMustExec(t, f.pool, `UPDATE eval_holdout_attempts SET artifact_released_at=clock_timestamp(),
		artifact_verified_at=clock_timestamp(),bundle_released_at=clock_timestamp(),
		bundle_validated_at=clock_timestamp() WHERE id=$1`, attempt)
	proof := claim.TrialHoldoutProof
	proof.AttemptID = attempt
	raw, err := json.Marshal(proof)
	if err != nil {
		t.Fatal(err)
	}
	p.worker(t, http.MethodPost, "/stage-verified", claim.ClaimGeneration, string(raw), http.StatusNoContent)
}

const completionHoldoutPass = `{"verdict":"pass","elapsed_ms":17,"evidence":{"build_succeeded":true,"exit_code":0,"declared_case":"passed"}}`

func TestTrialHoldoutCompletionZeroCapLiveDB(t *testing.T) {
	zero := 0.0
	f := newHoldoutCompletionFixture(t, 1, &zero)
	f.h.evalSvc.SetGradeAdmission(true)
	confirmed := f.confirm(t)
	if confirmed.Status != "grading" || len(confirmed.Trials) != 2 {
		t.Fatalf("zero-cap confirm returned status %q with %d trials", confirmed.Status, len(confirmed.Trials))
	}
	// Confirmation records one pairwise skip. Progression records the other.
	f.advance(t)
	report := f.report(t, "completed")
	if len(report.Trials) != 2 || len(report.Grades) != 0 {
		t.Fatalf("zero-cap report has %d trials and %d grades", len(report.Trials), len(report.Grades))
	}
	if len(report.Preferences) != 1 || len(report.Preferences[0].Orders) != 2 {
		t.Fatalf("zero-cap pairwise report: %+v", report.Preferences)
	}
	for _, order := range report.Preferences[0].Orders {
		if order.RunID != nil || order.Skip != "trial_failed" {
			t.Fatalf("zero-cap comparison admitted work: %+v", order)
		}
	}
	for i, trial := range report.Trials {
		if trial.ID != confirmed.Trials[i].ID || trial.Status != "not_started" ||
			trial.FailureReason == nil || *trial.FailureReason != "spend_threshold" || trial.RunID != nil || trial.Holdout != nil {
			t.Fatalf("zero-cap trial unexpectedly admitted work: %+v", trial)
		}
	}
	var noWork bool
	err := f.pool.QueryRow(t.Context(), `SELECT
		NOT EXISTS (SELECT 1 FROM runs WHERE user_id=$1)
		AND NOT EXISTS (SELECT 1 FROM eval_holdout_attempts WHERE eval_id=$2 AND trial_id IS NOT NULL)
		AND NOT EXISTS (SELECT 1 FROM eval_trial_holdout_outcomes WHERE eval_id=$2)
		AND EXISTS (SELECT 1 FROM evals WHERE id=$2 AND holdout_verification_attempt_id=$3)`,
		f.owner, f.draft.ID, f.receipt).Scan(&noWork)
	if err != nil || !noWork {
		t.Fatalf("zero-cap confirm did not retain only the verified base receipt: noWork=%t err=%v", noWork, err)
	}
}

func TestTrialHoldoutCompletionOldWriterRollbackLiveDB(t *testing.T) {
	f := newHoldoutCompletionFixture(t, 1, nil)
	row := f.confirm(t)
	f.freeze(t, row.Trials[0])
	// This is StopEvalAdmission from before the trial-holdout migration.
	// Its final statement used to mark never-started trials in the same write.
	const oldStop = `WITH stopped AS (
		UPDATE evals SET status = 'completed', failure_reason = NULL, finished_at = clock_timestamp()
		WHERE evals.id = $1 AND evals.status = 'running'
		RETURNING id
	)
	UPDATE eval_trials SET failure_reason = 'spend_threshold'
	WHERE eval_id IN (SELECT id FROM stopped) AND status = 'not_started' AND failure_reason IS NULL`
	tx, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	// This otherwise valid write must roll back with the refused legacy stop.
	if _, err := tx.Exec(t.Context(), "UPDATE eval_trials SET failure_reason='cancelled' WHERE id=$1", row.Trials[1].ID); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(t.Context(), oldStop, f.draft.ID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "trial holdout settlement pending" {
		t.Fatalf("legacy completion returned %v, want the holdout completion fence", err)
	}
	if err := tx.Commit(t.Context()); !errors.Is(err, pgx.ErrTxCommitRollback) {
		t.Fatalf("commit after refused write = %v, want rollback", err)
	}
	report := f.report(t, "running")
	if len(report.Trials) != 2 {
		t.Fatalf("rollback report has %d trials", len(report.Trials))
	}
	a, b := report.Trials[0], report.Trials[1]
	if a.ID != row.Trials[0].ID || a.Status != "completed" || a.Holdout == nil || a.Holdout.Verdict != "pending" ||
		b.ID != row.Trials[1].ID || b.Status != "not_started" || b.FailureReason != nil || b.RunID != nil {
		t.Fatalf("legacy transaction changed trial settlement: a=%+v b=%+v", a, b)
	}
}

func TestTrialHoldoutCompletionLegacyArtifactAndGradeLiveDB(t *testing.T) {
	for _, writer := range []string{"artifact", "grade"} {
		t.Run(writer, func(t *testing.T) {
			f := newHoldoutCompletionFixture(t, 1, nil)
			row := f.confirm(t)
			f.freeze(t, row.Trials[0])
			ctx := t.Context()
			tx, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			mustExec := func(query string, args ...any) {
				t.Helper()
				if _, err := tx.Exec(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			// A historical draft has no model reviewer. With its last
			// trial settled these old writers would try to finish it.
			mustExec("UPDATE evals SET grade_config=NULL WHERE id=$1", row.ID)
			mustExec("UPDATE eval_trials SET failure_reason='cancelled' WHERE id=$1", row.Trials[1].ID)
			if writer == "grade" {
				mustExec("UPDATE evals SET status='grading' WHERE id=$1", row.ID)
				// Pre-M2 FinishEvalAfterGrades required a lead receipt
				// for a nonempty patch even without grade_config.
				mustExec(`INSERT INTO eval_gradings (eval_id,trial_id,reviewer,result,finished_at)
					VALUES ($1,$2,'lead','{"rubric_version":1,"verdict":"unknown","reason":"worker_lost"}',clock_timestamp())`,
					row.ID, row.Trials[0].ID)
				_, err = tx.Exec(ctx, `UPDATE evals e SET status='completed',finished_at=clock_timestamp()
					WHERE e.id=$1 AND e.status='grading'
					AND NOT EXISTS (
						SELECT 1 FROM eval_trials t WHERE t.eval_id=e.id
							AND (t.status='running' OR (t.status='not_started' AND t.failure_reason IS NULL)
								OR (t.run_id IS NOT NULL AND t.usage_finalized_at IS NULL))
					)
					AND NOT EXISTS (SELECT 1 FROM eval_gradings g WHERE g.eval_id=e.id AND g.finished_at IS NULL)
					AND NOT EXISTS (
						SELECT 1 FROM eval_expected_preferences expected
						LEFT JOIN eval_preferences p USING (eval_id,ordinal,reviewer,comparison_order)
						LEFT JOIN eval_gradings g ON g.run_id=p.run_id AND g.mode='pairwise'
						WHERE expected.eval_id=e.id AND p.skip_reason IS NULL AND g.finished_at IS NULL
					)
					AND NOT EXISTS (
						SELECT 1 FROM eval_trials t CROSS JOIN (VALUES ('lead'::text), ('cross'::text)) AS expected(reviewer)
						WHERE t.eval_id=e.id AND t.status='completed' AND t.patch_size > 0
							AND (expected.reviewer='lead' OR e.grade_config ? 'cross_reviewer')
							AND NOT EXISTS (
								SELECT 1 FROM eval_gradings g WHERE g.eval_id=e.id AND g.mode='single'
									AND g.trial_id=t.id AND g.reviewer=expected.reviewer AND g.finished_at IS NOT NULL
							)
					)`, row.ID)
			} else {
				_, err = tx.Exec(ctx, `UPDATE evals SET
					status=CASE WHEN grade_config IS NULL THEN 'completed' ELSE 'grading' END,
					finished_at=CASE WHEN grade_config IS NULL THEN clock_timestamp() END
					WHERE id=$1 AND status='running' AND NOT EXISTS (
					SELECT 1 FROM eval_trials WHERE eval_id=$1
						AND (status='running' OR (status='not_started' AND failure_reason IS NULL)
							OR (run_id IS NOT NULL AND usage_finalized_at IS NULL))
				)`, row.ID)
			}
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "trial holdout settlement pending" {
				t.Fatalf("legacy %s writer did not reach the completion fence: %v", writer, err)
			}
			if err := tx.Commit(ctx); !errors.Is(err, pgx.ErrTxCommitRollback) {
				t.Fatalf("commit after refused legacy %s writer = %v, want rollback", writer, err)
			}
			report := f.report(t, "running")
			var gradeRows int
			err = f.pool.QueryRow(ctx, "SELECT count(*) FROM eval_gradings WHERE eval_id=$1", row.ID).Scan(&gradeRows)
			if err != nil || gradeRows != 0 || report.Trials[1].FailureReason != nil {
				t.Fatalf("refused transaction retained its prior writes: grades=%d, err=%v", gradeRows, err)
			}
		})
	}
}

func TestTrialHoldoutCompletionGradeOrdersLiveDB(t *testing.T) {
	for _, order := range []string{"grades first", "holdouts first"} {
		t.Run(order, func(t *testing.T) {
			f := newHoldoutCompletionFixture(t, 1, nil)
			confirmed := f.confirm(t)
			for _, trial := range confirmed.Trials {
				f.freeze(t, trial)
			}
			cliMustExec(t, f.pool, "UPDATE evals SET status='grading' WHERE id=$1", confirmed.ID)
			f.h.evalSvc.SetGradeAdmission(true)
			grades := func(wantAfter string) {
				for _, pairwise := range []bool{false, false, true, true} {
					f.advance(t)
					f.report(t, "grading")
					f.model.grade(t, pairwise)
				}
				f.report(t, wantAfter)
			}
			holdouts := func(wantAfter string) {
				for _, trial := range confirmed.Trials {
					f.advance(t)
					f.report(t, "grading")
					p, claim := f.claimHoldout(t, f.pendingHoldout(t, trial.ID))
					f.stage(t, p, claim)
					p.worker(t, http.MethodPost, "/launch", claim.ClaimGeneration, "", http.StatusOK)
					p.worker(t, http.MethodPost, "/result", claim.ClaimGeneration, completionHoldoutPass, http.StatusNoContent)
					p.cleanup(t)
				}
				f.report(t, wantAfter)
			}
			if order == "grades first" {
				grades("grading")
				pending := f.report(t, "grading")
				for _, trial := range pending.Trials {
					if trial.ModelVerdict == nil || *trial.ModelVerdict != "pass" || trial.Holdout == nil || trial.Holdout.Verdict != "pending" {
						t.Fatalf("grades-first checkpoint: %+v", trial)
					}
				}
				holdouts("completed")
			} else {
				holdouts("grading")
				pending := f.report(t, "grading")
				for _, trial := range pending.Trials {
					if trial.Holdout == nil || trial.Holdout.Verdict != "pass" || trial.JoinedVerdict == nil || *trial.JoinedVerdict != "ungraded" {
						t.Fatalf("holdouts-first checkpoint: %+v", trial)
					}
				}
				grades("completed")
			}
			report := f.report(t, "completed")
			if len(report.Trials) != 2 || len(report.Grades) != 2 || len(report.Preferences) != 1 {
				t.Fatalf("completion reported %d trials, %d grades and %d preferences", len(report.Trials), len(report.Grades), len(report.Preferences))
			}
			for _, trial := range report.Trials {
				if trial.ModelVerdict == nil || *trial.ModelVerdict != "pass" || trial.JoinedVerdict == nil || *trial.JoinedVerdict != "pass" {
					t.Fatalf("final joined verdict: %+v", trial)
				}
			}
			pair := report.Preferences[0]
			if len(pair.Orders) != 2 {
				t.Fatalf("pairwise orders: %+v", pair.Orders)
			}
			for i, grade := range pair.Orders {
				if grade.XTrialID == nil || *grade.XTrialID != confirmed.Trials[i].ID ||
					grade.YTrialID == nil || *grade.YTrialID != confirmed.Trials[1-i].ID ||
					grade.Result == nil || grade.Result.Preference != "X" {
					t.Fatalf("pairwise order %d: %+v", i+1, grade)
				}
			}
		})
	}
}

func TestTrialHoldoutCompletionFailuresLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name, workerReason, status, trialReason, holdoutReason string
	}{
		{"failed implementation and missing artifact", "artifact_capture", "failed", "artifact_capture", "artifact_unavailable"},
		{"lost worker and revoked policy", "infra_failure: worker_lost", "infra_failure", "worker_lost", "policy_revoked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHoldoutCompletionFixture(t, 1, nil)
			confirmed := f.confirm(t)
			a, b := confirmed.Trials[0], confirmed.Trials[1]
			f.freeze(t, a)
			if tc.holdoutReason == "artifact_unavailable" {
				cliMustExec(t, f.pool, `UPDATE eval_trials SET artifact_receipt_id=NULL,artifact_worker_id=NULL,
					artifact_claim_generation=NULL,artifact_digest=NULL WHERE id=$1`, a.ID)
			} else if err := evalsvc.SetHoldoutImage(t.Context(), f.pool, f.owner, f.routes.image, false); err != nil {
				t.Fatal(err)
			}

			f.advance(t)
			report := f.report(t, "running")
			claim := f.model.claim(t, "eval_trial")
			if report.Trials[1].ID != b.ID || report.Trials[1].RunID == nil ||
				claim.RunID != report.Trials[1].RunID.String() {
				t.Fatalf("worker did not claim candidate b: %+v", report.Trials[1])
			}
			path := "/runs/" + claim.RunID + "/state"
			f.model.call(t, http.MethodPost, path, 0,
				fmt.Sprintf(`{"status":"running","claim_generation":%d}`, claim.ClaimGeneration), http.StatusOK)
			f.model.call(t, http.MethodPost, path, 0,
				fmt.Sprintf(`{"status":"failed","claim_generation":%d,"failure_reason":%q}`, claim.ClaimGeneration, tc.workerReason), http.StatusOK)
			f.report(t, "grading")
			f.h.evalSvc.SetGradeAdmission(true)
			f.advance(t)
			f.model.grade(t, false)
			f.advance(t)
			f.advance(t)
			report = f.report(t, "completed")
			gotA, gotB := report.Trials[0], report.Trials[1]
			if gotA.ID != a.ID || gotA.Holdout == nil || gotA.Holdout.Verdict != "ungradable" ||
				gotA.Holdout.Reason == nil || *gotA.Holdout.Reason != tc.holdoutReason ||
				gotA.ModelVerdict == nil || *gotA.ModelVerdict != "pass" ||
				gotA.JoinedVerdict == nil || *gotA.JoinedVerdict != "ungraded" {
				t.Fatalf("completed candidate's holdout and model grade: %+v", gotA)
			}
			if gotB.ID != b.ID || gotB.Status != tc.status || gotB.FailureReason == nil ||
				*gotB.FailureReason != tc.trialReason || gotB.Holdout != nil || gotB.JoinedVerdict != nil ||
				gotB.CostStatus == nil || *gotB.CostStatus != "unreported" {
				t.Fatalf("worker failure was not preserved: %+v", gotB)
			}
			if len(report.Counts) != 2 || report.Counts[0].Ungraded != 1 || report.Counts[0].Denominator != 0 {
				t.Fatalf("failure report counts: %+v", report.Counts)
			}
			candidateB := report.Counts[1]
			if tc.status == "infra_failure" && (candidateB.InfrastructureFailures != 1 || candidateB.Denominator != 0) ||
				tc.status == "failed" && (candidateB.InfrastructureFailures != 0 || candidateB.Denominator != 1) {
				t.Fatalf("candidate b failure counted incorrectly: %+v", candidateB)
			}
		})
	}
}

func TestTrialHoldoutCompletionInvalidationWritersLiveDB(t *testing.T) {
	for _, writer := range []string{"advance", "worker claim"} {
		t.Run(writer, func(t *testing.T) {
			f := newHoldoutCompletionFixture(t, 2, nil)
			confirmed := f.confirm(t)
			first, waiting := confirmed.Trials[0], confirmed.Trials[1]
			f.freeze(t, first)
			f.advance(t)
			p, claim := f.claimHoldout(t, f.pendingHoldout(t, first.ID))
			f.stage(t, p, claim)
			p.worker(t, http.MethodPost, "/launch", claim.ClaimGeneration, "", http.StatusOK)
			p.worker(t, http.MethodPost, "/result", claim.ClaimGeneration, completionHoldoutPass, http.StatusNoContent)
			f.freeze(t, waiting)
			if writer == "worker claim" {
				f.advance(t)
			}
			cliMustExec(t, f.pool, `UPDATE evals SET trial_settings='{"version":1}' WHERE id=$1`, confirmed.ID)
			if writer == "worker claim" {
				f.model.call(t, http.MethodPost, "/runs/claim", 0, "", http.StatusNoContent)
			} else {
				f.advance(t)
			}
			report := f.report(t, "failed")
			if report.FailureReason != workersvc.EvalConfigurationInvalidated ||
				report.Trials[0].Holdout == nil || report.Trials[0].Holdout.Verdict != "pass" {
				t.Fatal("configuration failure lost the settled historical result")
			}
			var noAttempt bool
			err := f.pool.QueryRow(t.Context(), `SELECT o.attempt_id IS NULL AND o.verdict='ungradable'
				AND NOT EXISTS (SELECT 1 FROM eval_holdout_attempts a WHERE a.trial_id=o.trial_id)
				FROM eval_trial_holdout_outcomes o WHERE o.trial_id=$1`, waiting.ID).Scan(&noAttempt)
			if err != nil || !noAttempt {
				t.Fatalf("configuration failure omitted the completed trial waiting without an attempt: %v", err)
			}
			p.cleanup(t)
		})
	}
}

func TestTrialHoldoutCompletionConcurrentAdvanceLiveDB(t *testing.T) {
	f := newHoldoutCompletionFixture(t, 1, nil)
	row := f.confirm(t)
	f.freeze(t, row.Trials[0])
	start := make(chan struct{})
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			errs <- f.h.evalSvc.Advance(t.Context(), f.owner, f.draft.ID)
		}()
	}
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	var attempts int
	if err := f.pool.QueryRow(t.Context(), "SELECT count(*) FROM eval_holdout_attempts WHERE trial_id=$1", row.Trials[0].ID).
		Scan(&attempts); err != nil || attempts != 1 {
		t.Fatalf("concurrent advance created %d holdout attempts: %v", attempts, err)
	}
	p, claim := f.claimHoldout(t, f.pendingHoldout(t, row.Trials[0].ID))
	f.stage(t, p, claim)
	p.worker(t, http.MethodPost, "/launch", claim.ClaimGeneration, "", http.StatusOK)
	p.worker(t, http.MethodPost, "/result", claim.ClaimGeneration, completionHoldoutPass, http.StatusNoContent)
	p.worker(t, http.MethodPost, "/result", claim.ClaimGeneration, completionHoldoutPass, http.StatusConflict)
	p.cleanup(t)
}

func TestTrialHoldoutReviewerChargeBlocksLaunchLiveDB(t *testing.T) {
	capUSD := 1.0
	f := newHoldoutCompletionFixture(t, 1, &capUSD)
	f.h.evalSvc.SetGradeAdmission(true)
	row := f.confirm(t)
	trial := row.Trials[0]
	f.freeze(t, trial)
	f.advance(t)
	f.freeze(t, row.Trials[1])
	p, claim := f.claimHoldout(t, f.pendingHoldout(t, trial.ID))
	f.stage(t, p, claim)
	f.model.grade(t, false)
	cliMustExec(t, f.pool, `UPDATE eval_gradings SET cost_usd=1
		WHERE eval_id=$1 AND trial_id=$2 AND reviewer='lead' AND finished_at IS NOT NULL`, row.ID, trial.ID)

	// Refuse the reservation even before maintenance advances the eval.
	p.worker(t, http.MethodPost, "/launch", claim.ClaimGeneration, "", http.StatusConflict)
	var activeWithoutGrant bool
	err := f.pool.QueryRow(t.Context(), `SELECT state='active' AND trial_launch_reserved_at IS NULL
		AND profile_verified_at > clock_timestamp()-interval '30 seconds'
		FROM eval_holdout_attempts WHERE id=$1`, p.provision.AttemptID).Scan(&activeWithoutGrant)
	if err != nil || !activeWithoutGrant {
		t.Fatalf("late reviewer charge changed custody or granted launch: %v", err)
	}
	f.advance(t)
	var verdict, reason string
	err = f.pool.QueryRow(t.Context(), `SELECT verdict,reason FROM eval_trial_holdout_outcomes
		WHERE trial_id=$1`, trial.ID).Scan(&verdict, &reason)
	if err != nil || verdict != "ungradable" || reason != "spend_threshold" {
		t.Fatalf("late reviewer charge settled as %s/%s: %v", verdict, reason, err)
	}
	p.cleanup(t)
}

func TestTrialHoldoutCompletionSpendLiveDB(t *testing.T) {
	for _, phase := range []string{"pending", "staged without reservation", "reserved"} {
		t.Run(phase, func(t *testing.T) {
			capUSD := 1.0
			f := newHoldoutCompletionFixture(t, 2, &capUSD)
			f.h.evalSvc.SetGradeAdmission(true)
			confirmed := f.confirm(t)
			a, b, next := confirmed.Trials[0], confirmed.Trials[1], confirmed.Trials[2]
			f.freeze(t, a)
			f.advance(t) // Admits b, a's holdout and a's single grade below the cap.
			f.freeze(t, b)
			attempt := f.pendingHoldout(t, a.ID)
			var p *placedHoldoutRouteFixture
			var claim evalsvc.HoldoutClaim
			if phase != "pending" {
				p, claim = f.claimHoldout(t, attempt)
				f.stage(t, p, claim)
				if phase == "reserved" {
					p.worker(t, http.MethodPost, "/launch", claim.ClaimGeneration, "", http.StatusOK)
				}
			}

			// A finalized metered trial reaches the exact threshold. A's grade is
			// already queued, while b's grade and the next trial were never admitted.
			cliMustExec(t, f.pool, "UPDATE eval_trials SET cost_usd=1,cost_status='metered' WHERE id=$1", a.ID)
			f.advance(t)
			report := f.report(t, "grading")
			gotA, gotB, gotNext := report.Trials[0], report.Trials[1], report.Trials[2]
			if gotA.ID != a.ID || gotA.CostStatus == nil || *gotA.CostStatus != "metered" || gotA.CostUSD == nil {
				t.Fatalf("missing metered trial: %+v", gotA)
			}
			if cost, err := gotA.CostUSD.Float64(); cost != 1 || err != nil {
				t.Fatalf("metered trial cost = %v, err = %v", cost, err)
			}
			if gotNext.ID != next.ID || gotNext.Status != "not_started" || gotNext.RunID != nil ||
				gotNext.FailureReason == nil || *gotNext.FailureReason != "spend_threshold" || gotNext.Holdout != nil {
				t.Fatalf("spend stop admitted another trial: %+v", gotNext)
			}
			assertSpendHoldout := func(trial evalsvc.TrialView, wantID uuid.UUID) {
				t.Helper()
				if trial.ID != wantID || trial.Holdout == nil || trial.Holdout.Verdict != "ungradable" ||
					trial.Holdout.Reason == nil || *trial.Holdout.Reason != "spend_threshold" ||
					trial.JoinedVerdict == nil || *trial.JoinedVerdict != "ungraded" {
					t.Fatalf("spend holdout outcome: %+v", trial)
				}
			}
			assertSpendHoldout(gotB, b.ID)
			if phase == "reserved" {
				if gotA.Holdout == nil || gotA.Holdout.Verdict != "pending" {
					t.Fatalf("reserved holdout lost custody at cap: %+v", gotA)
				}
				p.worker(t, http.MethodPost, "/result", claim.ClaimGeneration, completionHoldoutPass, http.StatusNoContent)
			} else {
				assertSpendHoldout(gotA, a.ID)
				var state string
				err := f.pool.QueryRow(t.Context(), `SELECT a.state FROM eval_holdout_attempts a
					JOIN eval_trial_holdout_outcomes o ON o.attempt_id=a.id
					WHERE a.id=$1 AND o.trial_id=$2`, attempt, a.ID).Scan(&state)
				if err != nil || state != "revoked" {
					t.Fatalf("spend stop did not revoke and settle the original attempt: state=%q err=%v", state, err)
				}
				if p != nil {
					p.worker(t, http.MethodPost, "/launch", claim.ClaimGeneration, "", http.StatusConflict)
				}
			}
			if p != nil {
				p.cleanup(t)
			}
			f.report(t, "grading")
			f.model.grade(t, false)
			// Reconcile the two orders for each ordinal, including the missing
			// partner. Repeated advancement also exercises idempotent spend stops.
			for range 4 {
				f.advance(t)
			}
			report = f.report(t, "completed")
			if len(report.Grades) != 2 {
				t.Fatalf("spend stop reported %d single grades", len(report.Grades))
			}
			for _, grade := range report.Grades {
				var result evalgrade.Result
				if err := json.Unmarshal(grade.Result, &result); err != nil {
					t.Fatal(err)
				}
				switch grade.TrialID {
				case a.ID:
					if result.Verdict != "pass" {
						t.Fatalf("admitted grade did not settle: %+v", result)
					}
				case b.ID:
					if result.Verdict != "unknown" || result.Reason != "spend_threshold" {
						t.Fatalf("unadmitted grade was not skipped for spend: %+v", result)
					}
				default:
					t.Fatalf("unexpected grade for trial %s", grade.TrialID)
				}
			}
			if phase == "reserved" {
				got := report.Trials[0]
				if got.Holdout == nil || got.Holdout.Verdict != "pass" || got.Holdout.ElapsedMS == nil ||
					*got.Holdout.ElapsedMS != 17 || got.JoinedVerdict == nil || *got.JoinedVerdict != "pass" {
					t.Fatalf("reserved outcome did not survive repeated spend stops: %+v", got)
				}
			} else {
				assertSpendHoldout(report.Trials[0], a.ID)
			}
			assertSpendHoldout(report.Trials[1], b.ID)
		})
	}
}
