package evalsvc

import (
	"bytes"
	"encoding/base64"
	"errors"
	"os"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/evalartifact"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestIngestArtifactValidatesBeforeOpeningTransaction(t *testing.T) {
	svc := New(nil, nil, nil)
	worker := store.Worker{ID: uuid.New()}
	req := ArtifactUpload{ClaimGeneration: 1, HeadSHA: "420707a038474215432399b4cb60b53115984b37"}
	if _, err := svc.IngestArtifact(t.Context(), worker, uuid.New(), req); !errors.Is(err, evalartifact.ErrInvalid) {
		t.Fatalf("malformed artifact: %v", err)
	}
	req = ArtifactUpload{ClaimGeneration: 1, Outcome: ArtifactDiffTooLarge, PatchSize: evalartifact.MaxPatchBytes}
	if _, err := svc.IngestArtifact(t.Context(), worker, uuid.New(), req); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("size at the cap: %v", err)
	}
}

func testArtifact(t *testing.T) ArtifactUpload {
	t.Helper()
	// One thin pack with a neutral commit and a delta against the pinned base.
	const wire = `UEFDSwAAAAIAAAADlgx4nI2KOwoCMRBA+5xiekEms8magIiNR/AAM8kEA+6HkLXY07t4Al/xeMXr
TRWKRzs4S5Q4Zu+yWnVxyITJOimqPuBIEtGs3HTuEJAvnNiXLJKReECNQUqkyIjRiRsJKUgyvPXX
0uC5V3h8+A1XPXzf9nqu81E13wDhhAcmLdNUe9f/bvMbuPVaOHXzBf+xPJiiAnicMzQwMDMxUShO
zC3ISWVYXbhZP1qsgq9eiO+fgz+P6Y8XVzcCALixDJr3AcYWoj9mQ7A0nIIlQSiQ5w1L9L/PeJzb
FHAwYIORBn9yRmJeemqKQlFqcn5RChcAbvoIoDeJRsZpqJqzRXePrumsUkAGb2fa`
	pack, err := base64.StdEncoding.DecodeString(wire)
	if err != nil {
		t.Fatal(err)
	}
	return ArtifactUpload{
		ClaimGeneration: 1, Patch: []byte("fixture patch"), Pack: pack,
		BaseSHA:    "80a7aca5fdbbd02a30e98bf929a0094b462028bc",
		HeadSHA:    "345707a038474215432399b4cb60b53115984b37",
		TreeSHA:    "f50134122ca9d54de1e493d20c14bfee58062b90",
		NeutralSHA: "420707a038474215432399b4cb60b53115984b37",
	}
}

type artifactFixture struct {
	pool                   *pgxpool.Pool
	q                      *store.Queries
	svc                    *Service
	worker                 store.Worker
	evalID, trialID, runID uuid.UUID
}

