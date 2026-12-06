package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/forgesvc"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4900: a trial reclaimed at generation 2 (queued to claimed to running) is the one live claim, so the
// real artifact route accepts the generation-2 upload and refuses the generation-1 flight's.
func TestEvalReclaimedTrialArtifactRouteLiveDB(t *testing.T) {
	fixture, _, pool := cliLiveDB(t)
	forges := forgesvc.New(fixture.q, fixture.box, time.Second, nil)
	h := New(pool, fixture.q, fixture.cfg, fixture.box, forges, fixture.wsvc, nil, fixture.hub, fixture.settings)
	router := h.WorkerRoutes(mw.NewLimiter(100, time.Minute, nil))
	owner := cliSeedUser(t, pool, false)
	repo := cliSeedOwnedRepo(t, pool, owner)
	workerID := uuid.New()
	token := uuid.NewString()
	cliMustExec(t, pool, `INSERT INTO workers (id,user_id,name,token_hash,status)
		VALUES ($1,$2,$3,$4,'online')`, workerID, owner, workerID.String(), jointoken.Hash(token))

	// The worker has a NULL heartbeat, so a later in-package sweep could settle its run: remove the rows.
	t.Cleanup(func() {
		cliMustExec(t, pool, `DELETE FROM evals WHERE owner_user_id=$1`, owner)
		cliMustExec(t, pool, `DELETE FROM runs WHERE user_id=$1`, owner)
		cliMustExec(t, pool, `DELETE FROM workers WHERE id=$1`, workerID)
	})

	ctx := t.Context()
	e, err := fixture.q.CreateEval(ctx, store.CreateEvalParams{
		OwnerUserID: owner, RepoID: repo, IdempotencyKey: "worker-artifact-reclaim", IssueIid: 9,
		IssueDigest: strings.Repeat("a", 64), BaseSha: strings.Repeat("b", 40),
		MaxTrials: 1, TrialWallSeconds: 7200, AdmissionSummary: []byte("{}"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.q.ConfirmEval(ctx, store.ConfirmEvalParams{ID: e.ID, OwnerUserID: owner, Revision: 1}); err != nil {
		t.Fatal(err)
	}
	candidate, err := fixture.q.CreateEvalCandidate(ctx, store.CreateEvalCandidateParams{
		EvalID: e.ID, Label: "a", Harness: "claude", Model: "sonnet", Trials: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	trial, err := fixture.q.CreateEvalTrial(ctx, store.CreateEvalTrialParams{CandidateID: candidate.ID, Ordinal: 1})
	if err != nil {
		t.Fatal(err)
	}
	trial, err = fixture.q.AdmitEvalTrial(ctx, store.AdmitEvalTrialParams{TrialID: trial.ID, OwnerUserID: owner})
	if err != nil || !trial.RunID.Valid {
		t.Fatalf("admit trial: run=%v error=%v", trial.RunID, err)
	}
	runID := uuid.UUID(trial.RunID.Bytes)
	// The reclaimed state by fixture: generation 2, running, the claim never released.
	cliMustExec(t, pool, `UPDATE runs SET status='running', worker_id=$2, claim_generation=2,
		claimed_at=now(), started_at=now(), first_started_at=now() WHERE id=$1`, runID, workerID)
	if _, err = fixture.q.StampEvalTrialDeadline(ctx, trial.RunID); err != nil {
		t.Fatal(err)
	}
	send := func(generation string, want int) {
		t.Helper()
		req := evalArtifactRequest(runID, nil)
		if want != http.StatusOK {
			req = evalArtifactRequest(runID, evalUnreadPacket{t})
		}
		sizeOnlyEvalArtifact(req)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Eval-Claim-Generation", generation)
		req.Header.Set("X-Eval-Patch-Size", "2097153")
		req.Header.Set("X-Eval-Pack-Size", "0")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("generation %s: status = %d, want %d, body = %s", generation, rec.Code, want, rec.Body.String())
		}
	}
	send("1", http.StatusConflict)
	send("2", http.StatusOK)
	run, err := fixture.q.GetRunByID(ctx, runID)
	if err != nil || !run.ClaimReleasedAt.Valid {
		t.Fatalf("accepted generation-2 upload did not release the claim: %v", err)
	}
}
