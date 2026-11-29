package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// Issue #4838: the worker ownership probe carries the park cause and phase, the active side-row
// hold reason and the same-generation auth-hold fence, all from the one ownership row, as explicit
// nulls when absent. Real HTTP through the worker router against a real Postgres. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).
func TestWorkerRunOwnershipPublicationHoldFieldsLiveDB(t *testing.T) {
	ctx := context.Background()
	f := newSkewFixture(ctx, t)

	var workerID uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT id FROM workers WHERE user_id=$1`, f.owner).Scan(&workerID); err != nil {
		t.Fatal(err)
	}
	const gen = 3
	mustExecT(ctx, t, f.pool, `UPDATE runs SET status='running', worker_id=$2, claim_generation=$3, started_at=now(), branch='agent/issue-42' WHERE id=$1`,
		f.runID, workerID, gen)
	var repoID uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT repo_id FROM runs WHERE id=$1`, f.runID).Scan(&repoID); err != nil {
		t.Fatal(err)
	}
	intent, err := json.Marshal(map[string]any{
		"run_id": f.runID, "repo_id": repoID, "branch": "agent/issue-42", "claim_generation": gen,
		"original_head": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "floor": map[string]any{"kind": "absent"}, "candidate": nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('uzi.publication_resume_api', 'v1', true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO run_publication_resume (run_id, enrollment_seq, claim_generation, worker_id, intent, candidate_seq, state)
	  VALUES ($1, 1, $2, $3, $4::json, 1, 'active')`, f.runID, gen, workerID, string(intent)); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	probe := func(t *testing.T) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/worker/runs/"+f.runID.String()+"/ownership", nil)
		req.Header.Set("Authorization", "Bearer "+f.token)
		rec := httptest.NewRecorder()
		f.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("ownership = %d: %s", rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"recovery_wait_cause", "recovery_wait_phase", "publication_hold_reason", "publication_auth_hold_generation"} {
			if _, ok := body[key]; !ok {
				t.Fatalf("ownership body lacks %q: %s", key, rec.Body.String())
			}
		}
		return body
	}
	want := func(t *testing.T, body map[string]any, status string, cause, phase, reason any, fence any) {
		t.Helper()
		if body["status"] != status || body["recovery_wait_cause"] != cause || body["recovery_wait_phase"] != phase ||
			body["publication_hold_reason"] != reason || body["publication_auth_hold_generation"] != fence {
			t.Fatalf("ownership = %v, want status=%v cause=%v phase=%v reason=%v fence=%v", body, status, cause, phase, reason, fence)
		}
		if g, _ := body["claim_generation"].(float64); int64(g) != gen {
			t.Fatalf("claim_generation = %v, want %d", body["claim_generation"], gen)
		}
	}

	t.Run("a running run carries explicit nulls", func(t *testing.T) {
		want(t, probe(t), "running", nil, nil, nil, nil)
	})

	// The owner hold the typed report produces: NULL stamp, phase publication, side reason, fence.
	mustExecT(ctx, t, f.pool, `UPDATE runs SET status='recovery_wait', status_since=now(), recovery_wait_cause='forge_unreachable',
	  recovery_wait_phase='publication', recovery_retry_not_before=NULL, publication_auth_hold_generation=claim_generation WHERE id=$1`, f.runID)
	mustExecT(ctx, t, f.pool, `UPDATE run_publication_resume SET hold_reason='publication_forge_auth_rejected' WHERE run_id=$1 AND state='active'`, f.runID)
	t.Run("the auth rejection hold", func(t *testing.T) {
		want(t, probe(t), "recovery_wait", "forge_unreachable", "publication", "publication_forge_auth_rejected", float64(gen))
	})

	t.Run("a different hold reason does not carry the new reason", func(t *testing.T) {
		mustExecT(ctx, t, f.pool, `UPDATE run_publication_resume SET hold_reason='publication_model_required' WHERE run_id=$1 AND state='active'`, f.runID)
		mustExecT(ctx, t, f.pool, `UPDATE runs SET publication_auth_hold_generation=NULL WHERE id=$1`, f.runID)
		want(t, probe(t), "recovery_wait", "forge_unreachable", "publication", "publication_model_required", nil)
	})

	t.Run("a timed wait carries no hold reason", func(t *testing.T) {
		mustExecT(ctx, t, f.pool, `UPDATE run_publication_resume SET hold_reason=NULL WHERE run_id=$1 AND state='active'`, f.runID)
		mustExecT(ctx, t, f.pool, `UPDATE runs SET recovery_retry_not_before=now() + interval '1 hour' WHERE id=$1`, f.runID)
		want(t, probe(t), "recovery_wait", "forge_unreachable", "publication", nil, nil)
	})

	t.Run("a fence from another generation is reported as stored", func(t *testing.T) {
		mustExecT(ctx, t, f.pool, `UPDATE run_publication_resume SET hold_reason='publication_forge_auth_rejected' WHERE run_id=$1 AND state='active'`, f.runID)
		mustExecT(ctx, t, f.pool, `UPDATE runs SET recovery_retry_not_before=NULL, publication_auth_hold_generation=$2 WHERE id=$1`, f.runID, int64(gen-1))
		want(t, probe(t), "recovery_wait", "forge_unreachable", "publication", "publication_forge_auth_rejected", float64(gen-1))
	})

	t.Run("another hold reason keeps its own value beside a fence", func(t *testing.T) {
		mustExecT(ctx, t, f.pool, `UPDATE run_publication_resume SET hold_reason='publication_source_unavailable' WHERE run_id=$1 AND state='active'`, f.runID)
		mustExecT(ctx, t, f.pool, `UPDATE runs SET publication_auth_hold_generation=claim_generation WHERE id=$1`, f.runID)
		want(t, probe(t), "recovery_wait", "forge_unreachable", "publication", "publication_source_unavailable", float64(gen))
	})

	t.Run("a timed forge_unreachable wait carries its stamp and no owner-hold shape", func(t *testing.T) {
		mustExecT(ctx, t, f.pool, `UPDATE run_publication_resume SET hold_reason=NULL WHERE run_id=$1 AND state='active'`, f.runID)
		mustExecT(ctx, t, f.pool, `UPDATE runs SET publication_auth_hold_generation=NULL, recovery_retry_not_before=now() + interval '1 hour' WHERE id=$1`, f.runID)
		body := probe(t)
		want(t, body, "recovery_wait", "forge_unreachable", "publication", nil, nil)
		if body["recovery_retry_not_before"] == nil {
			t.Fatalf("a timed wait lost its recovery_retry_not_before: %v", body)
		}
	})

	t.Run("after the owner's Resume the reason and phase are gone and the fence column keeps its value", func(t *testing.T) {
		mustExecT(ctx, t, f.pool, `UPDATE run_publication_resume SET hold_reason='publication_forge_auth_rejected' WHERE run_id=$1 AND state='active'`, f.runID)
		mustExecT(ctx, t, f.pool, `UPDATE runs SET recovery_retry_not_before=NULL, publication_auth_hold_generation=claim_generation WHERE id=$1`, f.runID)
		// The real owner Resume (the service call the resume-now handler makes): queued, same worker
		// and generation, cause cleared. The database clears the phase and the side-row reason when
		// the park is left.
		svc := workersvc.New(store.New(f.pool), newHandlerTestBox(t), workersvc.Params{RunTimeout: time.Hour})
		svc.SetTxBeginner(f.pool)
		run, err := store.New(f.pool).GetRunByID(ctx, f.runID)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := svc.ResumePublicationForgeHold(ctx, f.owner, run); err != nil || !ok {
			t.Fatalf("ResumePublicationForgeHold = %v, %v", ok, err)
		}
		want(t, probe(t), "queued", nil, nil, nil, float64(gen))
	})
}

// The applied publication_forge_auth_rejected park answers 200 with publication_hold_receipt
// {reason, claim_generation}; a duplicate replay answers 409 without it. Real HTTP through the
// worker router against a real Postgres.
func TestWorkerRunStatePublicationHoldReceiptLiveDB(t *testing.T) {
	ctx := context.Background()
	f := newSkewFixture(ctx, t)
	var workerID, userID, repoID uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT w.id, w.user_id FROM workers w WHERE w.user_id=$1`, f.owner).Scan(&workerID, &userID); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `SELECT repo_id FROM runs WHERE id=$1`, f.runID).Scan(&repoID); err != nil {
		t.Fatal(err)
	}
	const gen = 2
	mustExecT(ctx, t, f.pool, `UPDATE workers SET protocol_capabilities=ARRAY['publication_resume_v1'] WHERE id=$1`, workerID)
	mustExecT(ctx, t, f.pool, `UPDATE runs SET status='running', worker_id=$2, claim_generation=$3, started_at=now(), branch='agent/issue-42' WHERE id=$1`,
		f.runID, workerID, gen)
	mustExecT(ctx, t, f.pool, `INSERT INTO recovery_custody_holds
	  (user_id,repo_id,run_id,generation,state,original_worker_id,original_worker_identity,live_worker_id,live_run_id,inventory_guarded)
	  VALUES ($1,$2,$3,$4,'open',$5,'fixture',$5,$3,false)`, userID, repoID, f.runID, gen, workerID)
	intent, err := json.Marshal(map[string]any{
		"run_id": f.runID, "repo_id": repoID, "branch": "agent/issue-42", "claim_generation": gen,
		"original_head": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "floor": map[string]any{"kind": "absent"}, "candidate": nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('uzi.publication_resume_api', 'v1', true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO run_publication_resume (run_id, enrollment_seq, claim_generation, worker_id, intent, candidate_seq, state)
	  VALUES ($1, 1, $2, $3, $4::json, 1, 'active')`, f.runID, gen, workerID, string(intent)); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	body := `{"status":"recovery_wait","recovery_cause":"forge_unreachable","recovery_phase":"publication","publication_hold_reason":"publication_forge_auth_rejected","claim_generation":2}`
	rec := f.post(t, "/api/worker/runs/"+f.runID.String()+"/state", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("hold = %d: %s", rec.Code, rec.Body.String())
	}
	var ack struct {
		Receipt *struct {
			Reason          string `json:"reason"`
			ClaimGeneration int64  `json:"claim_generation"`
		} `json:"publication_hold_receipt"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ack); err != nil {
		t.Fatal(err)
	}
	if ack.Receipt == nil || ack.Receipt.Reason != "publication_forge_auth_rejected" || ack.Receipt.ClaimGeneration != gen {
		t.Fatalf("receipt = %+v in %s, want {publication_forge_auth_rejected %d}", ack.Receipt, rec.Body.String(), gen)
	}

	dup := f.post(t, "/api/worker/runs/"+f.runID.String()+"/state", body)
	if dup.Code != http.StatusConflict {
		t.Fatalf("duplicate = %d: %s, want 409", dup.Code, dup.Body.String())
	}
	var dupBody map[string]any
	if err := json.Unmarshal(dup.Body.Bytes(), &dupBody); err != nil {
		t.Fatal(err)
	}
	if _, present := dupBody["publication_hold_receipt"]; present {
		t.Fatalf("a duplicate replay carries a receipt: %s", dup.Body.String())
	}
}
