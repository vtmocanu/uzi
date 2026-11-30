package evalsvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"reflect"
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

	newBound := func(t *testing.T) (HoldoutProvision, HoldoutProfileEvidence, HoldoutCustodyIdentity, uuid.UUID) {
		t.Helper()
		ctx := t.Context()
		attempt, evalID := newAttempt(t, owner, repo)
		a := issue(t, reserve(t, attempt), HoldoutProvisionSecret)
		p := observe(t, a.HoldoutProvision, HoldoutCreateObservation{
			Resource: HoldoutProvisionSecret, Outcome: HoldoutCreateSucceeded, UID: uuid.NewString(),
		})
		p = observe(t, issue(t, p, HoldoutProvisionPod).HoldoutProvision, HoldoutCreateObservation{
			Resource: HoldoutProvisionPod, Outcome: HoldoutCreateSucceeded, UID: uuid.NewString(), NodeName: "node-1",
		})
		e := HoldoutProfileEvidence{PodUID: p.PodUID, NodeName: p.NodeName, ImageDigest: image, LocalImageID: image,
			Rootless: true, Preloaded: true, OuterCgroupEnforced: true, CgroupControlsHidden: true,
			CPUMillis: 1000, MemoryBytes: 2 << 30, PIDs: 128, ScratchBytes: 512 << 20, StageBytes: 256 << 20}
		must(t, pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&e.ObservedAt))
		p, err := svc.BindHoldoutPod(ctx, attempt, p.Revision, e)
		must(t, err)
		return p, e, HoldoutCustodyIdentity{
			AttemptID: attempt, RunID: *p.RunID, WorkerID: *p.WorkerID, PodUID: p.PodUID,
			ImageDigest: image, JoinTokenHash: sha256.Sum256([]byte(a.JoinToken)),
		}, evalID
	}
	dbNow := func(t *testing.T) time.Time {
		t.Helper()
		var now time.Time
		must(t, pool.QueryRow(t.Context(), `SELECT clock_timestamp()`).Scan(&now))
		return now
	}
	snapshot := func(t *testing.T, attempt uuid.UUID) (time.Time, string) {
		t.Helper()
		var observed time.Time
		var authority string
		must(t, pool.QueryRow(t.Context(), `SELECT profile_verified_at,
			(to_jsonb(a)-'profile_verified_at')::text FROM eval_holdout_attempts a WHERE id=$1`, attempt).
			Scan(&observed, &authority))
		return observed, authority
	}

	t.Run("same bound profile refresh", func(t *testing.T) {
		ctx := t.Context()
		p, e, id, _ := newBound(t)
		refresh := func() {
			t.Helper()
			before, authority := snapshot(t, p.AttemptID)
			e.ObservedAt = dbNow(t)
			got, err := svc.BindHoldoutPod(ctx, p.AttemptID, p.Revision, e)
			must(t, err)
			observed, after := snapshot(t, p.AttemptID)
			if !reflect.DeepEqual(got, p) || authority != after || !observed.Equal(e.ObservedAt) || !observed.After(before) {
				t.Fatal("refresh did not advance only the observation")
			}
		}
		// The initial observation can age before claim, without granting release.
		exec(t, `UPDATE eval_holdout_attempts SET created_at=clock_timestamp()-interval '1 minute',
			profile_verified_at=clock_timestamp()-interval '31 seconds' WHERE id=$1`, p.AttemptID)
		refresh()
		claim, err := svc.ClaimHoldout(ctx, id)
		must(t, err)
		id.ClaimGeneration = claim.ClaimGeneration
		exec(t, `UPDATE eval_holdout_attempts SET profile_verified_at=clock_timestamp()-interval '31 seconds' WHERE id=$1`, p.AttemptID)
		plain, err := svc.ReleaseHoldoutBundle(ctx, id, box)
		want(t, err, ErrStateConflict)
		if plain != nil {
			t.Fatal("expired evidence returned plaintext")
		}
		exec(t, `UPDATE instance_intake_pause SET active=true,since=clock_timestamp() WHERE id`)
		t.Cleanup(func() {
			execHoldoutPlacement(t, context.Background(), pool, `UPDATE instance_intake_pause SET active=false,since=NULL WHERE id`)
		})
		refresh()
		plain, err = svc.ReleaseHoldoutBundle(ctx, id, box)
		must(t, err)
		if !bytes.Equal(plain, []byte(manifest)) {
			t.Fatal("refreshed custody returned a different bundle")
		}
		refresh()
		_, err = svc.ReleaseHoldoutBundle(ctx, id, box)
		want(t, err, ErrStateConflict)
		must(t, svc.ReserveHoldoutLaunch(ctx, id))
		refresh()
		want(t, svc.ReserveHoldoutLaunch(ctx, id), ErrStateConflict)
	})

	t.Run("proactive refresh after acquisition", func(t *testing.T) {
		ctx := t.Context()
		p, e, id, _ := newBound(t)
		claim, err := svc.ClaimHoldout(ctx, id)
		must(t, err)
		id.ClaimGeneration = claim.ClaimGeneration
		exec(t, `UPDATE eval_holdout_attempts SET created_at=clock_timestamp()-interval '2 minutes',
			profile_verified_at=clock_timestamp()-interval '60 seconds' WHERE id=$1`, p.AttemptID)
		e.ObservedAt = dbNow(t)
		_, err = svc.BindHoldoutPod(ctx, p.AttemptID, p.Revision, e)
		must(t, err)
		plain, err := svc.ReleaseHoldoutBundle(ctx, id, box)
		must(t, err)
		if !bytes.Equal(plain, []byte(manifest)) {
			t.Fatal("first release returned the wrong bundle")
		}
		must(t, svc.ReserveHoldoutLaunch(ctx, id))
		exec(t, `UPDATE eval_holdout_attempts SET profile_verified_at=clock_timestamp()-interval '60 seconds'
			WHERE id=$1`, p.AttemptID)
		exitCode := int32(1)
		must(t, svc.FinishHoldoutVerification(ctx, id, HoldoutVerificationResult{
			Verdict: "red", ElapsedMS: 1,
			Evidence: &HoldoutVerificationEvidence{BuildSucceeded: true, ExitCode: &exitCode, DeclaredCase: "failed"},
		}))
	})

	t.Run("bound refresh refuses invalid evidence", func(t *testing.T) {
		p, evidence, _, _ := newBound(t)
		ctx := t.Context()
		// Keep one old observation eligible for a strictly newer but expired
		// submission. All refusals must leave the exact durable rows intact.
		exec(t, `UPDATE eval_holdout_attempts SET created_at=clock_timestamp()-interval '1 minute',
			profile_verified_at=clock_timestamp()-interval '45 seconds' WHERE id=$1`, p.AttemptID)
		before, authority := snapshot(t, p.AttemptID)
		now := dbNow(t)
		for _, tc := range []struct {
			name string
			edit func(*HoldoutProfileEvidence)
			want error
		}{
			{"pod", func(e *HoldoutProfileEvidence) { e.PodUID = uuid.NewString() }, ErrStateConflict},
			{"node", func(e *HoldoutProfileEvidence) { e.NodeName = "other-node" }, ErrStateConflict},
			{"image", func(e *HoldoutProfileEvidence) { e.ImageDigest = "sha256:" + strings.Repeat("f", 64) }, ErrStateConflict},
			{"local image ID", func(e *HoldoutProfileEvidence) { e.LocalImageID = "" }, ErrInvalidRequest},
			{"limits", func(e *HoldoutProfileEvidence) { e.PIDs++ }, ErrInvalidRequest},
			{"duplicate", func(e *HoldoutProfileEvidence) { e.ObservedAt = before }, ErrStateConflict},
			{"older", func(e *HoldoutProfileEvidence) { e.ObservedAt = before.Add(-time.Second) }, ErrStateConflict},
			{"predates attempt", func(e *HoldoutProfileEvidence) { e.ObservedAt = now.Add(-2 * time.Minute) }, ErrStateConflict},
			{"stale but newer", func(e *HoldoutProfileEvidence) { e.ObservedAt = now.Add(-30 * time.Second) }, ErrStateConflict},
			{"future", func(e *HoldoutProfileEvidence) { e.ObservedAt = now.Add(time.Minute) }, ErrStateConflict},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := evidence
				e.ObservedAt = now
				tc.edit(&e)
				got, err := svc.BindHoldoutPod(t.Context(), p.AttemptID, p.Revision, e)
				want(t, err, tc.want)
				if got != (HoldoutProvision{}) {
					t.Fatal("rejected refresh returned provision coordinates")
				}
			})
		}
		evidence.ObservedAt = now
		_, err := svc.BindHoldoutPod(ctx, p.AttemptID, p.Revision-1, evidence)
		want(t, err, ErrRevisionConflict)
		after, unchanged := snapshot(t, p.AttemptID)
		if !after.Equal(before) || authority != unchanged {
			t.Fatal("rejected evidence changed durable custody")
		}
	})

	t.Run("bound refresh checks live policy", func(t *testing.T) {
		p, e, _, evalID := newBound(t)
		for _, tc := range []struct {
			name, sql string
			args      []any
			want      error
		}{
			{"disabled", `UPDATE app_settings SET value='false' WHERE key=$1`, []any{HoldoutsEnabledKey}, ErrHoldoutDisabled},
			{"image denied", `DELETE FROM eval_holdout_images WHERE digest=$1`, []any{image}, ErrHoldoutImageDenied},
			{"instance generation", `UPDATE eval_holdout_attempts SET instance_generation=instance_generation+1 WHERE id=$1`, []any{p.AttemptID}, ErrAdmissionChanged},
			{"image generation", `UPDATE eval_holdout_attempts SET image_generation=image_generation+1 WHERE id=$1`, []any{p.AttemptID}, ErrAdmissionChanged},
			{"stale attachment", `INSERT INTO eval_holdouts (eval_id,version,bundle_digest,image_digest,base_sha,ciphertext)
				SELECT eval_id,version+1,bundle_digest,image_digest,base_sha,ciphertext FROM eval_holdouts WHERE eval_id=$1`, []any{evalID}, ErrAdmissionChanged},
			{"missing ciphertext", `UPDATE eval_holdouts SET ciphertext=NULL WHERE eval_id=$1`, []any{evalID}, ErrAdmissionChanged},
			{"base mismatch", `UPDATE eval_holdouts SET base_sha=$2 WHERE eval_id=$1`, []any{evalID, strings.Repeat("b", 40)}, ErrAdmissionChanged},
			{"run used", `UPDATE runs SET claim_generation=1 WHERE id=$1`, []any{*p.RunID}, ErrStateConflict},
			{"expired", `UPDATE eval_holdout_attempts SET deadline_at=clock_timestamp()-interval '1 second' WHERE id=$1`, []any{p.AttemptID}, ErrStateConflict},
			{"revoked", `UPDATE eval_holdout_attempts SET state='revoked' WHERE id=$1`, []any{p.AttemptID}, ErrStateConflict},
			{"deleting", `UPDATE eval_holdout_attempts SET delete_requested=true WHERE id=$1`, []any{p.AttemptID}, ErrHoldoutTeardown},
			{"missing join", `UPDATE eval_holdout_attempts SET join_token_hash=NULL WHERE id=$1`, []any{p.AttemptID}, ErrStateConflict},
			{"stopping", `UPDATE eval_holdout_provisions SET stopping=true WHERE attempt_id=$1`, []any{p.AttemptID}, ErrStateConflict},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx := t.Context()
				tx, err := pool.Begin(ctx)
				must(t, err)
				defer func() { _ = tx.Rollback(ctx) }()
				_, err = tx.Exec(ctx, tc.sql, tc.args...)
				must(t, err)
				e := e
				must(t, tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&e.ObservedAt))
				_, err = New(tx, nil, nil).BindHoldoutPod(ctx, p.AttemptID, p.Revision, e)
				want(t, err, tc.want)
			})
		}
	})

	t.Run("bound refresh refuses reverse lock contention", func(t *testing.T) {
		p, e, _, _ := newBound(t)
		for _, tc := range []struct {
			sql string
			id  uuid.UUID
		}{
			{`SELECT id FROM users WHERE id=$1 FOR UPDATE`, owner},
			{`SELECT id FROM forge_connections WHERE id=$1 FOR UPDATE`, conn},
			{`SELECT id FROM repos WHERE id=$1 FOR UPDATE`, repo},
			{`SELECT id FROM runs WHERE id=$1 FOR UPDATE`, *p.RunID},
			{`SELECT attempt_id FROM eval_holdout_provisions WHERE attempt_id=$1 FOR UPDATE`, p.AttemptID},
		} {
			func() {
				ctx := t.Context()
				tx, err := pool.Begin(ctx)
				must(t, err)
				defer func() { _ = tx.Rollback(ctx) }()
				var locked uuid.UUID
				must(t, tx.QueryRow(ctx, tc.sql, tc.id).Scan(&locked))
				e.ObservedAt = dbNow(t)
				_, err = svc.BindHoldoutPod(ctx, p.AttemptID, p.Revision, e)
				if !errors.Is(err, ErrHoldoutPlacementBusy) {
					t.Fatalf("lock %q: error=%v, want %v", tc.sql, err, ErrHoldoutPlacementBusy)
				}
			}()
		}
	})

	t.Run("bound refresh and stop commit orders", func(t *testing.T) {
		ctx := t.Context()
		p, e, id, _ := newBound(t)
		refreshTx, err := pool.Begin(ctx)
		must(t, err)
		defer func() { _ = refreshTx.Rollback(ctx) }()
		e.ObservedAt = dbNow(t)
		_, err = New(refreshTx, nil, nil).BindHoldoutPod(ctx, p.AttemptID, p.Revision, e)
		must(t, err)
		_, err = svc.StopHoldoutProvision(ctx, p.AttemptID, p.Revision)
		want(t, err, ErrHoldoutPlacementBusy)
		must(t, refreshTx.Commit(ctx))
		p, err = svc.StopHoldoutProvision(ctx, p.AttemptID, p.Revision)
		must(t, err)
		e.ObservedAt = dbNow(t)
		_, err = svc.BindHoldoutPod(ctx, p.AttemptID, p.Revision, e)
		want(t, err, ErrStateConflict)
		_, err = svc.ClaimHoldout(ctx, id)
		want(t, err, ErrStateConflict)
	})

	t.Run("concurrent bound refresh accepts observation once", func(t *testing.T) {
		p, e, _, _ := newBound(t)
		e.ObservedAt = dbNow(t)
		out := make(chan error, 2)
		for range 2 {
			go func() {
				_, err := svc.BindHoldoutPod(t.Context(), p.AttemptID, p.Revision, e)
				out <- err
			}()
		}
		first, second := <-out, <-out
		if first == nil {
			want(t, second, ErrStateConflict)
		} else {
			want(t, first, ErrStateConflict)
			want(t, second, nil)
		}
	})

	t.Run("waiting bound refresh preserves committed launch", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		p, e, id, _ := newBound(t)
		claim, err := svc.ClaimHoldout(ctx, id)
		must(t, err)
		id.ClaimGeneration = claim.ClaimGeneration
		_, err = svc.ReleaseHoldoutBundle(ctx, id, box)
		must(t, err)
		launchTx, err := pool.Begin(ctx)
		must(t, err)
		defer func() { _ = launchTx.Rollback(context.Background()) }()
		must(t, New(launchTx, nil, nil).ReserveHoldoutLaunch(ctx, id))
		var launchedAuthority string
		must(t, launchTx.QueryRow(ctx, `SELECT (to_jsonb(a)-'profile_verified_at')::text
			FROM eval_holdout_attempts a WHERE id=$1`, p.AttemptID).Scan(&launchedAuthority))

		refreshConn, err := pool.Acquire(ctx)
		must(t, err)
		defer refreshConn.Release()
		launchPID, refreshPID := launchTx.Conn().PgConn().PID(), refreshConn.Conn().PgConn().PID()
		e.ObservedAt = dbNow(t)
		done := make(chan error, 1)
		go func() {
			_, err := New(refreshConn, nil, nil).BindHoldoutPod(ctx, p.AttemptID, p.Revision, e)
			done <- err
		}()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			var blocked bool
			err = pool.QueryRow(ctx, `SELECT $1::int = ANY(pg_blocking_pids($2::int))`, launchPID, refreshPID).Scan(&blocked)
			if err != nil {
				cancel()
				refreshErr := <-done
				t.Fatalf("waiting for refresh: %v (refresh returned %v)", err, refreshErr)
			}
			if blocked {
				break
			}
			select {
			case err := <-done:
				t.Fatalf("refresh finished before launch commit: %v", err)
			case <-ticker.C:
			case <-ctx.Done():
			}
		}
		commitErr := launchTx.Commit(ctx)
		refreshErr := <-done
		must(t, commitErr)
		must(t, refreshErr)
		observed, authority := snapshot(t, p.AttemptID)
		if !observed.Equal(e.ObservedAt) || authority != launchedAuthority {
			t.Fatal("refresh changed the committed launch or failed to store the observation")
		}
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
