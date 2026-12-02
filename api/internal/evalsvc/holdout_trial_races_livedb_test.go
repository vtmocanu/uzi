package evalsvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/settings/settingstest"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

type trialHoldoutRaceFixture struct {
	admissionFixture
	svc      *Service
	evalID   uuid.UUID
	image    string
	box      *secretbox.Box
	artifact ArtifactUpload
}

func requireHoldoutRaceError(t *testing.T, operation string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s returned %v, want %v", operation, err, want)
	}
}

func newTrialHoldoutRaceFixture(t *testing.T) trialHoldoutRaceFixture {
	t.Helper()
	f := newPublicationAdmissionFixture(t)
	ctx := t.Context()
	artifact := testArtifact(t)
	src := &sourceFixture{base: artifact.BaseSHA, issue: forge.Issue{IID: 9, State: "opened"}}
	svc := New(f.pool, src, workersvc.New(store.New(f.pool), nil, workersvc.Params{}))
	image := fmt.Sprintf("sha256:%x", sha256.Sum256(f.owner[:]))
	key := sha256.Sum256(f.repo[:])
	box, err := secretbox.New(key[:])
	requireHoldoutRaceError(t, "create box", err, nil)

	settingstest.Set(t, f.pool, HoldoutsEnabledKey, "true")
	t.Cleanup(func() {
		ctx := context.Background()
		execHoldoutPlacement(t, ctx, f.pool, `DELETE FROM eval_holdout_provisions WHERE attempt_id IN
			(SELECT a.id FROM eval_holdout_attempts a JOIN evals e ON e.id=a.eval_id WHERE e.owner_user_id=$1)`, f.owner)
		execHoldoutPlacement(t, ctx, f.pool, `DELETE FROM eval_holdout_attempts WHERE eval_id IN
			(SELECT id FROM evals WHERE owner_user_id=$1)`, f.owner)
		execHoldoutPlacement(t, ctx, f.pool, `DELETE FROM users WHERE id=$1`, f.owner)
		execHoldoutPlacement(t, ctx, f.pool, `DELETE FROM eval_holdout_images WHERE digest=$1`, image)
		execHoldoutPlacement(t, ctx, f.pool, `DELETE FROM eval_holdout_policy_generations WHERE policy_key=$1`, image)
	})
	requireHoldoutRaceError(t, "allow holdout image", SetHoldoutImage(ctx, f.pool, f.owner, image, true), nil)
	draft, err := svc.Create(ctx, f.owner, CreateRequest{
		RepoID: f.repo, IssueIID: 9, IdempotencyKey: uuid.NewString(), Publish: "local",
		LeadReviewer: &ReviewerRequest{Harness: "claude", Model: "opus"},
		Candidates: []Candidate{
			{Label: "a", Harness: "claude", Model: "sonnet", Trials: 1},
			{Label: "b", Harness: "claude", Model: "sonnet", Trials: 1},
		},
	})
	requireHoldoutRaceError(t, "create eval", err, nil)
	return trialHoldoutRaceFixture{admissionFixture: f, svc: svc, evalID: draft.ID, image: image, box: box, artifact: artifact}
}

func (f trialHoldoutRaceFixture) put(ctx context.Context, svc *Service, content string) (HoldoutMetadata, error) {
	manifest := fmt.Sprintf(`{"version":1,"files":[{"path":"tests/private.txt","content":%q}],"build_argv":["build"],"test_argv":["test","{UZI_JUNIT_PATH}"],"image_digest":%q,"assertion":"suite.case"}`,
		content, f.image)
	return svc.PutHoldout(ctx, f.owner, f.evalID, strings.NewReader(manifest), f.box)
}

func (f trialHoldoutRaceFixture) attach(t *testing.T) HoldoutMetadata {
	t.Helper()
	meta, err := f.put(t.Context(), f.svc, "original bundle")
	requireHoldoutRaceError(t, "attach original bundle", err, nil)
	return meta
}

func (f trialHoldoutRaceFixture) requestVerification(t *testing.T, db DB) uuid.UUID {
	t.Helper()
	meta, err := New(db, nil, nil).RequestHoldoutVerification(t.Context(), f.owner, f.evalID)
	requireHoldoutRaceError(t, "request verification", err, nil)
	if meta.AttemptID == nil {
		t.Fatal("verification request omitted attempt ID")
	}
	return *meta.AttemptID
}

