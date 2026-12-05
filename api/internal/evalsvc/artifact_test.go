package evalsvc

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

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

func TestEvalArtifactReplayAfterRetentionLiveDB(t *testing.T) {
	for _, mode := range []string{"expiry", "cap"} {
		t.Run(mode, func(t *testing.T) {
			req := testArtifact(t)
			f := newArtifactFixture(t, req.BaseSHA, 0)
			ctx := t.Context()
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := f.pool.Exec(ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			owner := f.worker.UserID
			first, err := f.svc.IngestArtifact(ctx, f.worker, f.runID, req)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "expiry" {
				exec("UPDATE evals SET finished_at=now()-interval '31 days' WHERE id=$1", f.evalID)
				if _, err := f.svc.Patch(ctx, owner, f.evalID, f.trialID); !errors.Is(err, ErrNotFound) {
					t.Fatalf("expired patch before pruning: %v", err)
				}

				// Hold the owner lock until PostgreSQL sees both operations waiting.
				raceCtx, stopRace := context.WithTimeout(ctx, 10*time.Second)
				defer stopRace()
				lock, err := f.pool.Begin(raceCtx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = lock.Rollback(ctx) }()
				if err := f.q.WithTx(lock).LockEvalOwner(ctx, owner); err != nil {
					t.Fatal(err)
				}
				replay := make(chan error, 1)
				go func() {
					got, err := f.svc.IngestArtifact(raceCtx, f.worker, f.runID, req)
					if err == nil && got != first {
						err = errors.New("concurrent replay changed the receipt")
					}
					replay <- err
				}()
				prune := make(chan error, 1)
				go func() { prune <- f.svc.expireArtifacts(raceCtx, owner, f.evalID) }()
				ticker := time.NewTicker(10 * time.Millisecond)
				defer ticker.Stop()
				var waitErr error
				for {
					var waiters int
					waitErr = f.pool.QueryRow(raceCtx, `SELECT count(*) FROM pg_locks
						WHERE locktype='advisory' AND classid=1970955638 AND objsubid=2 AND NOT granted
						AND objid::bigint=(hashtext($1::uuid::text)::bigint & 4294967295)`, owner).Scan(&waiters)
					if waitErr != nil || waiters == 2 {
						break
					}
					select {
					case <-ticker.C:
					case <-raceCtx.Done():
					}
				}
				unlockErr := lock.Commit(ctx)
				if err := errors.Join(waitErr, unlockErr, <-replay, <-prune); err != nil {
					t.Fatal(err)
				}
			} else {
				exec(`UPDATE eval_trials SET finished_at=now()-interval '1 day' WHERE id=$1`, f.trialID)
				exec(`WITH seeds AS (
					INSERT INTO evals (owner_user_id,repo_id,idempotency_key,issue_iid,issue_title,issue_body,
						issue_digest,base_sha,max_trials,admission_summary,status,finished_at)
					SELECT e.owner_user_id,e.repo_id,'cap-'||n,e.issue_iid,e.issue_title,e.issue_body,
						e.issue_digest,e.base_sha,1,'{}','completed',now()
					FROM evals e CROSS JOIN generate_series(1,50) n WHERE e.id=$1
					RETURNING id,base_sha
				), candidates AS (
					INSERT INTO eval_candidates (eval_id,label,harness,model,effort,trials)
					SELECT id,'a','claude','sonnet','medium',1 FROM seeds RETURNING id,eval_id
				)
				INSERT INTO eval_trials (eval_id,candidate_id,ordinal,base_sha,status,finished_at,patch,patch_sha256,patch_size,neutral_pack)
				SELECT s.id,c.id,1,s.base_sha,'completed',now(),repeat('x',2097152)::bytea,repeat('c',64),
					2097152,repeat('x',2097152)::bytea
				FROM seeds s JOIN candidates c ON c.eval_id=s.id`, f.evalID)
				tx, err := f.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(ctx) }()
				if err := f.q.WithTx(tx).LockEvalOwner(ctx, owner); err != nil {
					t.Fatal(err)
				}
				if err := trimRetainedArtifacts(ctx, tx, owner); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			}
			got, err := f.svc.IngestArtifact(ctx, f.worker, f.runID, req)
			if err != nil || got != first {
				t.Fatalf("replay after %s = %v, %v, want %v", mode, got, err, first)
			}
			var retainedMetadata bool
			if err := f.pool.QueryRow(ctx, `SELECT patch IS NULL AND neutral_pack IS NULL AND artifacts_purged_at IS NOT NULL
				AND artifact_receipt_id=$2 AND patch_size=$3 AND patch_sha256 IS NOT NULL AND artifact_digest IS NOT NULL
				FROM eval_trials WHERE id=$1`, f.trialID, first.ID, int64(len(req.Patch))).Scan(&retainedMetadata); err != nil || !retainedMetadata {
				t.Fatalf("purge did not preserve receipt metadata: %t, %v", retainedMetadata, err)
			}
			if _, err := f.svc.Patch(ctx, owner, f.evalID, f.trialID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("patch became downloadable after replay: %v", err)
			}
			if mode == "expiry" {
				tx, err := f.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(ctx) }()
				if err := f.q.WithTx(tx).LockEvalOwner(ctx, owner); err != nil {
					t.Fatal(err)
				}
				// A revisit would time out on this owner lock. Retrying
				// would hide that regression.
				if err := f.svc.Maintain(ctx); err != nil {
					t.Fatalf("maintenance revisited a purged eval under owner lock: %v", err)
				}
			}
		})
	}
}

