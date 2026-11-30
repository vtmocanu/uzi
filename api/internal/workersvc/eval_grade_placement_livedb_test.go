package workersvc

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
)

func TestEvalGradePeerPlacementLiveDB(t *testing.T) {
	t.Run("native", func(t *testing.T) { testEvalGradePeerPlacement(t, false) })
	t.Run("provider", func(t *testing.T) { testEvalGradePeerPlacement(t, true) })
}

func testEvalGradePeerPlacement(t *testing.T, provider bool) {
	e := setupInterlockLiveDB(t)
	gradeCaps := []string{capability.EvalTrialV1, capability.EvalGradeV1}
	partialCaps := []string{capability.EvalTrialV1}
	if provider {
		partialCaps = append(partialCaps, capability.EvalGradeV1, capability.EvalGradeProviderV1, capability.ClaudeProviderV1)
		gradeCaps = append(append([]string{}, partialCaps...), capability.ClaudeProviderJudgeV1)
	}
	claimant := e.seedSpreadWorker(t, gradeCaps, 2)
	peer := e.seedSpreadWorker(t, gradeCaps, 2)
	e.seedActiveRunOwnedBy(t, claimant)
	e.exec(t, "UPDATE workers SET snapshot_register_nonce='grade-placement' WHERE id=$1", claimant)
	run := e.seedQueuedRun(t, nil, nil)
	e.exec(t, "UPDATE runs SET kind='eval_grade', issue_iid=NULL, harness='claude', report_only=true WHERE id=$1", run)
	if provider {
		e.exec(t, `UPDATE runs SET model_provider_id=$2, model_provider_revision=1, model_provider_key_mode='user_key',
			model_provider_key_secret_id=$3, model_provider_key_rev=1 WHERE id=$1`, run, uuid.New(), uuid.New())
	}
	e.exec(t, `WITH parent AS (
		INSERT INTO evals (owner_user_id, repo_id, idempotency_key, issue_iid, issue_title, issue_body,
			issue_digest, base_sha, max_trials, admission_summary, status, confirmed_at)
		VALUES ($1,$2,'grade-placement',1,'fixture','',repeat('b',64),repeat('a',40),1,'{}','grading',now())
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
	SELECT eval_id,id,'lead',$3,clock_timestamp()+interval '15 minutes' FROM trial`, e.userID, e.repoID, run)
	t.Cleanup(func() { e.exec(t, "DELETE FROM eval_gradings WHERE run_id=$1", run) })

	params := e.claimParams(claimant, gradeCaps, true)
	// Keep the run in the spread window for both attempts.
	params.SpreadCutoff = pgconv.Time(time.Now().Add(-time.Hour))
	if got, err := e.q.ClaimRun(e.ctx, params); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("busy grader with an idle grading peer claimed %s, err=%v, want deferral", got.ID, err)
	}
	e.exec(t, "UPDATE workers SET protocol_capabilities=$2 WHERE id=$1", peer, partialCaps)
	if got, err := e.q.ClaimRun(e.ctx, params); err != nil || got.ID != run {
		t.Fatalf("busy grader with an incompatible idle peer claimed %s, err=%v, want %s", got.ID, err, run)
	}
}

func TestEvalGradeQueuedHealthLiveDB(t *testing.T) {
	e := setupInterlockLiveDB(t)
	svc := e.permitService(t)
	run := e.seedQueuedRun(t, nil, nil)
	e.exec(t, `UPDATE runs SET kind='eval_grade', issue_iid=NULL, harness='claude',
		report_only=true, status_since=now()-interval '1 hour' WHERE id=$1`, run)
	e.seedSpreadWorker(t, []string{capability.EvalTrialV1}, 2)

	check := func(want string) {
		t.Helper()
		thresholds := thWithLimit(testCustodyLimit)
		thresholds.queued = time.Minute
		flag, reason := svc.healthTargetFor(e.ctx, time.Now(), e.healthRowFor(t, run), thresholds)
		if flag != healthWaitingWorker || reason != want {
			t.Fatalf("queued grade health=(%q, %q), want (%q, %q)", flag, reason, healthWaitingWorker, want)
		}
	}
	check("no worker that supports eval grading is online")
	e.seedSpreadWorker(t, []string{capability.EvalGradeV1}, 2)
	check(reasonWaitingWorker)

	e.exec(t, `UPDATE runs SET model_provider_id=$2, model_provider_revision=1, model_provider_key_mode='user_key',
		model_provider_key_secret_id=$3, model_provider_key_rev=1 WHERE id=$1`, run, uuid.New(), uuid.New())
	e.seedSpreadWorker(t, []string{capability.EvalGradeV1, capability.EvalGradeProviderV1, capability.ClaudeProviderV1}, 2)
	check("no worker that supports eval grading is online")
	e.seedSpreadWorker(t, []string{capability.EvalGradeV1, capability.EvalGradeProviderV1, capability.ClaudeProviderV1, capability.ClaudeProviderJudgeV1}, 2)
	check(reasonWaitingWorker)
}