func finishVerificationFixture(t *testing.T, db DB, attempt uuid.UUID, verdict, reason string) {
	t.Helper()
	// Seed the durable worker result. Admission tests exercise the reader of
	// this receipt, while custody tests exercise its authenticated writer.
	_, err := db.Exec(t.Context(), `WITH finished AS (
		UPDATE eval_holdout_attempts SET state='finished' WHERE id=$1 RETURNING id
	)
	INSERT INTO eval_holdout_results (attempt_id,verdict,reason,elapsed_ms)
	SELECT id,$2,NULLIF($3,''),5 FROM finished`, attempt, verdict, reason)
	requireHoldoutRaceError(t, "finish verification fixture", err, nil)
}

func (f trialHoldoutRaceFixture) verify(t *testing.T, db DB, verdict string) uuid.UUID {
	t.Helper()
	attempt := f.requestVerification(t, db)
	finishVerificationFixture(t, db, attempt, verdict, "")
	return attempt
}

type holdoutRaceOperation struct {
	name string
	run  func(context.Context, *Service) error
	want error
}

type holdoutRaceCommitBarrier struct {
	DB
	reached, release chan struct{}
}

func (b holdoutRaceCommitBarrier) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := b.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return holdoutRacePausedTx{Tx: tx, barrier: b}, nil
}

type holdoutRacePausedTx struct {
	pgx.Tx
	barrier holdoutRaceCommitBarrier
}

func (tx holdoutRacePausedTx) Commit(ctx context.Context) error {
	close(tx.barrier.reached)
	select {
	case <-tx.barrier.release:
		return tx.Tx.Commit(ctx)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f trialHoldoutRaceFixture) race(t *testing.T, first, second holdoutRaceOperation) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	firstConn, err := f.pool.Acquire(ctx)
	requireHoldoutRaceError(t, "acquire first backend", err, nil)
	defer firstConn.Release()
	secondConn, err := f.pool.Acquire(ctx)
	requireHoldoutRaceError(t, "acquire second backend", err, nil)
	defer secondConn.Release()
	firstPID, secondPID := firstConn.Conn().PgConn().PID(), secondConn.Conn().PgConn().PID()
	barrier := holdoutRaceCommitBarrier{DB: firstConn.Conn(), reached: make(chan struct{}), release: make(chan struct{})}

	var firstErr, secondErr error
	firstDone, secondDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(firstDone)
		firstErr = first.run(ctx, New(barrier, f.svc.forges, f.svc.harness))
	}()
	defer func() {
		cancel()
		<-firstDone
	}()
	select {
	case <-barrier.reached:
	case <-firstDone:
		t.Fatalf("%s returned before reaching commit: %v", first.name, firstErr)
	case <-ctx.Done():
		t.Fatalf("waiting for %s to reach commit: %v", first.name, ctx.Err())
	}

	go func() {
		defer close(secondDone)
		secondErr = second.run(ctx, New(secondConn.Conn(), f.svc.forges, f.svc.harness))
	}()
	defer func() {
		cancel()
		<-secondDone
	}()
	// Keep the first transaction open until PostgreSQL identifies it as the
	// second transaction's blocker. Scheduling delays cannot choose the winner.
	for {
		select {
		case <-secondDone:
			t.Fatalf("%s returned without waiting for %s: %v", second.name, first.name, secondErr)
		default:
		}
		var blocked bool
		err := f.pool.QueryRow(ctx, `SELECT $1::int = ANY(pg_blocking_pids($2::int))`,
			firstPID, secondPID).Scan(&blocked)
		requireHoldoutRaceError(t, "observe competing transaction's lock wait", err, nil)
		if blocked {
			break
		}
	}
	t.Logf("PostgreSQL observed %s blocked by %s before commit", second.name, first.name)
	close(barrier.release)
	<-firstDone
	<-secondDone
	requireHoldoutRaceError(t, first.name, firstErr, first.want)
	requireHoldoutRaceError(t, second.name, secondErr, second.want)
}

