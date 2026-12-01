package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func publicationFixture(t *testing.T, webURL string) *rollAffinityFixture {
	t.Helper()
	fx := newRollAffinityFixture(t)
	mustExec(fx.ctx, t, fx.pool, `UPDATE forge_connections SET forge_type = 'github', last_verified_at = now()
        WHERE user_id = $1`, fx.userID)
	mustExec(fx.ctx, t, fx.pool, `UPDATE repos SET web_url = $2, forge_project_id = 4811565 WHERE id = $1`, fx.repoID, webURL)
	return fx
}

func draftPublicationEval(t *testing.T, fx *rollAffinityFixture, count int32, policyRevision int64) (store.Eval, []uuid.UUID) {
	t.Helper()
	eval, err := fx.q.CreateEval(fx.ctx, store.CreateEvalParams{
		OwnerUserID: fx.userID, RepoID: fx.repoID, IdempotencyKey: uuid.NewString(),
		IssueIid: 42, IssueDigest: strings.Repeat("b", 64), BaseSha: strings.Repeat("a", 40),
		MaxTrials: count, TrialWallSeconds: 7200, AdmissionSummary: []byte("{}"),
		TrialSettings: []byte(`{"version":1}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	settings, err := fx.q.FreezeEvalPublicationSettings(fx.ctx, store.FreezeEvalPublicationSettingsParams{
		EvalID: eval.ID, OwnerUserID: fx.userID, EvalRevision: eval.Revision, PolicyRevision: policyRevision,
		TargetRef: "refs/heads/main", ExpectedChecks: []byte("[]"),
	})
	if err != nil || settings.ForgeOrigin != "https://api.github.com" || settings.ForgeProjectID <= 0 {
		t.Fatalf("freeze target = %q/%d, err=%v", settings.ForgeOrigin, settings.ForgeProjectID, err)
	}

	var ids []uuid.UUID
	for i := int32(0); i < count; i += 3 {
		candidate, err := fx.q.CreateEvalCandidate(fx.ctx, store.CreateEvalCandidateParams{
			EvalID: eval.ID, Label: []string{"a", "b"}[i/3], Harness: "claude",
			Model: "fixture-model", Effort: "medium", Trials: 3,
		})
		if err != nil {
			t.Fatal(err)
		}
		for ordinal := int32(1); ordinal <= 3 && i+ordinal <= count; ordinal++ {
			trial, err := fx.q.CreateEvalTrial(fx.ctx, store.CreateEvalTrialParams{
				CandidateID: candidate.ID, Ordinal: ordinal,
			})
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, trial.ID)
		}
	}
	return eval, ids
}

func settlePublicationTrial(t *testing.T, fx *rollAffinityFixture, trialID uuid.UUID) {
	t.Helper()
	// Seed the output of settlement and artifact ingest. Pack verification is
	// the caller's responsibility before invoking the reservation query.
	mustExec(fx.ctx, t, fx.pool, `UPDATE eval_trials SET status='completed', finished_at=now(),
        usage_finalized_at=now(), usage_snapshot='{}', cost_status='unreported',
        artifact_receipt_id=gen_random_uuid(), artifact_worker_id=gen_random_uuid(),
        artifact_claim_generation=1, artifact_digest=repeat('d',64), head_sha=repeat('e',40),
        publication_scan_digest=repeat('d',64), publication_scanned_at=now(),
        tree_sha=repeat('f',40), patch=decode('', 'hex'), patch_sha256=repeat('0',64),
        patch_size=0, neutral_pack=decode('00','hex') WHERE id=$1`, trialID)
}

func publicationManifest(t *testing.T, trialIDs []uuid.UUID) []byte {
	t.Helper()
	entries := make([]map[string]string, 0, len(trialIDs))
	for _, id := range trialIDs {
		entries = append(entries, map[string]string{
			"trial_id": id.String(), "artifact_digest": strings.Repeat("d", 64), "neutral_sha": strings.Repeat("c", 40),
		})
	}
	manifest, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	return manifest
}

func confirmPublicationEval(t *testing.T, fx *rollAffinityFixture, eval store.Eval) {
	t.Helper()
	if _, err := fx.q.ConfirmEval(fx.ctx, store.ConfirmEvalParams{
		ID: eval.ID, OwnerUserID: fx.userID, Revision: eval.Revision,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestEvalPublicationDisablePreservesUnconfirmedConsentLiveDB(t *testing.T) {
	fx := publicationFixture(t, "https://github.com/example/project")
	eval, _ := draftPublicationEval(t, fx, 2, 0)
	mustExec(fx.ctx, t, fx.pool, `UPDATE repos SET enabled=false WHERE id=$1`, fx.repoID)
	mustExec(fx.ctx, t, fx.pool, `UPDATE repos SET enabled=true WHERE id=$1`, fx.repoID)
	confirmPublicationEval(t, fx, eval)
	params := store.GetEvalPublicationSettingsParams{EvalID: eval.ID, OwnerUserID: fx.userID}
	settings, err := fx.q.GetEvalPublicationSettings(fx.ctx, params)
	if err != nil || settings.CancelledAt.Valid {
		t.Fatalf("unconfirmed settings were revoked by disable: %+v, %v", settings, err)
	}
	mustExec(fx.ctx, t, fx.pool, `UPDATE repos SET enabled=false WHERE id=$1`, fx.repoID)
	settings, err = fx.q.GetEvalPublicationSettings(fx.ctx, params)
	if err != nil || !settings.CancelledAt.Valid {
		t.Fatalf("confirmed settings retained authority after disable: %+v, %v", settings, err)
	}
}

func TestEvalPublicationReadinessAndCustodyLiveDB(t *testing.T) {
	_, dsn := standIsolatedDB(t, "publication_custody_")
	t.Setenv("UZI_TEST_DATABASE_URL", dsn)
	fx := publicationFixture(t, "https://github.com/example/project")
	policy, err := fx.q.GetEvalPublicationPolicy(fx.ctx, store.GetEvalPublicationPolicyParams{
		RepoID: fx.repoID, OwnerUserID: fx.userID,
	})
	if err != nil || policy.Revision != 0 || !policy.DraftPrEnabled {
		t.Fatalf("default policy: %+v, %v", policy, err)
	}
	change := store.SetEvalPublicationPolicyParams{
		RepoID: fx.repoID, OwnerUserID: fx.userID, DraftPrEnabled: false,
	}
	saved, err := fx.q.SetEvalPublicationPolicy(fx.ctx, change)
	if err != nil || saved.Revision != 1 || saved.DraftPrEnabled {
		t.Fatalf("saved policy: %+v, %v", saved, err)
	}
	if _, err := fx.q.SetEvalPublicationPolicy(fx.ctx, change); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("stale policy CAS: %v", err)
	}
	change.OwnerUserID = uuid.New()
	change.ExpectedRevision = saved.Revision
	if _, err := fx.q.SetEvalPublicationPolicy(fx.ctx, change); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("foreign policy CAS: %v", err)
	}

	eval, ids := draftPublicationEval(t, fx, 3, saved.Revision)
	ready := func(want int) {
		t.Helper()
		trials, err := fx.q.ListReadyEvalPublicationTrials(fx.ctx, store.ListReadyEvalPublicationTrialsParams{
			EvalID: eval.ID, OwnerUserID: fx.userID,
		})
		if err != nil || len(trials) != want || (want == 1 && trials[0].ID != ids[0]) {
			t.Fatalf("ready trials = %d, err=%v, want %d", len(trials), err, want)
		}
	}
	settlePublicationTrial(t, fx, ids[0])
	settlePublicationTrial(t, fx, ids[1])
	mustExec(fx.ctx, t, fx.pool, `UPDATE eval_trials SET patch=NULL, neutral_pack=NULL, artifacts_purged_at=now()
        WHERE id=$1`, ids[1])
	mustExec(fx.ctx, t, fx.pool, `UPDATE eval_trials SET failure_reason='spend_threshold' WHERE id=$1`, ids[2])
	ready(0)
	confirmPublicationEval(t, fx, eval)
	mustExec(fx.ctx, t, fx.pool, `UPDATE evals SET status='grading' WHERE id=$1`, eval.ID)
	mustExec(fx.ctx, t, fx.pool, `UPDATE eval_trials SET failure_reason=NULL WHERE id=$1`, ids[2])
	ready(0)
	runID := uuid.New()
	mustExec(fx.ctx, t, fx.pool, `INSERT INTO runs (id,user_id,repo_id,kind,issue_title,issue_description,report_only)
        VALUES ($1,$2,$3,'eval_trial','','',true)`, runID, fx.userID, fx.repoID)
	mustExec(fx.ctx, t, fx.pool, `UPDATE eval_trials SET run_id=$2, status='failed', finished_at=now() WHERE id=$1`, ids[2], runID)
	ready(0)
	mustExec(fx.ctx, t, fx.pool, `UPDATE eval_trials SET usage_finalized_at=now(), usage_snapshot='{}',
        cost_status='unreported' WHERE id=$1`, ids[2])
	ready(1)
	mustExec(fx.ctx, t, fx.pool, `UPDATE eval_trials SET publication_scan_digest=NULL, publication_scanned_at=NULL WHERE id=$1`, ids[0])
	ready(0)
	unscanned, err := fx.q.HasUnscannedEvalPublicationTrials(fx.ctx, eval.ID)
	if err != nil || !unscanned {
		t.Fatalf("missing scan reason: %v, %v", unscanned, err)
	}
	tx, q := beginPublicationReservation(t, fx)
	lockPublicationRepository(t, fx, q, eval.ID)
	if rows := reservePublicationBatch(t, fx, q, eval.ID, ids[:1]); len(rows) != 0 {
		t.Fatalf("unstamped artifact reserved %d rows", len(rows))
	}
	if err := tx.Commit(fx.ctx); err != nil {
		t.Fatal(err)
	}

	scan := store.StampEvalTrialPublicationScanParams{
		TrialID: ids[0], ArtifactDigest: pgtype.Text{String: strings.Repeat("0", 64), Valid: true},
	}
	if n, err := fx.q.StampEvalTrialPublicationScan(fx.ctx, scan); err != nil || n != 0 {
		t.Fatalf("wrong digest scan: %d, %v", n, err)
	}
	scan.ArtifactDigest.String = strings.Repeat("d", 64)
	if n, err := fx.q.StampEvalTrialPublicationScan(fx.ctx, scan); err != nil || n != 1 {
		t.Fatalf("clean scan: %d, %v", n, err)
	}

	ready(1)
	unscanned, err = fx.q.HasUnscannedEvalPublicationTrials(fx.ctx, eval.ID)
	if err != nil || unscanned {
		t.Fatalf("scan reason after stamping: %v, %v", unscanned, err)
	}
	tx, q = beginPublicationReservation(t, fx)
	lockPublicationRepository(t, fx, q, eval.ID)
	if n := reservePublicationBatch(t, fx, q, eval.ID, ids[:2]); len(n) != 0 {
		t.Fatalf("manifest with a purged trial reserved %d rows", len(n))
	}
	rows := reservePublicationBatch(t, fx, q, eval.ID, ids[:1])
	if len(rows) != 1 || rows[0].Stage != "reserved" || rows[0].Generation != 1 ||
		rows[0].NeutralSha != strings.Repeat("c", 40) || rows[0].OriginalHeadSha != strings.Repeat("e", 40) ||
		!strings.HasPrefix(rows[0].SourceRef, "refs/heads/uzi/eval/"+eval.ID.String()+"/") {
		t.Fatalf("unexpected reservation: %+v", rows)
	}
	if err := tx.Commit(fx.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.pool.Exec(fx.ctx, `UPDATE eval_publications SET forge_project_id=1 WHERE id=$1`, rows[0].ID); !isCheckViolation(err) {
		t.Fatalf("custody key changed: %v", err)
	}

	mustExec(fx.ctx, t, fx.pool, `UPDATE evals SET status='cancelled', finished_at=now() WHERE id=$1`, eval.ID)
	ready(0)
	// Owner deletion exercises the cascade rather than the explicit eval endpoint.
	mustExec(fx.ctx, t, fx.pool, `DELETE FROM users WHERE id=$1`, fx.userID)
	custody, err := fx.q.ListEvalPublicationsForOwner(fx.ctx, store.ListEvalPublicationsForOwnerParams{
		EvalID: eval.ID, OwnerUserID: fx.userID,
	})
	if err != nil || len(custody) != 1 {
		t.Fatalf("detached custody: %d, %v", len(custody), err)
	}
	row := custody[0]
	if row.Reason.String != "authority_revoked_before_ref" {
		t.Fatalf("cascade lost no-send cleanup reason: %q", row.Reason.String)
	}
	if row.Stage != "cleanup_pending" || row.Generation != 2 || !row.AuthorityRevokedAt.Valid ||
		row.Slot != rows[0].Slot || row.SourceRef != rows[0].SourceRef {
		t.Fatalf("custody after cascade: %+v", row)
	}
	due, err := fx.q.ListDueEvalPublications(fx.ctx, store.ListDueEvalPublicationsParams{
		DueAt: row.NextAttemptAt, BatchLimit: 10000,
	})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range due {
		found = found || item.ID == row.ID
	}
	if !found {
		t.Fatal("revoked reservation missing from due cleanup")
	}
	if err := store.MigrateDownTo(fx.ctx, dsn, 581); err == nil || !strings.Contains(err.Error(), "00582: eval publication custody remains") {
		t.Fatalf("Down with occupied custody: %v", err)
	}
	assertHistoricalCustody := func(stage string, occupied bool) {
		t.Helper()
		var gotStage string
		var gotOccupied, hasBase bool
		err := fx.pool.QueryRow(fx.ctx, `SELECT stage, slot IS NOT NULL, published_base_sha IS NOT NULL
			FROM eval_publications WHERE id=$1`, row.ID).Scan(&gotStage, &gotOccupied, &hasBase)
		if err != nil || gotStage != stage || gotOccupied != occupied || hasBase {
			t.Fatalf("historical custody stage=%q occupied=%v hasBase=%v err=%v", gotStage, gotOccupied, hasBase, err)
		}
	}
	// Goose committed the newer Down steps before the custody guard refused 00582.
	assertHistoricalCustody("cleanup_pending", true)
	if err := store.Migrate(fx.ctx, dsn); err != nil {
		t.Fatalf("restore current schema before generated queries: %v", err)
	}
	params := store.AdvanceEvalPublicationIntentParams{
		ID: row.ID, Generation: row.Generation, NextStage: "cleanup_pending", NextAttemptAt: row.NextAttemptAt,
		Reason: row.Reason, BaseDrift: true, PublishedBaseSha: pgtype.Text{String: strings.Repeat("b", 40), Valid: true},
	}
	drifted, err := fx.q.AdvanceEvalPublicationIntent(fx.ctx, params)
	if err != nil || drifted.PublishedBaseSha.Valid || !drifted.CiBaseDrift || drifted.Reason != row.Reason || !drifted.Slot.Valid {
		t.Fatalf("drift during cleanup: %+v, %v", drifted, err)
	}
	params.Generation, params.NextStage, params.BaseDrift = drifted.Generation, "released", false
	released, err := fx.q.AdvanceEvalPublicationIntent(fx.ctx, params)
	if err != nil || released.PublishedBaseSha.Valid || !released.CiBaseDrift || released.Reason != row.Reason || released.Slot.Valid {
		t.Fatalf("release after cleanup drift: %+v, %v", released, err)
	}
	if err := store.MigrateDownTo(fx.ctx, dsn, 581); err == nil || !strings.Contains(err.Error(), "00583: eval publication CI evidence remains") {
		t.Fatalf("Down with released custody and retained drift: %v", err)
	}
	assertHistoricalCustody("released", false)
	var retainedDrift bool
	if err := fx.pool.QueryRow(fx.ctx, `SELECT ci_base_drift FROM eval_publications WHERE id=$1`, row.ID).
		Scan(&retainedDrift); err != nil || !retainedDrift {
		t.Fatalf("Down did not retain the drift latch: %v, %v", retainedDrift, err)
	}
}

func beginPublicationReservation(t *testing.T, fx *rollAffinityFixture) (pgx.Tx, *store.Queries) {
	t.Helper()
	tx, err := fx.pool.BeginTx(fx.ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(fx.ctx) })
	return tx, fx.q.WithTx(tx)
}

func lockPublicationRepository(t *testing.T, fx *rollAffinityFixture, q *store.Queries, evalID uuid.UUID) {
	t.Helper()
	if _, err := q.LockEvalForOwner(fx.ctx, store.LockEvalForOwnerParams{ID: evalID, OwnerUserID: fx.userID}); err != nil {
		t.Fatal(err)
	}
	if err := q.LockEvalPublicationRepository(fx.ctx, store.LockEvalPublicationRepositoryParams{
		EvalID: evalID, OwnerUserID: fx.userID,
	}); err != nil {
		t.Fatal(err)
	}
}

func reservePublicationBatch(t *testing.T, fx *rollAffinityFixture, q *store.Queries, evalID uuid.UUID, ids []uuid.UUID) []store.EvalPublication {
	t.Helper()
	rows, err := q.ReserveEvalPublicationBatch(fx.ctx, store.ReserveEvalPublicationBatchParams{
		EvalID: evalID, OwnerUserID: fx.userID, VerifiedArtifacts: publicationManifest(t, ids),
	})
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestEvalPublicationReservationContentionLiveDB(t *testing.T) {
	a := publicationFixture(t, "https://github.com/example/project")
	b := publicationFixture(t, "https://GITHUB.COM:443/renamed/project")
	// Keep this catalog key independent of other LiveDB tests or previous runs.
	projectID := time.Now().UnixNano()
	for _, fx := range []*rollAffinityFixture{a, b} {
		mustExec(fx.ctx, t, fx.pool, `UPDATE repos SET forge_project_id=$2 WHERE id=$1`, fx.repoID, projectID)
	}
	first, firstIDs := draftPublicationEval(t, a, 4, 0)
	second, secondIDs := draftPublicationEval(t, b, 3, 0)
	for _, id := range firstIDs {
		settlePublicationTrial(t, a, id)
	}
	for _, id := range secondIDs {
		settlePublicationTrial(t, b, id)
	}
	confirmPublicationEval(t, a, first)
	confirmPublicationEval(t, b, second)

	txA, qA := beginPublicationReservation(t, a)
	txB, qB := beginPublicationReservation(t, b)
	lockPublicationRepository(t, a, qA, first.ID)
	var pidA, pidB int32
	if err := txA.QueryRow(a.ctx, "SELECT pg_backend_pid()").Scan(&pidA); err != nil {
		t.Fatal(err)
	}
	if err := txB.QueryRow(b.ctx, "SELECT pg_backend_pid()").Scan(&pidB); err != nil {
		t.Fatal(err)
	}
	if _, err := qB.LockEvalForOwner(b.ctx, store.LockEvalForOwnerParams{ID: second.ID, OwnerUserID: b.userID}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(b.ctx, 10*time.Second)
	lockResult := make(chan error, 1)
	go func() {
		lockResult <- qB.LockEvalPublicationRepository(ctx, store.LockEvalPublicationRepositoryParams{
			EvalID: second.ID, OwnerUserID: b.userID,
		})
	}()
	finished := false
	defer func() {
		cancel()
		if !finished {
			if err := <-lockResult; err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("second repository lock cleanup: %v", err)
			}
		}
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		if err := a.pool.QueryRow(ctx, "SELECT $1::int = ANY(pg_blocking_pids($2::int))", pidA, pidB).Scan(&blocked); err != nil {
			t.Fatalf("observe repository lock contention: %v", err)
		}
		if blocked {
			break
		}
		select {
		case err := <-lockResult:
			finished = true
			t.Fatalf("second repository lock returned without waiting: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
	if rows := reservePublicationBatch(t, a, qA, first.ID, firstIDs); len(rows) != 4 {
		t.Fatalf("first batch reserved %d, want 4", len(rows))
	}
	if err := txA.Commit(a.ctx); err != nil {
		t.Fatal(err)
	}
	err := <-lockResult
	finished = true
	if err != nil {
		t.Fatal(err)
	}
	if rows := reservePublicationBatch(t, b, qB, second.ID, secondIDs); len(rows) != 0 {
		t.Fatalf("second batch partially reserved %d rows with only two free slots", len(rows))
	}
	occupied, err := qB.CountOccupiedEvalPublicationSlots(b.ctx, store.CountOccupiedEvalPublicationSlotsParams{
		ForgeOrigin: "https://api.github.com", ForgeProjectID: projectID,
	})
	if err != nil || occupied != 4 {
		t.Fatalf("occupied slots = %d, err=%v, want 4", occupied, err)
	}
	if err := txB.Commit(b.ctx); err != nil {
		t.Fatal(err)
	}
}

func TestEvalPublicationPolicyChecksDownPreservesConfiguredChecksLiveDB(t *testing.T) {
	_, dsn := standIsolatedDB(t, "publication_policy_down_")
	t.Setenv("UZI_TEST_DATABASE_URL", dsn)
	fx := publicationFixture(t, "https://github.com/example/project")
	const checks = `[{"app_id":7,"name":"unit"}]`
	args := store.SetEvalPublicationPolicyParams{
		RepoID: fx.repoID, OwnerUserID: fx.userID, DraftPrEnabled: true, ExpectedChecks: []byte(checks),
	}
	if _, err := fx.q.SetEvalPublicationPolicy(fx.ctx, args); err != nil {
		t.Fatal(err)
	}
	err := store.MigrateDownTo(fx.ctx, dsn, 581)
	if err == nil || !strings.Contains(err.Error(), "00584: eval publication policy expected checks remain") {
		t.Fatalf("Down with configured checks = %v", err)
	}
	got, err := fx.q.GetEvalPublicationPolicy(fx.ctx, store.GetEvalPublicationPolicyParams{RepoID: fx.repoID, OwnerUserID: fx.userID})
	if err != nil || len(got.ExpectedChecks) == 0 || !strings.Contains(string(got.ExpectedChecks), "unit") || got.Revision != 1 {
		t.Fatalf("refused Down changed the policy: %+v, %v", got, err)
	}
	args.ExpectedRevision, args.ExpectedChecks = 1, []byte(`[]`)
	if _, err := fx.q.SetEvalPublicationPolicy(fx.ctx, args); err != nil {
		t.Fatal(err)
	}
	if err := store.MigrateDownTo(fx.ctx, dsn, 581); err != nil {
		t.Fatalf("Down with empty checks: %v", err)
	}
}
