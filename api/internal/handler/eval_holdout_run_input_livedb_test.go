package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/settings/settingstest"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// evalHoldoutCancelBody is the one cancel input the ordinary-run control and the
// holdout refusal both send, so the only difference between the two requests is the
// run they target.
const evalHoldoutCancelBody = `{"kind":"cancel"}`

// evalRefusalGuidance is the approved wording of the eval-controlled-run refusal, pinned as a
// literal rather than read from the production sentinel so a reworded or trial-only message
// fails the tests that use it.
const evalRefusalGuidance = "this run is controlled through its eval; to stop it, cancel the eval"

// The three snapshots one refused input must leave untouched.
const (
	evalHoldoutRunRowQuery     = `SELECT row_to_json(x)::text FROM runs x WHERE id=$1`
	evalHoldoutAttemptRowQuery = `SELECT row_to_json(x)::text FROM eval_holdout_attempts x WHERE id=$1`
	evalHoldoutEvalRowQuery    = `SELECT row_to_json(x)::text FROM evals x WHERE id=$1`
)

// TestCreateRunInputRefusesEvalHoldoutLiveDB drives POST /api/runs/{id}/inputs through the
// real router and a real database. An ordinary queued issue run takes the same cancel body
// and is cancelled server-side, so the refusals below are not a route that refuses
// everything. An eval holdout run is refused with 409 eval_input_not_allowed for both a
// cancel and a follow-up, its run, attempt and eval rows stay byte-identical and no input
// row is queued; cancelling the eval then still revokes the attempt and leaves the
// holdout run alone.
func TestCreateRunInputRefusesEvalHoldoutLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	owner := cliSeedUser(t, pool, false)
	token := cliMintToken(t, pool, owner, "user")
	// One owner repo for every subtest: a second cliSeedOwnedRepo for the same owner
	// would violate forge_connections UNIQUE (user_id, forge_type, base_url).
	repo := cliSeedOwnedRepo(t, pool, owner)
	settingstest.Set(t, pool, evalsvc.HoldoutsEnabledKey, "true")

	pause, err := store.ReadInstanceIntakePause(t.Context(), store.New(pool))
	if err != nil || pause.RowMissing {
		t.Fatalf("intake pause singleton missing=%v, err=%v", pause.RowMissing, err)
	}
	// Runs after every subtest's own cleanup: it removes the control run and any holdout
	// run a fixture left behind, and restores the pause.
	t.Cleanup(func() {
		cliMustExec(t, pool, `UPDATE instance_intake_pause SET active=$1,since=$2 WHERE id`, pause.Active, pause.Since)
		cliMustExec(t, pool, `DELETE FROM runs WHERE user_id=$1`, owner)
	})
	cliMustExec(t, pool, `UPDATE instance_intake_pause SET active=false,since=NULL WHERE id`)

	inputsPath := func(runID uuid.UUID) string { return "/api/runs/" + runID.String() + "/inputs" }

	t.Run("ordinary_issue_cancel_control", func(t *testing.T) {
		ctl := uuid.New()
		cliMustExec(t, pool, `INSERT INTO runs (id,user_id,repo_id,issue_iid,issue_title,issue_description,status,kind)
			VALUES ($1,$2,$3,42,'Control','','queued','issue')`, ctl, owner, repo)

		rec := bearerReqBody(router, http.MethodPost, inputsPath(ctl), token, evalHoldoutCancelBody)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("cancel of an ordinary queued issue run: status %d, body %s, want 202", rec.Code, rec.Body)
		}
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode cancel response %q: %v", rec.Body, err)
		}
		if serverSide, ok := resp["server_side"].(bool); !ok || !serverSide {
			t.Errorf("server_side = %v, want true (body %s)", resp["server_side"], rec.Body)
		}
		// The 202 alone proves nothing: the service discards the cancel's row count, so
		// read the run back.
		var status, stopKind string
		if err := pool.QueryRow(t.Context(), `SELECT status, COALESCE(stop_kind,'') FROM runs WHERE id=$1`, ctl).
			Scan(&status, &stopKind); err != nil {
			t.Fatalf("read control run: %v", err)
		}
		if status != "cancelled" || stopKind != "cancelled" {
			t.Errorf("control run status=%q stop_kind=%q, want cancelled/cancelled", status, stopKind)
		}
		if n := evalHoldoutInputRows(t, pool, ctl); n != 0 {
			t.Errorf("a server-side cancel queued %d run_user_inputs rows, want 0", n)
		}
	})

	for _, tc := range []struct{ name, body string }{
		{"eval_holdout_cancel", evalHoldoutCancelBody},
		{"eval_holdout_follow_up", `{"kind":"follow_up","body":"one more thing"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evalID, attempt, runID := seedEvalHoldoutPlacement(t, pool, owner, repo)
			runBefore := evalHoldoutRowJSON(t, pool, evalHoldoutRunRowQuery, runID)
			attemptBefore := evalHoldoutRowJSON(t, pool, evalHoldoutAttemptRowQuery, attempt)
			evalBefore := evalHoldoutRowJSON(t, pool, evalHoldoutEvalRowQuery, evalID)

			rec := bearerReqBody(router, http.MethodPost, inputsPath(runID), token, tc.body)

			// Read the body defensively: on a build that accepts the input the 202 body
			// has no reason or error, and an unchecked assertion would panic instead of
			// failing the test.
			var resp map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Errorf("decode response %q: %v", rec.Body, err)
			}
			reason, _ := resp["reason"].(string)
			message, _ := resp["error"].(string)
			if rec.Code != http.StatusConflict {
				t.Errorf("status = %d, want 409 (body %s)", rec.Code, rec.Body)
			}
			if reason != "eval_input_not_allowed" {
				t.Errorf("reason = %q, want eval_input_not_allowed (body %s)", reason, rec.Body)
			}
			if message != evalRefusalGuidance {
				t.Errorf("error = %q, want %q", message, evalRefusalGuidance)
			}

			for _, row := range []struct {
				name, query string
				id          uuid.UUID
				before      string
			}{
				{"run", evalHoldoutRunRowQuery, runID, runBefore},
				{"eval_holdout_attempts", evalHoldoutAttemptRowQuery, attempt, attemptBefore},
				{"evals", evalHoldoutEvalRowQuery, evalID, evalBefore},
			} {
				if after := evalHoldoutRowJSON(t, pool, row.query, row.id); after != row.before {
					t.Errorf("the refused input changed the %s row:\nbefore: %s\nafter:  %s", row.name, row.before, after)
				}
			}
			if n := evalHoldoutInputRows(t, pool, runID); n != 0 {
				t.Errorf("the refused input queued %d run_user_inputs rows, want 0", n)
			}

			// The owner's way to stop a holdout run is its eval.
			view, err := evalsvc.New(pool, nil, nil).Cancel(t.Context(), owner, evalID)
			switch {
			case err != nil:
				t.Errorf("cancel the eval: %v", err)
			case view.Status != "cancelled":
				t.Errorf("cancelled eval status = %q, want cancelled", view.Status)
			}
			var attemptState, runStatus string
			if err := pool.QueryRow(t.Context(), `SELECT state FROM eval_holdout_attempts WHERE id=$1`, attempt).
				Scan(&attemptState); err != nil {
				t.Fatalf("read attempt after eval cancel: %v", err)
			}
			if attemptState != "revoked" {
				t.Errorf("attempt state after eval cancel = %q, want revoked", attemptState)
			}
			if err := pool.QueryRow(t.Context(), `SELECT status FROM runs WHERE id=$1`, runID).Scan(&runStatus); err != nil {
				t.Fatalf("read holdout run after eval cancel: %v", err)
			}
			if runStatus != "queued" {
				t.Errorf("holdout run status after eval cancel = %q, want queued", runStatus)
			}
		})
	}
}

// seedEvalHoldoutPlacement builds a fresh eval with a pending holdout attempt on the
// shared owner and repo, reserves its placement, and returns the eval, the attempt and the
// holdout run the reservation created. Its rows are removed when the calling subtest ends.
func seedEvalHoldoutPlacement(t *testing.T, pool *pgxpool.Pool, owner, repo uuid.UUID) (evalID, attempt, runID uuid.UUID) {
	t.Helper()
	evalID, attempt = uuid.New(), uuid.New()
	image := "sha256:" + strings.ReplaceAll(evalID.String()+uuid.NewString(), "-", "")
	t.Cleanup(func() {
		cliMustExec(t, pool, `DELETE FROM eval_holdout_attempts WHERE eval_id=$1`, evalID)
		cliMustExec(t, pool, `DELETE FROM evals WHERE id=$1`, evalID)
		cliMustExec(t, pool, `DELETE FROM eval_holdout_images WHERE digest=$1`, image)
	})
	cliMustExec(t, pool, `INSERT INTO evals (id,owner_user_id,repo_id,idempotency_key,issue_iid,issue_title,
		issue_body,issue_digest,base_sha,max_trials,admission_summary)
		VALUES ($1,$2,$3,$4,10,'test','',repeat('1',64),repeat('2',40),1,'{}')`, evalID, owner, repo, evalID.String())
	cliMustExec(t, pool, `INSERT INTO eval_holdout_images (digest) VALUES ($1)`, image)
	cliMustExec(t, pool, `INSERT INTO eval_holdouts (eval_id,version,bundle_digest,image_digest,base_sha,ciphertext)
		VALUES ($1,1,repeat('3',64),$2,repeat('2',40),decode('ca','hex'))`, evalID, image)
	cliMustExec(t, pool, `INSERT INTO eval_holdout_attempts (id,eval_id,version,state,deadline_at,instance_generation)
		VALUES ($1,$2,1,'pending',statement_timestamp()+interval '1 minute',
		COALESCE((SELECT generation FROM eval_holdout_policy_generations WHERE policy_key=''),0))`, attempt, evalID)

	placement, err := evalsvc.New(pool, nil, nil).ReserveHoldoutPlacement(t.Context(), attempt, evalsvc.HoldoutPlacementProfile)
	if err != nil {
		t.Fatalf("reserve holdout placement: %v", err)
	}
	return evalID, attempt, placement.RunID
}

// evalHoldoutRowJSON returns the row one of the evalHoldout*RowQuery constants selects, as
// the database's own JSON text, so any column change shows up as a different string.
func evalHoldoutRowJSON(t *testing.T, pool *pgxpool.Pool, query string, id uuid.UUID) string {
	t.Helper()
	var row string
	if err := pool.QueryRow(context.Background(), query, id).Scan(&row); err != nil {
		t.Fatalf("snapshot %q for %s: %v", query, id, err)
	}
	return row
}

// evalHoldoutInputRows counts the follow-up and control inputs queued for a run.
func evalHoldoutInputRows(t *testing.T, pool *pgxpool.Pool, runID uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM run_user_inputs WHERE run_id=$1`, runID).Scan(&n); err != nil {
		t.Fatalf("count run_user_inputs for %s: %v", runID, err)
	}
	return n
}