func newArtifactFixture(t *testing.T, base string, claimAgeSeconds int32) artifactFixture {
	t.Helper()
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL is unset")
	}
	ctx := t.Context()
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	owner, conn, repo, workerID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO users (id,email,password_hash) VALUES ($1,$2,'x')`, owner, owner.String()+"@eval.test")
	exec(`INSERT INTO forge_connections
		(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext)
		VALUES ($1,$2,'gitlab','https://forge.test','bot',1,$3)`, conn, owner, []byte{1})
	exec(`INSERT INTO repos (id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch,enabled)
		VALUES ($1,$2,42,'g/eval','https://forge.test/g/eval','main',true)`, repo, conn)
	exec(`INSERT INTO workers (id,user_id,name,token_hash,status,protocol_capabilities)
		VALUES ($1,$2,'eval worker',$3,'online',ARRAY['eval_trial_v1'])`, workerID, owner, workerID[:])
	q := store.New(pool)
	worker, err := q.GetWorkerForUpdate(ctx, workerID)
	if err != nil {
		t.Fatal(err)
	}
	eval, err := q.CreateEval(ctx, store.CreateEvalParams{
		OwnerUserID: owner, RepoID: repo, IdempotencyKey: "artifact", IssueIid: 9,
		IssueDigest: fixedIssueDigest, BaseSha: base, MaxTrials: 1, TrialWallSeconds: 7200, AdmissionSummary: []byte("{}"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.ConfirmEval(ctx, store.ConfirmEvalParams{ID: eval.ID, OwnerUserID: owner, Revision: 1}); err != nil {
		t.Fatal(err)
	}
	candidate, err := q.CreateEvalCandidate(ctx, store.CreateEvalCandidateParams{
		EvalID: eval.ID, Label: "a", Harness: "claude", Model: "sonnet", Effort: "medium", Trials: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	trial, err := q.CreateEvalTrial(ctx, store.CreateEvalTrialParams{CandidateID: candidate.ID, Ordinal: 1})
	if err != nil {
		t.Fatal(err)
	}
	trial, err = q.AdmitEvalTrial(ctx, store.AdmitEvalTrialParams{TrialID: trial.ID, OwnerUserID: owner})
	if err != nil {
		t.Fatal(err)
	}
	runID := uuid.UUID(trial.RunID.Bytes)
	exec(`UPDATE runs SET status='running', worker_id=$2, claim_generation=1,
		claimed_at=now()-make_interval(secs=>$3::int), started_at=now(), first_started_at=now()
		WHERE id=$1`, runID, worker.ID, claimAgeSeconds)
	if _, err := q.StampEvalTrialDeadline(ctx, pgconv.UUID(runID)); err != nil {
		t.Fatal(err)
	}
	return artifactFixture{pool: pool, q: q, svc: New(pool, nil, nil), worker: worker, evalID: eval.ID, trialID: trial.ID, runID: runID}
}

const fixedIssueDigest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestEvalArtifactDuplicateReplayLiveDB(t *testing.T) {
	req := testArtifact(t)
	f := newArtifactFixture(t, req.BaseSHA, 0)
	ctx := t.Context()
	if _, err := f.pool.Exec(ctx, `INSERT INTO run_usage (run_id,model,input_tokens,cost_usd)
		VALUES ($1,'sonnet',123,0.012345)`, f.runID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO run_messages (run_id,seq,kind,agent,claim_generation,payload)
		VALUES ($1,1,'limit_wait','worker',1,'{}'), ($1,2,'limit_wait','worker',1,'{}'),
		       ($1,3,'limit_wait','worker',NULL,'{}')
		ON CONFLICT DO NOTHING`, f.runID); err != nil {
		t.Fatal(err)
	}
	first, err := f.svc.IngestArtifact(ctx, f.worker, f.runID, req)
	if err != nil || first.ID == uuid.Nil {
		t.Fatalf("first receipt = %v, %v", first, err)
	}
	// A later accounting correction must not rewrite the frozen snapshot on replay.
	if _, err := f.pool.Exec(ctx, `UPDATE run_usage SET input_tokens=456, cost_usd=0.02 WHERE run_id=$1`, f.runID); err != nil {
		t.Fatal(err)
	}
	got, err := f.svc.IngestArtifact(ctx, f.worker, f.runID, req)
	if err != nil || got != first {
		t.Fatalf("replay = %v, %v, want %v", got, err, first)
	}
	run, err := f.q.GetRunByIDForUpdate(ctx, f.runID)
	if err != nil || run.Status != "completed" || !run.ClaimReleasedAt.Valid {
		t.Fatalf("run not completed with a closed claim: %s, %v, %v", run.Status, run.ClaimReleasedAt, err)
	}
	trial, err := f.q.GetEvalTrialByRun(ctx, pgconv.UUID(f.runID))
	if err != nil || trial.Status != "completed" || trial.UsageFinalizedAt != run.FinishedAt ||
		trial.LimitWaitCount.Int32 != 2 || trial.CostStatus.String != "metered" || !trial.CostUsd.Valid ||
		!bytes.Equal(trial.Patch, req.Patch) || !bytes.Equal(trial.NeutralPack, req.Pack) {
		t.Fatalf("trial has incorrect terminal snapshot: %+v, %v", trial, err)
	}
	var originalUsage bool
	if err := f.pool.QueryRow(ctx, `SELECT cost_usd=0.012345 AND (usage_snapshot->>'input_tokens')::bigint=123
		FROM eval_trials WHERE id=$1`, f.trialID).Scan(&originalUsage); err != nil || !originalUsage {
		t.Fatalf("snapshot lost original usage: %t, %v", originalUsage, err)
	}
	req.ClaimGeneration++
	if _, err := f.svc.IngestArtifact(ctx, f.worker, f.runID, req); !errors.Is(err, ErrStaleClaim) {
		t.Fatalf("replay from stale generation: %v", err)
	}
}

