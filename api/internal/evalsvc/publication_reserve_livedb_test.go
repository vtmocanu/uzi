package evalsvc

import (
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/evalartifact"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestEvalPublicationWaitsForSiblingSettlementLiveDB(t *testing.T) {
	artifact := testArtifact(t)
	f := newArtifactFixture(t, artifact.BaseSHA, 0)
	ctx := t.Context()
	owner := f.worker.UserID
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}

	// Seed a confirmed GitHub publication binding and add a second trial to
	// the single-trial artifact fixture before ingesting the first result.
	eval, err := f.q.GetEvalForOwner(ctx, store.GetEvalForOwnerParams{ID: f.evalID, OwnerUserID: owner})
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE forge_connections SET forge_type='github', base_url='https://api.github.com',
		last_verified_at=now() WHERE user_id=$1`, owner)
	exec(`UPDATE repos SET web_url='https://github.com/example/eval', forge_project_id=481100000042 WHERE id=$1`, eval.RepoID)
	exec(`INSERT INTO eval_publication_settings (eval_id, eval_revision, policy_revision, connection_id,
		forge_origin, forge_project_id, target_ref)
		SELECT e.id, e.revision, 0, r.connection_id, 'https://api.github.com', r.forge_project_id, 'refs/heads/main'
		FROM evals e JOIN repos r ON r.id=e.repo_id WHERE e.id=$1`, f.evalID)
	exec(`UPDATE evals SET max_trials=5, trial_settings='{"version":1}' WHERE id=$1`, f.evalID)
	var candidateID uuid.UUID
	if err := f.pool.QueryRow(ctx, `UPDATE eval_candidates SET trials=2 WHERE eval_id=$1 RETURNING id`,
		f.evalID).Scan(&candidateID); err != nil {
		t.Fatal(err)
	}
	sibling, err := f.q.CreateEvalTrial(ctx, store.CreateEvalTrialParams{CandidateID: candidateID, Ordinal: 2})
	if err != nil {
		t.Fatal(err)
	}

	second, err := f.q.CreateEvalCandidate(ctx, store.CreateEvalCandidateParams{
		EvalID: f.evalID, Label: "b", Harness: "claude", Model: "sonnet", Effort: "medium", Trials: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	newTrial := func(ordinal int32) store.EvalTrial {
		t.Helper()
		trial, err := f.q.CreateEvalTrial(ctx, store.CreateEvalTrialParams{CandidateID: second.ID, Ordinal: ordinal})
		if err != nil {
			t.Fatal(err)
		}
		return trial
	}
	skipped, oversized, pruned := newTrial(1), newTrial(2), newTrial(3)
	exec(`UPDATE eval_trials SET failure_reason=$2 WHERE id=$1`, skipped.ID, spendThresholdReason)

	_, digest, err := artifact.validate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	artifact.PublicationScanProof = fmt.Sprintf("v1:%s:%d:%s", f.runID, artifact.ClaimGeneration, digest)
	receipt, err := f.svc.IngestArtifact(ctx, f.worker, f.runID, artifact)
	if err != nil || receipt.ID == uuid.Nil {
		t.Fatalf("ingest artifact = %+v, %v", receipt, err)
	}
	ingestSibling := func(trial store.EvalTrial, upload ArtifactUpload) uuid.UUID {
		t.Helper()
		trial, err := f.q.AdmitEvalTrial(ctx, store.AdmitEvalTrialParams{TrialID: trial.ID, OwnerUserID: owner})
		if err != nil {
			t.Fatal(err)
		}
		run := uuid.UUID(trial.RunID.Bytes)
		exec(`UPDATE runs SET status='running', worker_id=$2, claim_generation=1,
			claimed_at=now(), started_at=now(), first_started_at=now() WHERE id=$1`, run, f.worker.ID)
		if _, err := f.q.StampEvalTrialDeadline(ctx, pgconv.UUID(run)); err != nil {
			t.Fatal(err)
		}
		if upload.Outcome != ArtifactDiffTooLarge {
			upload.PublicationScanProof = fmt.Sprintf("v1:%s:%d:%s", run, upload.ClaimGeneration, digest)
		}
		receipt, err := f.svc.IngestArtifact(ctx, f.worker, run, upload)
		if err != nil || receipt.ID == uuid.Nil {
			t.Fatalf("ingest sibling artifact = %+v, %v", receipt, err)
		}
		return receipt.ID
	}
	oversizeReceipt := ingestSibling(oversized, ArtifactUpload{
		ClaimGeneration: 1, Outcome: ArtifactDiffTooLarge, PackSize: evalartifact.MaxPackBytes + 1,
	})
	prunedReceipt := ingestSibling(pruned, artifact)
	exec(`UPDATE eval_trials SET patch=NULL, neutral_pack=NULL, artifacts_purged_at=now() WHERE id=$1`, pruned.ID)
	var excludedReady bool
	if err := f.pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM eval_trials WHERE id=$1 AND artifact_receipt_id=$2
				AND failure_reason=$3 AND usage_finalized_at IS NOT NULL
		) AND EXISTS (
			SELECT 1 FROM eval_trials WHERE id=$4 AND artifact_receipt_id=$5
				AND publication_scanned_at IS NOT NULL AND artifacts_purged_at IS NOT NULL
		)`, oversized.ID, oversizeReceipt, ArtifactDiffTooLarge, pruned.ID, prunedReceipt).Scan(&excludedReady); err != nil || !excludedReady {
		t.Fatalf("oversized and pruned receipts were not persisted as expected: %v", err)
	}

	sibling, err = f.q.AdmitEvalTrial(ctx, store.AdmitEvalTrialParams{TrialID: sibling.ID, OwnerUserID: owner})
	if err != nil {
		t.Fatal(err)
	}
	// Model a terminal sibling whose usage settlement is still outstanding.
	// Seed the aggregate grading state without starting a grading service.
	exec(`UPDATE runs SET status='failed', finished_at=now() WHERE id=$1`, sibling.RunID)
	exec(`UPDATE eval_trials SET status='failed', finished_at=now() WHERE id=$1`, sibling.ID)
	exec(`UPDATE evals SET status='grading' WHERE id=$1`, f.evalID)

	due := func() bool {
		t.Helper()
		rows, err := f.q.ListDueEvalPublicationBatches(ctx, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.ID == f.evalID && row.OwnerUserID == owner {
				return true
			}
		}
		return false
	}
	if due() {
		t.Fatal("unsettled sibling entered the due queue")
	}

	runtime := publicationRuntime{Service: f.svc}
	reserve := func() []store.EvalPublication {
		t.Helper()
		if err := runtime.reserve(ctx, owner, f.evalID); err != nil {
			t.Fatal(err)
		}
		rows, err := f.q.ListEvalPublicationsForOwner(ctx, store.ListEvalPublicationsForOwnerParams{
			EvalID: f.evalID, OwnerUserID: owner,
		})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if rows := reserve(); len(rows) != 0 {
		t.Fatalf("reserved %d publications before sibling usage settlement", len(rows))
	}

	exec(`UPDATE eval_trials SET usage_finalized_at=finished_at, usage_snapshot='{}',
		cost_status='unreported' WHERE id=$1`, sibling.ID)
	// Undo the scheduler timestamp written by the deliberately direct early call.
	exec(`UPDATE eval_publication_settings SET reservation_retry_at=now() WHERE eval_id=$1`, f.evalID)
	if !due() {
		t.Fatal("settled grading eval is missing from the due queue")
	}
	rows := reserve()
	if len(rows) != 1 {
		t.Fatalf("reserved %d publications after sibling settlement while grading, want 1", len(rows))
	}
	got := rows[0]
	if got.TrialID != f.trialID || got.Stage != "reserved" || got.ArtifactReceiptID != receipt.ID ||
		got.ArtifactDigest != digest || got.NeutralSha != artifact.NeutralSHA {
		t.Fatalf("reservation does not match ingested artifact: trial=%s stage=%s receipt=%s digest=%s neutral=%s",
			got.TrialID, got.Stage, got.ArtifactReceiptID, got.ArtifactDigest, got.NeutralSha)
	}
}
