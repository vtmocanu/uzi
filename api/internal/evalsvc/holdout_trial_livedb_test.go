package evalsvc

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/settings/settingstest"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

func TestTrialHoldoutAdmissionAndProgressionLiveDB(t *testing.T) {
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL is unset")
	}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(store.Migrate(ctx, dsn))
	pool, err := store.OpenPool(ctx, dsn)
	must(err)
	t.Cleanup(pool.Close)
	q := store.New(pool)
	exec := func(query string, params ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, query, params...)
		must(err)
	}

	owner, conn, repo := uuid.New(), uuid.New(), uuid.New()
	baseSHA := strings.Repeat("a", 40)
	image := fmt.Sprintf("sha256:%x", sha256.Sum256(owner[:]))
	key := sha256.Sum256(repo[:])
	box, err := secretbox.New(key[:])
	must(err)
	settingstest.Set(t, pool, HoldoutsEnabledKey, "true")
	exec(`INSERT INTO users (id,email,password_hash) VALUES ($1,$2,'x')`, owner, owner.String()+"@trial-holdout.test")
	exec(`INSERT INTO forge_connections (id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext)
		VALUES ($1,$2,'gitlab','https://forge.test','bot',1,$3)`, conn, owner, []byte{1})
	exec(`INSERT INTO repos (id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch,enabled)
		VALUES ($1,$2,42,'g/holdout','https://forge.test/g/holdout','main',true)`, repo, conn)
	exec(`INSERT INTO user_secrets (user_id,kind,label,ciphertext,sealed_with,is_default)
		VALUES ($1,'anthropic_token','eval credential',$2,'master',true)`, owner, []byte{1})
	must(SetHoldoutImage(ctx, pool, owner, image, true))
	t.Cleanup(func() {
		execHoldoutPlacement(t, context.Background(), pool, `DELETE FROM eval_holdout_provisions WHERE attempt_id IN
			(SELECT a.id FROM eval_holdout_attempts a JOIN evals e ON e.id=a.eval_id WHERE e.owner_user_id=$1)`, owner)
		execHoldoutPlacement(t, context.Background(), pool, `DELETE FROM eval_holdout_attempts WHERE eval_id IN
			(SELECT id FROM evals WHERE owner_user_id=$1)`, owner)
		execHoldoutPlacement(t, context.Background(), pool, `DELETE FROM users WHERE id=$1`, owner)
		execHoldoutPlacement(t, context.Background(), pool, `DELETE FROM eval_holdout_images WHERE digest=$1`, image)
	})
	src := &sourceFixture{base: baseSHA, issue: forge.Issue{IID: 9, State: "opened"}}
	svc := New(pool, src, workersvc.New(q, nil, workersvc.Params{}))
	draft, err := svc.Create(ctx, owner, CreateRequest{
		RepoID: repo, IssueIID: 9, IdempotencyKey: uuid.NewString(), Publish: "local",
		LeadReviewer: &ReviewerRequest{Harness: "claude", Model: "opus"},
		Candidates: []Candidate{
			{Label: "a", Harness: "claude", Model: "sonnet", Trials: 1},
			{Label: "b", Harness: "claude", Model: "sonnet", Trials: 1},
		},
	})
	must(err)
	manifest := fmt.Sprintf(`{"version":1,"files":[{"path":"tests/private.txt","content":"fixture"}],"build_argv":["build"],"test_argv":["test","{UZI_JUNIT_PATH}"],"image_digest":%q,"assertion":"suite.case"}`, image)
	attach := func() HoldoutMetadata {
		t.Helper()
		out, err := svc.PutHoldout(ctx, owner, draft.ID, strings.NewReader(manifest), box)
		must(err)
		return out
	}
	verify := func(verdict string) uuid.UUID {
		t.Helper()
		out, err := svc.RequestHoldoutVerification(ctx, owner, draft.ID)
		must(err)
		if out.AttemptID == nil {
			t.Fatal("no verification attempt")
		}
		exec(`UPDATE eval_holdout_attempts SET state='finished' WHERE id=$1`, *out.AttemptID)
		exec(`INSERT INTO eval_holdout_results (attempt_id,verdict,elapsed_ms) VALUES ($1,$2,5)`, *out.AttemptID, verdict)
		return *out.AttemptID
	}
	meta := attach()
	confirm := func(revision int32, want error) View {
		t.Helper()
		out, err := svc.Confirm(ctx, owner, draft.ID, revision, true, false, true)
		if !errors.Is(err, want) {
			t.Fatalf("confirm revision %d returned %v, want %v", revision, err, want)
		}
		return out
	}
	confirm(meta.Revision, ErrHoldoutConfirm)
	verify("red")
	verify("green")
	confirm(meta.Revision, ErrHoldoutConfirm)
	oldRevision := meta.Revision
	meta = attach()
	confirm(oldRevision, ErrRevisionConflict)
	confirm(meta.Revision, ErrHoldoutConfirm)
	receipt := verify("red")
	_, err = q.ConfirmEval(ctx, store.ConfirmEvalParams{ID: draft.ID, OwnerUserID: owner, Revision: meta.Revision})
	if err == nil {
		t.Fatal("confirmation without a receipt pin succeeded")
	}
	src.issue.State = "closed"
	confirm(meta.Revision, ErrIssueNotOpen)
	src.issue.State = "opened"
	running := confirm(meta.Revision, nil)
	row, err := q.GetEvalForOwner(ctx, store.GetEvalForOwnerParams{ID: draft.ID, OwnerUserID: owner})
	must(err)
	if row.Status != "running" || row.HoldoutVersion.Int32 != meta.Version ||
		uuid.UUID(row.HoldoutVerificationAttemptID.Bytes) != receipt || len(running.Trials) != 2 {
		t.Fatalf("unexpected admission pin or trials: status=%q version=%v receipt=%v trials=%d",
			row.Status, row.HoldoutVersion, row.HoldoutVerificationAttemptID, len(running.Trials))
	}

	trialID := running.Trials[0].ID
	patch := []byte("frozen test patch")
	patchSHA := fmt.Sprintf("%x", sha256.Sum256(patch))
	artifactID := uuid.New()
	artifactDigest, treeSHA := strings.Repeat("b", 64), strings.Repeat("c", 40)
	exec(`UPDATE runs SET status='completed',finished_at=clock_timestamp()
		WHERE id=(SELECT run_id FROM eval_trials WHERE id=$1)`, trialID)
	exec(`UPDATE eval_trials SET status='completed',finished_at=clock_timestamp(),
		usage_finalized_at=clock_timestamp(),usage_snapshot='{}',cost_status='unreported',
		artifact_receipt_id=$2,artifact_worker_id=$3,artifact_claim_generation=1,artifact_digest=$4,
		tree_sha=$5,patch_sha256=$6,patch=$7,patch_size=$8 WHERE id=$1`,
		trialID, artifactID, uuid.New(), artifactDigest, treeSHA, patchSHA, patch, len(patch))
	must(svc.Advance(ctx, owner, draft.ID))
	var attempt, gotArtifact uuid.UUID
	var gotDigest, gotTree, gotPatch string
	must(pool.QueryRow(ctx, `SELECT id,artifact_receipt_id,artifact_digest,tree_sha,patch_sha
		FROM eval_holdout_attempts WHERE eval_id=$1 AND trial_id=$2 AND state='pending'`, draft.ID, trialID).
		Scan(&attempt, &gotArtifact, &gotDigest, &gotTree, &gotPatch))
	if gotArtifact != artifactID || gotDigest != artifactDigest || gotTree != treeSHA || gotPatch != patchSHA {
		t.Fatal("attempt omitted frozen artifact coordinates")
	}
	v1, err := svc.ListHoldoutControllerWork(ctx, HoldoutPlacementProfile, uuid.Nil)
	must(err)
	for _, item := range v1 {
		if item.AttemptID == attempt {
			t.Fatal("V1 discovered the trial attempt")
		}
	}
	_, err = svc.ReserveHoldoutPlacement(ctx, attempt, HoldoutPlacementProfile)
	if !errors.Is(err, ErrHoldoutUnavailable) {
		t.Fatalf("V1 reserve returned %v", err)
	}
	provision, err := svc.ReserveHoldoutProvision(ctx, attempt, HoldoutTrialProfile, "holdout-test")
	must(err)
	if !provision.Trial || provision.RunID == nil {
		t.Fatalf("V2 provision omitted trial mode: %+v", provision)
	}
	_, err = svc.LoadHoldoutProvision(ctx, attempt)
	if !errors.Is(err, ErrHoldoutUnavailable) {
		t.Fatalf("V1 provision load returned %v", err)
	}

	exec(`UPDATE eval_holdout_attempts SET deadline_at=clock_timestamp()-interval '1 second' WHERE id=$1`, attempt)
	must(svc.Advance(ctx, owner, draft.ID))
	outcomes, err := svc.Cancel(ctx, owner, draft.ID)
	must(err)
	if outcomes.Status != "cancelled" {
		t.Fatalf("status = %q after cancellation", outcomes.Status)
	}
	var verdict, reason string
	must(pool.QueryRow(ctx, `SELECT verdict,reason FROM eval_trial_holdout_outcomes
		WHERE eval_id=$1 AND trial_id=$2 AND attempt_id=$3`, draft.ID, trialID, attempt).Scan(&verdict, &reason))
	if verdict != "ungradable" || reason != "setup_failed" {
		t.Fatalf("expired attempt settled as %q/%q", verdict, reason)
	}
}
