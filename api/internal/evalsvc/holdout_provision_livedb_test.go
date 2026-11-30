package evalsvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/store"
)

type holdoutCommitDB struct {
	DB
	commit func(context.Context, pgx.Tx) error
}

func (db holdoutCommitDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := db.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return holdoutCommitTx{Tx: tx, commit: db.commit}, nil
}

type holdoutCommitTx struct {
	pgx.Tx
	commit func(context.Context, pgx.Tx) error
}

func (tx holdoutCommitTx) Commit(ctx context.Context) error {
	return tx.commit(ctx, tx.Tx)
}

func TestHoldoutProvisionLiveDB(t *testing.T) {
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

	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	want := func(t *testing.T, err, expected error) {
		t.Helper()
		if !errors.Is(err, expected) {
			t.Fatalf("error=%v, want %v", err, expected)
		}
	}
	exec := func(t *testing.T, sql string, args ...any) {
		t.Helper()
		execHoldoutPlacement(t, t.Context(), pool, sql, args...)
	}
	owner, conn, repo := uuid.New(), uuid.New(), uuid.New()
	image := fmt.Sprintf("sha256:%x", sha256.Sum256(owner[:]))
	base := strings.Repeat("a", 40)
	key := sha256.Sum256(repo[:])
	box, err := secretbox.New(key[:])
	must(t, err)
	manifest := fmt.Sprintf(`{"version":1,"files":[{"path":"tests/hidden.txt","content":"fixture"}],"build_argv":["build"],"test_argv":["test","{UZI_JUNIT_PATH}"],"image_digest":%q,"assertion":"suite.case"}`, image)
	var originalSetting string
	must(t, pool.QueryRow(ctx, `SELECT value FROM app_settings WHERE key=$1`, HoldoutsEnabledKey).Scan(&originalSetting))
	pause, err := store.ReadInstanceIntakePause(ctx, store.New(pool))
	must(t, err)
	if pause.RowMissing {
		t.Fatal("intake pause singleton is missing")
	}
	t.Cleanup(func() {
		ctx := context.Background()
		execHoldoutPlacement(t, ctx, pool, `UPDATE instance_intake_pause SET active=$1,since=$2 WHERE id`, pause.Active, pause.Since)
		execHoldoutPlacement(t, ctx, pool, `UPDATE app_settings SET value=$1 WHERE key=$2`, originalSetting, HoldoutsEnabledKey)
		execHoldoutPlacement(t, ctx, pool, `DELETE FROM users WHERE id=$1`, owner)
		execHoldoutPlacement(t, ctx, pool, `DELETE FROM eval_holdout_images WHERE digest=$1`, image)
	})
	seedParent := func(t *testing.T, owner, conn, repo uuid.UUID) {
		t.Helper()
		exec(t, `INSERT INTO users (id,email,password_hash) VALUES ($1,$2,'x')`, owner, owner.String()+"@provision.test")
		exec(t, `INSERT INTO forge_connections
			(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext)
			VALUES ($1,$2,'gitlab','https://forge.test','bot',1,$3)`, conn, owner, []byte{1})
		exec(t, `INSERT INTO repos (id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch,enabled)
			VALUES ($1,$2,42,'g/provision','https://forge.test/g/provision','main',true)`, repo, conn)
	}
	seedParent(t, owner, conn, repo)
	exec(t, `UPDATE app_settings SET value='true' WHERE key=$1`, HoldoutsEnabledKey)
	exec(t, `UPDATE instance_intake_pause SET active=false,since=NULL WHERE id`)
	must(t, SetHoldoutImage(ctx, pool, owner, image, true))

	svc := New(pool, nil, nil)
	newAttempt := func(t *testing.T, owner, repo uuid.UUID) (uuid.UUID, uuid.UUID) {
		t.Helper()
		ctx := t.Context()
		row, err := store.New(pool).CreateEval(ctx, store.CreateEvalParams{
			OwnerUserID: owner, RepoID: repo, IdempotencyKey: uuid.NewString(), IssueIid: 9,
			IssueDigest: fixedIssueDigest, BaseSha: base, MaxTrials: 1,
			TrialWallSeconds: 7200, AdmissionSummary: []byte("{}"),
		})
		must(t, err)
		_, err = svc.PutHoldout(ctx, owner, row.ID, strings.NewReader(manifest), box)
		must(t, err)
		_, err = svc.RequestHoldoutVerification(ctx, owner, row.ID)
		must(t, err)
		var attempt uuid.UUID
		must(t, pool.QueryRow(ctx, `SELECT id FROM eval_holdout_attempts WHERE eval_id=$1`, row.ID).Scan(&attempt))
		t.Cleanup(func() {
			ctx := context.Background()
			execHoldoutPlacement(t, ctx, pool, `DELETE FROM eval_holdout_provisions WHERE attempt_id=$1`, attempt)
			execHoldoutPlacement(t, ctx, pool, `DELETE FROM eval_holdout_attempts WHERE id=$1`, attempt)
		})
		return attempt, row.ID
	}
	reserve := func(t *testing.T, attempt uuid.UUID) HoldoutProvision {
		t.Helper()
		p, err := svc.ReserveHoldoutProvision(t.Context(), attempt, HoldoutPlacementProfile, "holdout-test")
		must(t, err)
		if p.AttemptID != attempt || p.Revision != 1 || p.RunID == nil || p.WorkerID == nil ||
			p.ImageDigest != image || p.Secret != HoldoutCreateUnissued || p.Pod != HoldoutCreateUnissued {
			t.Fatalf("invalid reservation: %+v", p)
		}
		return p
	}
	observe := func(t *testing.T, p HoldoutProvision, o HoldoutCreateObservation) HoldoutProvision {
		t.Helper()
		next, err := svc.ObserveHoldoutCreate(t.Context(), p.AttemptID, p.Revision, o)
		must(t, err)
		return next
	}
	issue := func(t *testing.T, p HoldoutProvision, resource HoldoutProvisionResource) HoldoutCreateAuthorization {
		t.Helper()
		a, err := svc.AuthorizeHoldoutCreate(t.Context(), p.AttemptID, p.Revision, resource)
		must(t, err)
		return a
	}

	t.Run("one-shot authorization and exact binding", func(t *testing.T) {
		ctx := t.Context()
		attempt, _ := newAttempt(t, owner, repo)
		p := reserve(t, attempt)
		_, err := svc.AuthorizeHoldoutCreate(ctx, attempt, p.Revision, HoldoutProvisionPod)
		want(t, err, ErrStateConflict)

		type result struct {
			auth HoldoutCreateAuthorization
			err  error
		}
		out := make(chan result, 2)
		for range 2 {
			go func() {
				a, err := svc.AuthorizeHoldoutCreate(ctx, attempt, p.Revision, HoldoutProvisionSecret)
				out <- result{a, err}
			}()
		}
		var auth HoldoutCreateAuthorization
		winners := 0
		for range 2 {
			r := <-out
			if r.err == nil {
				winners++
				auth = r.auth
			} else if r.auth.JoinToken != "" || !errors.Is(r.err, ErrRevisionConflict) {
				t.Fatalf("unexpected authorization rejection: %v", r.err)
			}
		}
		if winners != 1 || auth.JoinToken == "" || auth.Secret != HoldoutCreateOutstanding {
			t.Fatalf("expected one issued Secret authorization, got %d", winners)
		}
		readback, err := New(pool, nil, nil).LoadHoldoutProvision(ctx, attempt)
		must(t, err)
		replay, err := svc.AuthorizeHoldoutCreate(ctx, attempt, readback.Revision, HoldoutProvisionSecret)
		want(t, err, ErrStateConflict)
		if replay.JoinToken != "" || readback.Revision != auth.Revision || readback.Secret != HoldoutCreateOutstanding {
			t.Fatal("readback or replay broke the create barrier")
		}
		hash := sha256.Sum256([]byte(auth.JoinToken))
		var storedHash []byte
		var boundPod *string
		must(t, pool.QueryRow(ctx, `SELECT join_token_hash,pod_uid FROM eval_holdout_attempts WHERE id=$1`, attempt).
			Scan(&storedHash, &boundPod))
		if !bytes.Equal(hash[:], storedHash) || boundPod != nil {
			t.Fatal("authorization did not store only the hash without binding custody")
		}

		secretUID, podUID := uuid.NewString(), uuid.NewString()
		p = observe(t, readback, HoldoutCreateObservation{Resource: HoldoutProvisionSecret, Outcome: HoldoutCreateSucceeded, UID: secretUID})
		exec(t, `UPDATE instance_intake_pause SET active=true,since=clock_timestamp() WHERE id`)
		t.Cleanup(func() {
			execHoldoutPlacement(t, context.Background(), pool, `UPDATE instance_intake_pause SET active=false,since=NULL WHERE id`)
		})
		_, err = svc.AuthorizeHoldoutCreate(ctx, attempt, p.Revision, HoldoutProvisionPod)
		want(t, err, ErrHoldoutIntakePaused)
		exec(t, `UPDATE instance_intake_pause SET active=false,since=NULL WHERE id`)
		a := issue(t, p, HoldoutProvisionPod)
		if a.JoinToken != "" || a.Pod != HoldoutCreateOutstanding || a.SecretUID != secretUID {
			t.Fatal("invalid Pod authorization")
		}
		_, err = svc.AuthorizeHoldoutCreate(ctx, attempt, a.Revision, HoldoutProvisionPod)
		want(t, err, ErrStateConflict)

		podObs := HoldoutCreateObservation{Resource: HoldoutProvisionPod, Outcome: HoldoutCreateSucceeded, UID: podUID}
		p = observe(t, a.HoldoutProvision, podObs)
		podObs.NodeName = "node-1"
		p = observe(t, p, podObs)
		id := HoldoutCustodyIdentity{AttemptID: attempt, RunID: *p.RunID, WorkerID: *p.WorkerID, PodUID: podUID,
			JoinTokenHash: hash, ImageDigest: image}
		_, err = svc.ClaimHoldout(ctx, id)
		want(t, err, ErrStateConflict)

		e := HoldoutProfileEvidence{PodUID: podUID, NodeName: podObs.NodeName, ObservedAt: time.Now(),
			ImageDigest: image, LocalImageID: image, Rootless: true, Preloaded: true, OuterCgroupEnforced: true,
			CgroupControlsHidden: true, CPUMillis: 1000, MemoryBytes: 2 << 30, PIDs: 128,
			ScratchBytes: 512 << 20, StageBytes: 256 << 20}
		bad := e
		bad.NodeName = "other-node"
		_, err = svc.BindHoldoutPod(ctx, attempt, p.Revision, bad)
		want(t, err, ErrStateConflict)
		bad = e
		bad.ObservedAt = time.Now().Add(time.Hour)
		_, err = svc.BindHoldoutPod(ctx, attempt, p.Revision, bad)
		want(t, err, ErrStateConflict)
		bad = e
		bad.PIDs++
		_, err = svc.BindHoldoutPod(ctx, attempt, p.Revision, bad)
		want(t, err, ErrInvalidRequest)
		// Both faults strike at the commit boundary, after the real binding SQL.
		rolledBackAtCommit := false
		rolledBack := New(holdoutCommitDB{DB: pool, commit: func(ctx context.Context, tx pgx.Tx) error {
			if err := tx.Rollback(ctx); err != nil {
				return err
			}
			rolledBackAtCommit = true
			return errors.New("injected rollback before bind commit")
		}}, nil, nil)
		failed, err := rolledBack.BindHoldoutPod(ctx, attempt, p.Revision, e)
		want(t, err, ErrHoldoutProvisionUnavailable)
		if !rolledBackAtCommit || failed != (HoldoutProvision{}) {
			t.Fatal("expected a rollback at commit with no returned authority")
		}
		retry := New(pool, nil, nil)
		loaded, err := retry.LoadHoldoutProvision(ctx, attempt)
		must(t, err)
		if loaded.Bound || loaded.Revision != p.Revision || loaded.PodUID != podUID {
			t.Fatal("rollback changed the observed, unbound provision")
		}
		_, err = retry.ClaimHoldout(ctx, id)
		want(t, err, ErrStateConflict)
		loaded, err = retry.ObserveHoldoutCreate(ctx, attempt, loaded.Revision, podObs)
		must(t, err)
		e.ObservedAt = time.Now()
		lostReply := New(holdoutCommitDB{DB: pool, commit: func(ctx context.Context, tx pgx.Tx) error {
			if err := tx.Commit(ctx); err != nil {
				return err
			}
			return errors.New("injected lost bind commit reply")
		}}, nil, nil)
		failed, err = lostReply.BindHoldoutPod(ctx, attempt, loaded.Revision, e)
		want(t, err, ErrHoldoutProvisionUnavailable)
		if failed != (HoldoutProvision{}) {
			t.Fatal("lost bind reply returned authority")
		}

		recovered := New(pool, nil, nil)
		bound, err := recovered.LoadHoldoutProvision(ctx, attempt)
		must(t, err)
		if !bound.Bound || bound.Revision != loaded.Revision+1 || bound.PodUID != podUID || bound.NodeName != e.NodeName {
			t.Fatal("accepted binding did not survive the lost reply")
		}
		_, err = recovered.BindHoldoutPod(ctx, attempt, bound.Revision, e)
		want(t, err, ErrStateConflict)
		wrongPod, wrongHash := id, id
		wrongPod.PodUID = uuid.NewString()
		wrongHash.JoinTokenHash[0] ^= 1
		for _, wrong := range []HoldoutCustodyIdentity{wrongPod, wrongHash} {
			claim, err := recovered.ClaimHoldout(ctx, wrong)
			want(t, err, ErrStateConflict)
			if claim != (HoldoutClaim{}) {
				t.Fatal("wrong custody returned coordinates")
			}
		}
		claim, err := recovered.ClaimHoldout(ctx, id)
		must(t, err)
		if claim.ClaimGeneration != 1 {
			t.Fatal("bound pod did not obtain custody")
		}
		stopping, err := svc.StopHoldoutProvision(ctx, attempt, bound.Revision)
		must(t, err)
		id.ClaimGeneration = claim.ClaimGeneration
		assertDenied := func(s *Service) {
			t.Helper()
			fresh := id
			fresh.ClaimGeneration = 0
			claim, err := s.ClaimHoldout(ctx, fresh)
			want(t, err, ErrStateConflict)
			plain, err := s.ReleaseHoldoutBundle(ctx, id, box)
			want(t, err, ErrStateConflict)
			if claim != (HoldoutClaim{}) || plain != nil {
				t.Fatal("stopped custody exposed coordinates or plaintext")
			}
		}
		assertDenied(svc)
		stopping, err = svc.RecordHoldoutProcessStopped(ctx, attempt, stopping.Revision, podUID, e.NodeName)
		must(t, err)
		stopped, err := svc.AcknowledgeHoldoutCleanup(ctx, attempt, stopping.Revision, HoldoutCleanupEvidence{
			PodUID: podUID, NodeName: e.NodeName, SecretUID: secretUID,
			PodTerminated: true, VolumesRemoved: true, JoinRemoved: true,
		})
		must(t, err)
		if !stopped.Stopped {
			t.Fatal("expected terminal provision after positive cleanup")
		}
		assertDenied(recovered)
		_, err = recovered.ObserveHoldoutCreate(ctx, attempt, stopped.Revision, podObs)
		want(t, err, ErrStateConflict)

		exec(t, `UPDATE eval_holdout_provisions SET cleaned_at=clock_timestamp()-interval '25 hours' WHERE attempt_id=$1`, attempt)
		must(t, recovered.maintainHoldoutCustody(ctx))
		retired := New(pool, nil, nil)
		_, err = retired.LoadHoldoutProvision(ctx, attempt)
		want(t, err, ErrNotFound)
		_, err = retired.ObserveHoldoutCreate(ctx, attempt, stopped.Revision, podObs)
		want(t, err, ErrNotFound)
		assertDenied(retired)
	})

	for _, parent := range []string{"eval", "forge connection", "account"} {
		t.Run("outstanding create survives parent cascade and stop/"+parent, func(t *testing.T) {
			ctx := t.Context()
			owner, conn, repo := uuid.New(), uuid.New(), uuid.New()
			seedParent(t, owner, conn, repo)
			t.Cleanup(func() {
				execHoldoutPlacement(t, context.Background(), pool, `DELETE FROM users WHERE id=$1`, owner)
			})
			attempt, eval := newAttempt(t, owner, repo)
			a := issue(t, reserve(t, attempt), HoldoutProvisionSecret)
			secretUID, podUID := uuid.NewString(), uuid.NewString()
			p := observe(t, a.HoldoutProvision, HoldoutCreateObservation{Resource: HoldoutProvisionSecret, Outcome: HoldoutCreateSucceeded, UID: secretUID})
			a = issue(t, p, HoldoutProvisionPod)

			switch parent {
			case "eval":
				exec(t, `DELETE FROM evals WHERE id=$1`, eval)
			case "forge connection":
				exec(t, `DELETE FROM forge_connections WHERE id=$1`, conn)
			case "account":
				exec(t, `DELETE FROM users WHERE id=$1`, owner)
			}
			_, err := svc.GetHoldout(ctx, owner, eval)
			want(t, err, ErrNotFound)
			p, err = svc.LoadHoldoutProvision(ctx, attempt)
			must(t, err)
			if p.Revision != a.Revision || p.Pod != HoldoutCreateOutstanding || p.SecretUID != secretUID {
				t.Fatal("parent deletion changed the independent create ledger")
			}
			_, err = svc.AcknowledgeHoldoutCleanup(ctx, attempt, p.Revision, HoldoutCleanupEvidence{})
			want(t, err, ErrStateConflict)
			p, err = svc.StopHoldoutProvision(ctx, attempt, a.Revision)
			must(t, err)
			joinOnly := HoldoutCleanupEvidence{SecretUID: secretUID, JoinRemoved: true}
			_, err = svc.AcknowledgeHoldoutCleanup(ctx, attempt, p.Revision, joinOnly)
			want(t, err, ErrStateConflict)
			_, err = svc.ObserveHoldoutCreate(ctx, attempt, a.Revision,
				HoldoutCreateObservation{Resource: HoldoutProvisionPod, Outcome: HoldoutCreateSucceeded, UID: podUID})
			want(t, err, ErrRevisionConflict)

			p = observe(t, p, HoldoutCreateObservation{Resource: HoldoutProvisionPod, Outcome: HoldoutCreateSucceeded, UID: podUID, NodeName: "node-1"})
			proof := HoldoutCleanupEvidence{
				SecretUID: secretUID, JoinRemoved: true, PodUID: podUID, NodeName: "node-1",
				PodTerminated: true, VolumesRemoved: true,
			}
			_, err = svc.AcknowledgeHoldoutCleanup(ctx, attempt, p.Revision, proof)
			want(t, err, ErrStateConflict)
			p, err = svc.RecordHoldoutProcessStopped(ctx, attempt, p.Revision, podUID, "node-1")
			must(t, err)
			p, err = New(pool, nil, nil).LoadHoldoutProvision(ctx, attempt)
			must(t, err)
			if !p.ProcessStopped {
				t.Fatal("process termination did not survive its transaction")
			}
			wrong := proof
			wrong.VolumesRemoved = false
			_, err = svc.AcknowledgeHoldoutCleanup(ctx, attempt, p.Revision, wrong)
			want(t, err, ErrStateConflict)
			wrong = proof
			wrong.SecretUID = uuid.NewString()
			_, err = svc.AcknowledgeHoldoutCleanup(ctx, attempt, p.Revision, wrong)
			want(t, err, ErrStateConflict)
			stopped, err := svc.AcknowledgeHoldoutCleanup(ctx, attempt, p.Revision, proof)
			must(t, err)
			var confirmed bool
			must(t, pool.QueryRow(ctx, `SELECT teardown_confirmed_at IS NOT NULL FROM eval_holdout_attempts WHERE id=$1`, attempt).Scan(&confirmed))
			if !stopped.Stopped || !confirmed {
				t.Fatal("cleanup was not committed to both provision and custody state")
			}
		})
	}

	t.Run("outstanding Secret requires positive resolution", func(t *testing.T) {
		ctx := t.Context()
		attempt, _ := newAttempt(t, owner, repo)
		a := issue(t, reserve(t, attempt), HoldoutProvisionSecret)
		p, err := svc.StopHoldoutProvision(ctx, attempt, a.Revision)
		must(t, err)
		replay, err := svc.AuthorizeHoldoutCreate(ctx, attempt, p.Revision, HoldoutProvisionSecret)
		want(t, err, ErrStateConflict)
		if replay.JoinToken != "" {
			t.Fatal("stop returned join authority")
		}
		_, err = svc.AcknowledgeHoldoutCleanup(ctx, attempt, p.Revision, HoldoutCleanupEvidence{})
		want(t, err, ErrStateConflict)
		p = observe(t, p, HoldoutCreateObservation{Resource: HoldoutProvisionSecret, Outcome: HoldoutCreateNeverCommitted})
		stopped, err := svc.AcknowledgeHoldoutCleanup(ctx, attempt, p.Revision, HoldoutCleanupEvidence{})
		must(t, err)
		if !stopped.Stopped || stopped.Secret != HoldoutCreateNeverCommitted || stopped.Pod != HoldoutCreateUnissued {
			t.Fatal("cleanup lost the confirmed create outcomes")
		}
	})

	t.Run("no creation authorized", func(t *testing.T) {
		ctx := t.Context()
		attempt, _ := newAttempt(t, owner, repo)
		_, err := svc.ReserveHoldoutPlacement(ctx, attempt, HoldoutPlacementProfile)
		must(t, err)
		p, err := svc.StopHoldoutProvision(ctx, attempt, 0)
		must(t, err)
		if p.Secret != HoldoutCreateUnissued || p.Pod != HoldoutCreateUnissued || !p.Stopping {
			t.Fatal("stop invented authorized work")
		}
		stopped, err := svc.AcknowledgeHoldoutCleanup(ctx, attempt, p.Revision, HoldoutCleanupEvidence{})
		must(t, err)
		if !stopped.Stopped {
			t.Fatal("no-create attempt remained pending")
		}
		exec(t, `UPDATE eval_holdout_provisions SET cleaned_at=clock_timestamp()-interval '25 hours' WHERE attempt_id=$1`, attempt)
		must(t, svc.maintainHoldoutCustody(ctx))
		_, err = svc.LoadHoldoutProvision(ctx, attempt)
		want(t, err, ErrNotFound)
		_, err = svc.StopHoldoutProvision(ctx, attempt, 0)
		want(t, err, ErrStateConflict)
		_, err = svc.LoadHoldoutProvision(ctx, attempt)
		want(t, err, ErrNotFound)
	})
}