func TestEvalPublicTrialFailureReasonLiveDB(t *testing.T) {
	req := testArtifact(t)
	f := newArtifactFixture(t, req.BaseSHA, 0)
	ctx := t.Context()
	if _, err := f.pool.Exec(ctx, "UPDATE eval_trials SET failure_reason=$2 WHERE id=$1",
		f.trialID, "provider refusal: internal diagnostic"); err != nil {
		t.Fatal(err)
	}
	view, err := f.svc.Get(ctx, f.worker.UserID, f.evalID)
	if err != nil || len(view.Trials) != 1 || view.Trials[0].FailureReason == nil ||
		*view.Trials[0].FailureReason != "eval_trial_failed" {
		t.Fatalf("unsafe trial reason in owner view: %+v, %v", view.Trials, err)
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

func TestEvalArtifactPublicationProofDigest(t *testing.T) {
	req := testArtifact(t)
	_, digest, err := req.validate(t.Context())
	if err != nil || digest != "87c50a8e3d613173f107a8f4300d8920ce5e2d925682810c572d2dc486028a20" {
		t.Fatalf("cross-language artifact digest = %q, %v", digest, err)
	}
}

func TestEvalArtifactPublicationProofLiveDB(t *testing.T) {
	artifact := testArtifact(t)
	_, digest, err := artifact.validate(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	copiedFrom := uuid.New()
	proof := func(runID uuid.UUID, generation int, digest string) string {
		return fmt.Sprintf("v1:%s:%d:%s", runID, generation, digest)
	}
	for _, name := range []string{"valid", "absent", "malformed", "other run", "other generation", "other digest"} {
		t.Run(name, func(t *testing.T) {
			f := newArtifactFixture(t, artifact.BaseSHA, 0)
			req := artifact
			switch name {
			case "valid":
				req.PublicationScanProof = proof(f.runID, 1, digest)
			case "malformed":
				req.PublicationScanProof = "v2:unsupported"
			case "other run":
				req.PublicationScanProof = proof(copiedFrom, 1, digest)
			case "other generation":
				req.PublicationScanProof = proof(f.runID, 2, digest)
			case "other digest":
				req.PublicationScanProof = proof(f.runID, 1, strings.Repeat("0", 64))
			}
			first, err := f.svc.IngestArtifact(t.Context(), f.worker, f.runID, req)
			if err != nil || first.ID == uuid.Nil {
				t.Fatalf("first upload = %v, %v", first, err)
			}
			read := func() (string, time.Time) {
				t.Helper()
				var gotDigest string
				var scannedAt time.Time
				var savedPatch, savedPack []byte
				err := f.pool.QueryRow(t.Context(), `SELECT COALESCE(publication_scan_digest,''),
					COALESCE(publication_scanned_at,'epoch'), patch, neutral_pack
					FROM eval_trials WHERE id=$1`, f.trialID).Scan(&gotDigest, &scannedAt, &savedPatch, &savedPack)
				if err != nil || !bytes.Equal(savedPatch, req.Patch) || !bytes.Equal(savedPack, req.Pack) {
					t.Fatalf("frozen local bytes differ or could not be read: %v", err)
				}
				return gotDigest, scannedAt
			}
			firstDigest, firstScannedAt := read()
			want := ""
			req.PublicationScanProof = proof(f.runID, 1, digest)
			if name == "valid" {
				want = digest
				req.PublicationScanProof = ""
			}
			if firstDigest != want || firstScannedAt.Equal(time.Unix(0, 0)) != (want == "") {
				t.Fatalf("initial scan state = %q, %v, want digest %q", firstDigest, firstScannedAt, want)
			}
			replay, err := f.svc.IngestArtifact(t.Context(), f.worker, f.runID, req)
			if err != nil || first != replay {
				t.Fatalf("replay = %v, %v, want %v", replay, err, first)
			}
			if afterDigest, afterScannedAt := read(); afterDigest != firstDigest || !afterScannedAt.Equal(firstScannedAt) {
				t.Fatalf("replay rewrote scan state: %q, %v", afterDigest, afterScannedAt)
			}
		})
	}
}