func TestTrialHoldoutConfirmVersusReplaceLiveDB(t *testing.T) {
	for _, order := range []struct {
		name         string
		confirmFirst bool
	}{
		{name: "confirm_commits_first", confirmFirst: true},
		{name: "replace_commits_first"},
	} {
		t.Run(order.name, func(t *testing.T) {
			f := newTrialHoldoutRaceFixture(t)
			ctx := t.Context()
			original := f.attach(t)
			receipt := f.verify(t, f.pool, "red")
			confirm := holdoutRaceOperation{name: "confirm", run: func(ctx context.Context, svc *Service) error {
				_, err := svc.Confirm(ctx, f.owner, f.evalID, original.Revision, true, false, true)
				return err
			}}
			var replacement HoldoutMetadata
			replace := holdoutRaceOperation{name: "replace", run: func(ctx context.Context, svc *Service) error {
				out, err := f.put(ctx, svc, "replacement bundle")
				replacement = out
				return err
			}}
			if order.confirmFirst {
				replace.want = ErrStateConflict
				f.race(t, confirm, replace)
			} else {
				confirm.want = ErrRevisionConflict
				f.race(t, replace, confirm)
			}

			row, err := store.New(f.pool).GetEvalForOwner(ctx, store.GetEvalForOwnerParams{ID: f.evalID, OwnerUserID: f.owner})
			requireHoldoutRaceError(t, "read admission pin", err, nil)
			latest, err := f.svc.GetHoldout(ctx, f.owner, f.evalID)
			requireHoldoutRaceError(t, "read current holdout", err, nil)
			var originalAttached bool
			var receiptState, verdict string
			err = f.pool.QueryRow(ctx, `SELECT h.ciphertext IS NOT NULL,a.state,r.verdict
				FROM eval_holdouts h JOIN eval_holdout_attempts a USING (eval_id,version)
				JOIN eval_holdout_results r ON r.attempt_id=a.id WHERE a.id=$1`, receipt).
				Scan(&originalAttached, &receiptState, &verdict)
			requireHoldoutRaceError(t, "read original bundle and receipt", err, nil)
			if verdict != "red" {
				t.Fatalf("original verification result became %q", verdict)
			}
			if order.confirmFirst {
				if row.Status != "running" || row.Revision != original.Revision ||
					!row.HoldoutVersion.Valid || row.HoldoutVersion.Int32 != original.Version ||
					!row.HoldoutVerificationAttemptID.Valid || uuid.UUID(row.HoldoutVerificationAttemptID.Bytes) != receipt {
					t.Fatalf("admission lost original pin: status=%q revision=%d version=%v receipt=%v",
						row.Status, row.Revision, row.HoldoutVersion, row.HoldoutVerificationAttemptID)
				}
				if !originalAttached || receiptState != "finished" || latest.Version != original.Version ||
					latest.BundleDigest != original.BundleDigest || latest.Verification != "red" ||
					latest.AttemptID == nil || *latest.AttemptID != receipt {
					t.Fatalf("original bundle or receipt changed after rejected replacement: %+v", latest)
				}
				return
			}

			if row.Status != "draft" || row.ConfirmedAt.Valid || row.HoldoutVerificationAttemptID.Valid || row.HoldoutVersion.Valid {
				t.Fatalf("obsolete confirmation admitted an eval: status=%q version=%v receipt=%v",
					row.Status, row.HoldoutVersion, row.HoldoutVerificationAttemptID)
			}
			view, err := f.svc.Get(ctx, f.owner, f.evalID)
			requireHoldoutRaceError(t, "read unconfirmed eval", err, nil)
			for _, trial := range view.Trials {
				if trial.RunID != nil {
					t.Fatalf("obsolete confirmation started trial %s", trial.ID)
				}
			}
			if originalAttached || receiptState != "revoked" || latest.Version != original.Version+1 ||
				latest.Revision != original.Revision+1 || latest.BundleDigest != replacement.BundleDigest ||
				latest.BundleDigest == original.BundleDigest || latest.AttemptID != nil || latest.Verification != "unverified" {
				t.Fatalf("replacement left stale receipt or ciphertext: attached=%v receipt state=%q latest=%+v",
					originalAttached, receiptState, latest)
			}
			_, err = f.svc.GetHoldoutAttempt(ctx, f.owner, f.evalID, receipt)
			requireHoldoutRaceError(t, "poll superseded receipt", err, ErrNotFound)
			_, err = f.svc.Confirm(ctx, f.owner, f.evalID, latest.Revision, true, false, true)
			requireHoldoutRaceError(t, "confirm unverified replacement", err, ErrHoldoutConfirm)
		})
	}
}

