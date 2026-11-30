package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/forgesvc"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestEvalArtifactReceiptReplayLiveDB(t *testing.T) {
	fixture, _, pool := cliLiveDB(t)
	forges := forgesvc.New(fixture.q, fixture.box, time.Second, nil)
	h := New(pool, fixture.q, fixture.cfg, fixture.box, forges, fixture.wsvc, nil, fixture.hub, fixture.settings)
	router := h.WorkerRoutes(mw.NewLimiter(100, time.Minute, nil))
	owner := cliSeedUser(t, pool, false)
	repo := cliSeedOwnedRepo(t, pool, owner)
	workerID := uuid.New()
	token, otherToken := uuid.NewString(), uuid.NewString()
	for id, credential := range map[uuid.UUID]string{workerID: token, uuid.New(): otherToken} {
		cliMustExec(t, pool, `INSERT INTO workers (id,user_id,name,token_hash,status)
			VALUES ($1,$2,$3,$4,'online')`, id, owner, id.String(), jointoken.Hash(credential))
	}

	ctx := t.Context()
	e, err := fixture.q.CreateEval(ctx, store.CreateEvalParams{
		OwnerUserID: owner, RepoID: repo, IdempotencyKey: "worker-artifact", IssueIid: 9,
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
	cliMustExec(t, pool, `UPDATE runs SET status='running', worker_id=$2, claim_generation=1,
		claimed_at=now(), started_at=now(), first_started_at=now() WHERE id=$1`, runID, workerID)
	if _, err = fixture.q.StampEvalTrialDeadline(ctx, trial.RunID); err != nil {
		t.Fatal(err)
	}
	send := func(credential, generation, size string, want int) evalsvc.ArtifactReceipt {
		t.Helper()
		req := evalArtifactRequest(runID, nil)
		if want != http.StatusOK && size == "2097153" {
			req = evalArtifactRequest(runID, evalUnreadPacket{t})
		}
		sizeOnlyEvalArtifact(req)
		req.Header.Set("Authorization", "Bearer "+credential)
		req.Header.Set("X-Eval-Claim-Generation", generation)
		req.Header.Set("X-Eval-Patch-Size", size)
		req.Header.Set("X-Eval-Pack-Size", "0")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("status = %d, want %d, body = %s", rec.Code, want, rec.Body.String())
		}
		var receipt evalsvc.ArtifactReceipt
		if want == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &receipt); err != nil || receipt.ID == uuid.Nil {
				t.Fatalf("invalid receipt %s: %v", rec.Body.String(), err)
			}
		}
		return receipt
	}
	first := send(token, "1", "2097153", http.StatusOK)
	run, err := fixture.q.GetRunByID(ctx, runID)
	if err != nil || !run.ClaimReleasedAt.Valid {
		t.Fatalf("accepted upload did not release claim: %v", err)
	}
	if retry := send(token, "1", "2097153", http.StatusOK); retry != first {
		t.Fatalf("replayed receipt = %v, want %v", retry, first)
	}
	send(otherToken, "1", "2097153", http.StatusNotFound)
	send(token, "2", "2097153", http.StatusConflict)
	send(token, "1", "2097154", http.StatusConflict)
}