func TestEvalArtifactDiffTooLargeSettlesLiveDB(t *testing.T) {
	f := newArtifactFixture(t, testArtifact(t).BaseSHA, 0)
	ctx := t.Context()
	req := ArtifactUpload{ClaimGeneration: 1, Outcome: ArtifactDiffTooLarge, PackSize: evalartifact.MaxPackBytes + 1}
	receipt, err := f.svc.IngestArtifact(ctx, f.worker, f.runID, req)
	if err != nil || receipt.ID == uuid.Nil {
		t.Fatalf("size-only receipt = %v, %v", receipt, err)
	}
	run, err := f.q.GetRunByIDForUpdate(ctx, f.runID)
	if err != nil || run.Status != "failed" || run.FailureReason.String != ArtifactDiffTooLarge || !run.ClaimReleasedAt.Valid {
		t.Fatalf("size-only run = %s, %v, %v, %v", run.Status, run.FailureReason, run.ClaimReleasedAt, err)
	}
	trial, err := f.q.GetEvalTrialByRun(ctx, pgconv.UUID(f.runID))
	if err != nil || trial.Status != "failed" || trial.FailureReason.String != ArtifactDiffTooLarge ||
		trial.Patch != nil || trial.NeutralPack != nil || trial.CostStatus.String != "unreported" || trial.CostUsd.Valid ||
		!trial.UsageFinalizedAt.Valid {
		t.Fatalf("size-only trial = %+v, %v", trial, err)
	}
	eval, err := f.svc.Get(ctx, f.worker.UserID, f.evalID)
	if err != nil || eval.Status != "completed" {
		t.Fatalf("eval with a terminal trial = %+v, %v", eval, err)
	}
	req.PackSize++
	if _, err := f.svc.IngestArtifact(ctx, f.worker, f.runID, req); !errors.Is(err, ErrArtifactConflict) {
		t.Fatalf("changed size replay: %v", err)
	}
}

func TestEvalArtifactRejectsExpiredClaimLiveDB(t *testing.T) {
	req := testArtifact(t)
	f := newArtifactFixture(t, req.BaseSHA, trialWallSeconds+1)
	ctx := t.Context()
	if _, err := f.svc.IngestArtifact(ctx, f.worker, f.runID, req); !errors.Is(err, ErrTrialDeadline) {
		t.Fatalf("expired upload: %v", err)
	}
	trial, err := f.q.GetEvalTrialByRun(ctx, pgconv.UUID(f.runID))
	if err != nil || trial.Status != "running" || trial.ArtifactReceiptID.Valid || trial.UsageFinalizedAt.Valid {
		t.Fatalf("expired upload changed trial: %+v, %v", trial, err)
	}
}

func TestEvalArtifactNoParallelReplacementLiveDB(t *testing.T) {
	req := testArtifact(t)
	f := newArtifactFixture(t, req.BaseSHA, 0)
	ctx := t.Context()
	// Race a validated artifact against a different, size-only terminal outcome.
	requests := []ArtifactUpload{req, {ClaimGeneration: 1, Outcome: ArtifactDiffTooLarge, PackSize: evalartifact.MaxPackBytes + 1}}
	type result struct {
		index   int
		receipt ArtifactReceipt
		err     error
	}
	start := make(chan struct{})
	results := make(chan result, len(requests))
	var group sync.WaitGroup
	for i, upload := range requests {
		group.Go(func() {
			<-start
			receipt, err := f.svc.IngestArtifact(ctx, f.worker, f.runID, upload)
			results <- result{index: i, receipt: receipt, err: err}
		})
	}
	close(start)
	group.Wait()
	close(results)
	wins := 0
	for r := range results {
		if errors.Is(r.err, ErrArtifactConflict) {
			continue
		}
		if r.err != nil || r.receipt.ID == uuid.Nil {
			t.Fatalf("upload %d = %v, %v", r.index, r.receipt, r.err)
		}
		wins++
		again, err := f.svc.IngestArtifact(ctx, f.worker, f.runID, requests[r.index])
		if err != nil || again != r.receipt {
			t.Fatalf("winner replay = %v, %v, want %v", again, err, r.receipt)
		}
	}
	if wins != 1 {
		t.Fatalf("uploads accepted = %d, want 1", wins)
	}
}