func TestTrialHoldoutVerificationOrdinalLiveDB(t *testing.T) {
	f := newTrialHoldoutRaceFixture(t)
	ctx := t.Context()
	meta := f.attach(t)
	begin := func() pgx.Tx {
		t.Helper()
		tx, err := f.pool.Begin(ctx)
		requireHoldoutRaceError(t, "begin verification transaction", err, nil)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		return tx
	}
	older, newer := begin(), begin()
	// Request creates a savepoint in each outer transaction. PostgreSQL's now()
	// keeps the outer transaction's start time even though the older one acquires
	// the owner lock and creates its attempt second.
	red := f.verify(t, newer, "red")
	requireHoldoutRaceError(t, "commit first verification", newer.Commit(ctx), nil)
	green := f.verify(t, older, "green")
	requireHoldoutRaceError(t, "commit second verification", older.Commit(ctx), nil)
	var inverted bool
	err := f.pool.QueryRow(ctx, `SELECT first.created_at > second.created_at
		FROM eval_holdout_attempts first,eval_holdout_attempts second WHERE first.id=$1 AND second.id=$2`,
		red, green).Scan(&inverted)
	requireHoldoutRaceError(t, "check inverted creation timestamps", err, nil)
	if !inverted {
		t.Fatal("verification fixture did not invert timestamp order")
	}

	latest, err := f.svc.GetHoldout(ctx, f.owner, f.evalID)
	requireHoldoutRaceError(t, "poll latest verification", err, nil)
	if latest.AttemptID == nil || *latest.AttemptID != green || latest.Verification != "green" {
		t.Fatalf("latest verification did not follow ordinal: %+v", latest)
	}
	exact, err := f.svc.GetHoldoutAttempt(ctx, f.owner, f.evalID, red)
	requireHoldoutRaceError(t, "poll exact earlier verification", err, nil)
	if exact.AttemptID == nil || *exact.AttemptID != red || exact.Verification != "red" {
		t.Fatalf("earlier receipt did not retain its result: %+v", exact)
	}
	_, err = f.svc.Confirm(ctx, f.owner, f.evalID, meta.Revision, true, false, true)
	requireHoldoutRaceError(t, "confirm with earlier red but latest green", err, ErrHoldoutConfirm)
}

func (f trialHoldoutRaceFixture) freezeTrial(t *testing.T, running View) (TrialView, uuid.UUID, string) {
	t.Helper()
	ctx := t.Context()
	i := slices.IndexFunc(running.Trials, func(trial TrialView) bool { return trial.RunID != nil })
	if i < 0 {
		t.Fatal("no trial admitted")
	}
	trial := running.Trials[i]
	_, digest, err := f.artifact.validate(ctx)
	requireHoldoutRaceError(t, "validate artifact fixture", err, nil)
	patchSHA := fmt.Sprintf("%x", sha256.Sum256(f.artifact.Patch))
	receipt := uuid.New()
	// Stand in for model-run completion and artifact ingestion.
	f.exec(`UPDATE runs SET status='completed',finished_at=clock_timestamp() WHERE id=$1`, *trial.RunID)
	f.exec(`UPDATE eval_trials SET status='completed',finished_at=clock_timestamp(),
		usage_finalized_at=clock_timestamp(),usage_snapshot='{}',cost_status='unreported',
		artifact_receipt_id=$2,artifact_worker_id=$3,artifact_claim_generation=1,artifact_digest=$4,
		tree_sha=$5,patch_sha256=$6,patch=$7,patch_size=$8,head_sha=$9,neutral_pack=$10 WHERE id=$1`,
		trial.ID, receipt, uuid.New(), digest, f.artifact.TreeSHA, patchSHA,
		f.artifact.Patch, len(f.artifact.Patch), f.artifact.HeadSHA, f.artifact.Pack)
	return trial, receipt, digest
}

