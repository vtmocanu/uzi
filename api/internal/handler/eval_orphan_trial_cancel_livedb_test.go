package handler

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
	"github.com/vtmocanu/uzi/api/internal/settings/settingstest"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// seedEvalTrialRun builds an eval with one candidate and one eval_trial run in the given status, linked
// through eval_trials. With orphan set the eval is then deleted, which cascades the eval_trials row away
// and leaves the run behind: the state issue #4900 cancels. The rows are removed when the test ends.
func seedEvalTrialRun(t *testing.T, pool *pgxpool.Pool, owner, repo uuid.UUID, status string, orphan bool) uuid.UUID {
	t.Helper()
	evalID, candidateID, runID := uuid.New(), uuid.New(), uuid.New()
	t.Cleanup(func() {
		cliMustExec(t, pool, `DELETE FROM evals WHERE id=$1`, evalID)
		cliMustExec(t, pool, `DELETE FROM runs WHERE id=$1`, runID)
	})
	cliMustExec(t, pool, `INSERT INTO evals (id,owner_user_id,repo_id,idempotency_key,issue_iid,issue_title,
		issue_body,issue_digest,base_sha,max_trials,admission_summary)
		VALUES ($1,$2,$3,$4,10,'test','',repeat('1',64),repeat('2',40),1,'{}')`, evalID, owner, repo, evalID.String())
	cliMustExec(t, pool, `INSERT INTO eval_candidates (id,eval_id,label,harness,model,effort,trials)
		VALUES ($1,$2,'a','claude','haiku','medium',1)`, candidateID, evalID)
	cliMustExec(t, pool, `INSERT INTO runs (id,user_id,repo_id,kind,issue_title,issue_description,status,report_only,harness)
		VALUES ($1,$2,$3,'eval_trial','Eval trial','',$4,true,'claude')`, runID, owner, repo, status)
	cliMustExec(t, pool, `INSERT INTO eval_trials (eval_id,candidate_id,ordinal,base_sha,run_id)
		VALUES ($1,$2,1,repeat('2',40),$3)`, evalID, candidateID, runID)
	if orphan {
		cliMustExec(t, pool, `DELETE FROM evals WHERE id=$1`, evalID)
		var links int
		if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM eval_trials WHERE run_id=$1`, runID).Scan(&links); err != nil || links != 0 {
			t.Fatalf("deleting the eval left %d trial links for the run: %v", links, err)
		}
	}
	return runID
}

// TestOrphanedEvalTrialOwnerCancelLiveDB drives POST /api/runs/{id}/inputs and POST /api/runs/{id}/resume-now
// through the real router and a real database for an eval_trial run. Only a cancel of a trial whose
// eval_trials link is gone succeeds; every other input, a cancel of a linked trial and a cancel of a
// holdout run keep the eval-controlled refusal and leave the run row byte-identical.
func TestOrphanedEvalTrialOwnerCancelLiveDB(t *testing.T) {
	h, router, pool := cliLiveDB(t)
	h.wsvc.SetTxBeginner(pool)
	owner := cliSeedUser(t, pool, false)
	other := cliSeedUser(t, pool, false)
	token := cliMintToken(t, pool, owner, "user")
	otherToken := cliMintToken(t, pool, other, "user")
	repo := cliSeedOwnedRepo(t, pool, owner)
	t.Cleanup(func() { cliMustExec(t, pool, `DELETE FROM runs WHERE user_id=$1`, owner) })

	inputs := func(runID uuid.UUID) string { return "/api/runs/" + runID.String() + "/inputs" }
	requireEvalRefusal := func(t *testing.T, code int, body []byte) {
		t.Helper()
		var resp map[string]any
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatalf("decode response %q: %v", body, err)
		}
		reason, _ := resp["reason"].(string)
		message, _ := resp["error"].(string)
		if code != http.StatusConflict || reason != "eval_input_not_allowed" || message != evalRefusalGuidance {
			t.Fatalf("response = %d %s, want 409 eval_input_not_allowed with the eval guidance", code, body)
		}
	}
	requireUnchanged := func(t *testing.T, runID uuid.UUID, before string) {
		t.Helper()
		if after := evalHoldoutRowJSON(t, pool, evalHoldoutRunRowQuery, runID); after != before {
			t.Fatalf("the refused request changed the run row:\nbefore: %s\nafter:  %s", before, after)
		}
		if n := evalHoldoutInputRows(t, pool, runID); n != 0 {
			t.Fatalf("the refused request queued %d run_user_inputs rows, want 0", n)
		}
	}

	for _, status := range []string{"queued", "running"} {
		t.Run("orphan_cancel_"+status, func(t *testing.T) {
			runID := seedEvalTrialRun(t, pool, owner, repo, status, true)
			rec := bearerReqBody(router, http.MethodPost, inputs(runID), token, `{"kind":"cancel","body":"eval is gone"}`)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("cancel of an orphaned %s trial run: status %d, body %s, want 202", status, rec.Code, rec.Body)
			}
			var resp map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode cancel response %q: %v", rec.Body, err)
			}
			if serverSide, ok := resp["server_side"].(bool); !ok || !serverSide {
				t.Errorf("server_side = %v, want true (body %s)", resp["server_side"], rec.Body)
			}
			var got, stopKind, reason string
			var finished, released bool
			if err := pool.QueryRow(t.Context(), `SELECT status, COALESCE(stop_kind,''), COALESCE(stop_reason,''),
				finished_at IS NOT NULL, claim_released_at IS NOT NULL FROM runs WHERE id=$1`, runID).
				Scan(&got, &stopKind, &reason, &finished, &released); err != nil {
				t.Fatalf("read run: %v", err)
			}
			if got != "cancelled" || stopKind != "cancelled" || reason != "eval is gone" || !finished || !released {
				t.Errorf("run = status %q stop_kind %q stop_reason %q finished %t released %t, want a cancelled, finished, released run carrying the reason",
					got, stopKind, reason, finished, released)
			}
			if n := evalHoldoutInputRows(t, pool, runID); n != 0 {
				t.Errorf("a server-side cancel queued %d run_user_inputs rows, want 0", n)
			}
			// A second cancel finds the run terminal.
			again := bearerReqBody(router, http.MethodPost, inputs(runID), token, `{"kind":"cancel"}`)
			if again.Code != http.StatusConflict {
				t.Errorf("second cancel = %d %s, want 409 run has already finished", again.Code, again.Body)
			}
		})
	}

	t.Run("linked_trial_cancel_refused", func(t *testing.T) {
		runID := seedEvalTrialRun(t, pool, owner, repo, "queued", false)
		before := evalHoldoutRowJSON(t, pool, evalHoldoutRunRowQuery, runID)
		rec := bearerReqBody(router, http.MethodPost, inputs(runID), token, evalHoldoutCancelBody)
		requireEvalRefusal(t, rec.Code, rec.Body.Bytes())
		requireUnchanged(t, runID, before)
	})

	t.Run("holdout_cancel_refused", func(t *testing.T) {
		settingstest.Set(t, pool, evalsvc.HoldoutsEnabledKey, "true")
		pause, err := store.ReadInstanceIntakePause(t.Context(), store.New(pool))
		if err != nil || pause.RowMissing {
			t.Fatalf("intake pause singleton missing=%v, err=%v", pause.RowMissing, err)
		}
		t.Cleanup(func() {
			cliMustExec(t, pool, `UPDATE instance_intake_pause SET active=$1,since=$2 WHERE id`, pause.Active, pause.Since)
		})
		cliMustExec(t, pool, `UPDATE instance_intake_pause SET active=false,since=NULL WHERE id`)
		_, _, runID := seedEvalHoldoutPlacement(t, pool, owner, repo)
		before := evalHoldoutRowJSON(t, pool, evalHoldoutRunRowQuery, runID)
		rec := bearerReqBody(router, http.MethodPost, inputs(runID), token, evalHoldoutCancelBody)
		requireEvalRefusal(t, rec.Code, rec.Body.Bytes())
		requireUnchanged(t, runID, before)
	})

	t.Run("foreign_orphan_is_not_found", func(t *testing.T) {
		runID := seedEvalTrialRun(t, pool, owner, repo, "queued", true)
		before := evalHoldoutRowJSON(t, pool, evalHoldoutRunRowQuery, runID)
		rec := bearerReqBody(router, http.MethodPost, inputs(runID), otherToken, evalHoldoutCancelBody)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("another user's orphan cancel = %d %s, want 404", rec.Code, rec.Body)
		}
		requireUnchanged(t, runID, before)
	})

	t.Run("other_inputs_on_orphan_refused", func(t *testing.T) {
		runID := seedEvalTrialRun(t, pool, owner, repo, "queued", true)
		before := evalHoldoutRowJSON(t, pool, evalHoldoutRunRowQuery, runID)
		for _, body := range []string{
			`{"kind":"answer","body":"yes"}`,
			`{"kind":"follow_up","body":"one more thing"}`,
			`{"kind":"approve_plan"}`,
			`{"kind":"reject_plan","body":"no"}`,
			`{"kind":"revise_plan","body":"change it"}`,
			`{"kind":"stop"}`,
			`{"kind":"scope","body":"1"}`,
			`{"kind":"pause","body":"now"}`,
			`{"kind":"pause_cancel"}`,
			`{"kind":"extend","body":"3600"}`,
		} {
			rec := bearerReqBody(router, http.MethodPost, inputs(runID), token, body)
			requireEvalRefusal(t, rec.Code, rec.Body.Bytes())
			requireUnchanged(t, runID, before)
		}
	})

	// A worker still flying an orphaned trial reports into a run whose eval_trials link is gone: the
	// real worker route answers 409 with the stale-claim disposition, not 500.
	for _, status := range []string{"claimed", "running"} {
		t.Run("worker_state_report_on_orphan_is_stale_claim_"+status, func(t *testing.T) {
			workerID := uuid.New()
			workerToken := uuid.NewString()
			cliMustExec(t, pool, `INSERT INTO workers (id,user_id,name,token_hash,status,last_heartbeat_at)
				VALUES ($1,$2,$3,$4,'online',now())`, workerID, owner, workerID.String(), jointoken.Hash(workerToken))
			t.Cleanup(func() {
				cliMustExec(t, pool, `DELETE FROM runs WHERE worker_id=$1`, workerID)
				cliMustExec(t, pool, `DELETE FROM workers WHERE id=$1`, workerID)
			})
			runID := seedEvalTrialRun(t, pool, owner, repo, status, true)
			cliMustExec(t, pool, `UPDATE runs SET worker_id=$2, claim_generation=1, claimed_at=now() WHERE id=$1`, runID, workerID)
			rec := bearerReqBody(router, http.MethodPost, "/api/worker/runs/"+runID.String()+"/state", workerToken,
				`{"status":"running","claim_generation":1}`)
			if rec.Code != http.StatusConflict {
				t.Fatalf("worker state report on an orphaned %s trial: status %d, body %s, want 409", status, rec.Code, rec.Body)
			}
			var resp map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response %q: %v", rec.Body, err)
			}
			if resp["disposition"] != "stale_claim" {
				t.Fatalf("response = %s, want disposition stale_claim", rec.Body)
			}
		})
	}

	t.Run("resume_now_on_paused_orphan_refused", func(t *testing.T) {
		runID := seedEvalTrialRun(t, pool, owner, repo, "queued", true)
		cliMustExec(t, pool, `UPDATE runs SET status='paused', hold_reason='budget_exhausted' WHERE id=$1`, runID)
		before := evalHoldoutRowJSON(t, pool, evalHoldoutRunRowQuery, runID)
		rec := bearerReqBody(router, http.MethodPost, "/api/runs/"+runID.String()+"/resume-now", token, "")
		requireEvalRefusal(t, rec.Code, rec.Body.Bytes())
		requireUnchanged(t, runID, before)
	})
}