func (f trialHoldoutRaceFixture) prepareTrialLaunch(t *testing.T) (uuid.UUID, HoldoutCustodyIdentity) {
	t.Helper()
	ctx := t.Context()
	meta := f.attach(t)
	f.verify(t, f.pool, "red")
	running, err := f.svc.Confirm(ctx, f.owner, f.evalID, meta.Revision, true, false, true)
	requireHoldoutRaceError(t, "confirm eval with verified holdout", err, nil)
	trial, receipt, digest := f.freezeTrial(t, running)
	requireHoldoutRaceError(t, "advance completed trial", f.svc.Advance(ctx, f.owner, f.evalID), nil)

	var attempt uuid.UUID
	err = f.pool.QueryRow(ctx, `SELECT id FROM eval_holdout_attempts WHERE eval_id=$1 AND trial_id=$2 AND state='pending'`,
		f.evalID, trial.ID).Scan(&attempt)
	requireHoldoutRaceError(t, "find pending trial attempt", err, nil)
	p, err := f.svc.ReserveHoldoutProvision(ctx, attempt, HoldoutTrialProfile, "holdout-test")
	requireHoldoutRaceError(t, "place V2 holdout", err, nil)
	if !p.Trial || p.RunID == nil || p.WorkerID == nil {
		t.Fatal("V2 provision omitted trial custody coordinates")
	}
	id := HoldoutCustodyIdentity{
		AttemptID: attempt, RunID: *p.RunID, WorkerID: *p.WorkerID, PodUID: uuid.NewString(),
		JoinTokenHash: sha256.Sum256([]byte(uuid.NewString())), ImageDigest: f.image, Trial: true,
	}
	// Supply the controller's attested bind. Worker phase transitions below go
	// through the real custody methods.
	f.exec(`UPDATE eval_holdout_attempts SET pod_uid=$2,join_token_hash=$3,prepared_image_digest=$4,
		local_image_id=$4,profile_verified_at=clock_timestamp() WHERE id=$1`, attempt, id.PodUID, id.JoinTokenHash[:], f.image)
	claim, err := f.svc.ClaimHoldout(ctx, id)
	requireHoldoutRaceError(t, "claim V2 holdout", err, nil)
	id.ClaimGeneration = claim.ClaimGeneration
	proof := TrialHoldoutProof{AttemptID: attempt, ArtifactReceiptID: receipt, ArtifactDigest: digest, TreeSHA: f.artifact.TreeSHA}
	resolve := func(context.Context, *store.Queries, uuid.UUID) error { return nil }
	patch, err := f.svc.FetchTrialHoldoutArtifact(ctx, id, resolve)
	requireHoldoutRaceError(t, "fetch trial artifact", err, nil)
	if !bytes.Equal(patch, f.artifact.Patch) {
		t.Fatal("custody released a different artifact")
	}
	requireHoldoutRaceError(t, "verify trial artifact", f.svc.VerifyTrialHoldoutStage(ctx, id, proof, false), nil)
	bundle, err := f.svc.ReleaseHoldoutBundle(ctx, id, f.box)
	requireHoldoutRaceError(t, "release trial bundle", err, nil)
	if fmt.Sprintf("%x", sha256.Sum256(bundle)) != meta.BundleDigest {
		t.Fatal("custody released a different bundle")
	}
	requireHoldoutRaceError(t, "verify trial stage", f.svc.VerifyTrialHoldoutStage(ctx, id, proof, true), nil)
	return trial.ID, id
}

func (f trialHoldoutRaceFixture) reserveTrialLaunch(t *testing.T) (uuid.UUID, HoldoutCustodyIdentity) {
	t.Helper()
	trialID, id := f.prepareTrialLaunch(t)
	image, err := f.svc.ReserveTrialHoldoutLaunch(t.Context(), id)
	requireHoldoutRaceError(t, "reserve V2 launch", err, nil)
	if image != f.image {
		t.Fatal("reservation returned a different image")
	}
	return trialID, id
}

func TestTrialHoldoutV2ResultVersusCancelLiveDB(t *testing.T) {
	for _, order := range []struct {
		name        string
		resultFirst bool
	}{
		{name: "result_commits_first", resultFirst: true},
		{name: "cancel_commits_first"},
	} {
		t.Run(order.name, func(t *testing.T) {
			f := newTrialHoldoutRaceFixture(t)
			ctx := t.Context()
			trial, id := f.reserveTrialLaunch(t)
			result := HoldoutVerificationResult{
				Verdict: "pass", ElapsedMS: 137,
				Evidence: &HoldoutVerificationEvidence{BuildSucceeded: true, ExitCode: new(int32), DeclaredCase: "passed"},
			}
			finish := holdoutRaceOperation{name: "V2 result", run: func(ctx context.Context, svc *Service) error {
				return svc.FinishTrialHoldout(ctx, id, result)
			}}
			cancel := holdoutRaceOperation{name: "cancel", run: func(ctx context.Context, svc *Service) error {
				_, err := svc.Cancel(ctx, f.owner, f.evalID)
				return err
			}}
			wantVerdict, wantReason, wantElapsed := "pass", "", int32(137)
			if order.resultFirst {
				f.race(t, finish, cancel)
			} else {
				finish.want = ErrStateConflict
				f.race(t, cancel, finish)
				wantVerdict, wantReason, wantElapsed = "ungradable", "cancelled", 0
			}
			replay := HoldoutVerificationResult{Verdict: "ungradable", Reason: "timeout", ElapsedMS: 271}
			requireHoldoutRaceError(t, "replay different result", f.svc.FinishTrialHoldout(ctx, id, replay), ErrStateConflict)
			patch, err := f.svc.FetchTrialHoldoutArtifact(ctx, id, func(context.Context, *store.Queries, uuid.UUID) error {
				t.Error("stale claim reached the source resolver")
				return nil
			})
			requireHoldoutRaceError(t, "fetch with stale custody", err, ErrStateConflict)
			bundle, err := f.svc.ReleaseHoldoutBundle(ctx, id, f.box)
			requireHoldoutRaceError(t, "release with stale custody", err, ErrStateConflict)
			if patch != nil || bundle != nil {
				t.Fatal("stale custody returned private bytes")
			}
			work, err := f.svc.ListHoldoutControllerWork(ctx, HoldoutTrialProfile, uuid.Nil)
			requireHoldoutRaceError(t, "read controller cleanup work", err, nil)
			if !slices.Contains(work, HoldoutControllerWork{AttemptID: id.AttemptID, Stop: true}) {
				t.Fatal("revoked trial custody lost controller cleanup work")
			}
			report, err := f.svc.Report(ctx, f.owner, f.evalID)
			requireHoldoutRaceError(t, "read cancelled eval report", err, nil)
			i := slices.IndexFunc(report.Trials, func(v TrialView) bool { return v.ID == trial })
			if report.Status != "cancelled" || i < 0 {
				t.Fatalf("expected cancelled eval and reported trial, got status %q and trial index %d", report.Status, i)
			}
			got := report.Trials[i].Holdout
			gotReason := ""
			if got != nil && got.Reason != nil {
				gotReason = *got.Reason
			}
			if got == nil || got.Verdict != wantVerdict || gotReason != wantReason ||
				got.ElapsedMS == nil || *got.ElapsedMS != wantElapsed {
				t.Fatalf("outcome = %+v (reason %q), want %q/%q/%d", got, gotReason, wantVerdict, wantReason, wantElapsed)
			}
		})
	}
}

// An expiry poll may see the old row while launch owns the attempt lock.
func TestTrialHoldoutExpiryDiscoveryLiveDB(t *testing.T) {
	f := newTrialHoldoutRaceFixture(t)
	_, id := f.prepareTrialLaunch(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f.exec(`UPDATE eval_holdout_attempts SET deadline_at=clock_timestamp()+interval '1 second' WHERE id=$1`, id.AttemptID)
	barrier := holdoutRaceCommitBarrier{DB: f.pool, reached: make(chan struct{}), release: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := New(barrier, nil, nil).ReserveTrialHoldoutLaunch(ctx, id)
		done <- err
	}()
	select {
	case <-barrier.reached:
	case err := <-done:
		t.Fatalf("launch did not reach commit: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	_, err := f.pool.Exec(ctx, `SELECT pg_sleep(GREATEST(0, EXTRACT(EPOCH FROM deadline_at-clock_timestamp())))
		FROM eval_holdout_attempts WHERE id=$1`, id.AttemptID)
	requireHoldoutRaceError(t, "wait for old committed deadline", err, nil)
	work, err := f.svc.ListHoldoutControllerWork(ctx, HoldoutTrialProfile, uuid.Nil)
	requireHoldoutRaceError(t, "list during uncommitted launch", err, nil)
	close(barrier.release)
	select {
	case err := <-done:
		requireHoldoutRaceError(t, "commit launch", err, nil)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if slices.Contains(work, HoldoutControllerWork{AttemptID: id.AttemptID, Stop: true}) {
		t.Error("discovery advertised a stale expiry stop")
	}

	f.exec(`UPDATE eval_holdout_attempts SET deadline_at=clock_timestamp()-interval '1 second' WHERE id=$1`, id.AttemptID)
	work, err = f.svc.ListHoldoutControllerWork(ctx, HoldoutTrialProfile, uuid.Nil)
	requireHoldoutRaceError(t, "list genuinely expired attempt", err, nil)
	var state string
	err = f.pool.QueryRow(ctx, "SELECT state FROM eval_holdout_attempts WHERE id=$1", id.AttemptID).Scan(&state)
	requireHoldoutRaceError(t, "read expired attempt state", err, nil)
	if state != "revoked" || !slices.Contains(work, HoldoutControllerWork{AttemptID: id.AttemptID, Stop: true}) {
		t.Fatalf("expiry should commit revocation before discovery: state=%s work=%+v", state, work)
	}
}
