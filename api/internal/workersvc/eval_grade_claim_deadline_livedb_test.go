package workersvc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestEvalGradeClaimDeadlineDuringForgeCooldownLockLiveDB(t *testing.T) {
	e := setupInterlockLiveDB(t)
	caps := []string{capability.EvalGradeV1, capability.ForgeAPISuccessV1}
	worker := e.seedWorker(t, caps)
	e.exec(t, "UPDATE workers SET snapshot_register_nonce=$2 WHERE id=$1", worker, uuid.NewString())
	e.exec(t, "UPDATE forge_connections SET forge_type='github', base_url='https://github.com' WHERE user_id=$1", e.userID)
	e.exec(t, "UPDATE repos SET web_url='https://github.com/g/interlock' WHERE id=$1", e.repoID)

	const gitOrigin, apiOrigin = "https://github.com", "https://api.github.com"
	for _, origin := range []string{gitOrigin, apiOrigin} {
		e.exec(t, `INSERT INTO forge_origin_cooldowns (user_id, worker_id, origin, cooled_until, last_reason, observed_at)
			VALUES ($1,$2,$3,now()-interval '1 minute','transient_clone_fetch_exhausted',now())`,
			e.userID, worker, origin)
	}

	grade := uuid.New()
	e.exec(t, `WITH eval AS (
		INSERT INTO evals (owner_user_id, repo_id, idempotency_key, issue_iid, issue_title, issue_body,
			issue_digest, base_sha, max_trials, admission_summary, status, confirmed_at)
		VALUES ($1,$2,'claim-deadline',1,'fixture','',repeat('b',64),repeat('a',40),1,'{}','grading',now())
		RETURNING id, base_sha
	), candidate AS (
		INSERT INTO eval_candidates (eval_id, label, harness, model, effort, trials)
		SELECT id,'a','claude','haiku','medium',1 FROM eval RETURNING id, eval_id
	), trial AS (
		INSERT INTO eval_trials (eval_id, candidate_id, ordinal, base_sha, status, finished_at)
		SELECT e.id,c.id,1,e.base_sha,'completed',now() FROM eval e JOIN candidate c ON c.eval_id=e.id
		RETURNING id, eval_id
	), grade_run AS (
		INSERT INTO runs (id, user_id, repo_id, kind, issue_title, issue_description, status, report_only, harness)
		VALUES ($3,$1,$2,'eval_grade','Eval grade','','queued',true,'claude') RETURNING id
	)
	INSERT INTO eval_gradings (eval_id, trial_id, reviewer, run_id, deadline_at)
	SELECT t.eval_id,t.id,'lead',r.id,clock_timestamp()+interval '15 minutes' FROM trial t CROSS JOIN grade_run r`,
		e.userID, e.repoID, grade)
	// Remove the grading's RESTRICT reference before the shared fixture deletes runs.
	t.Cleanup(func() { e.exec(t, "DELETE FROM eval_gradings WHERE run_id=$1", grade) })

	ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
	defer cancel()
	holder, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	var lockedOrigin string
	if err := holder.QueryRow(ctx, `SELECT origin FROM forge_origin_cooldowns
		WHERE user_id=$1 AND worker_id=$2 AND origin=$3 FOR UPDATE`, e.userID, worker, apiOrigin).Scan(&lockedOrigin); err != nil {
		t.Fatal(err)
	}
	claimant, err := e.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer claimant.Release()
	holderPID, claimantPID := holder.Conn().PgConn().PID(), claimant.Conn().PgConn().PID()
	params := e.claimParams(worker, caps, true)

	var deadline time.Time
	if err := claimant.QueryRow(ctx, `UPDATE eval_gradings SET deadline_at=clock_timestamp()+interval '3 seconds'
		WHERE run_id=$1 RETURNING deadline_at`, grade).Scan(&deadline); err != nil {
		t.Fatal(err)
	}
	claimCtx, cancelClaim := context.WithCancel(ctx)
	claimResult := make(chan error, 1)
	claimDone := make(chan struct{})
	go func() {
		defer close(claimDone)
		_, err := store.New(claimant).ClaimRun(claimCtx, params)
		claimResult <- err
	}()
	defer func() {
		cancelClaim()
		<-claimDone
	}()

	// The holder locks only the API cooldown row. Release after PostgreSQL confirms
	// the claim is waiting on that holder and its own clock has crossed the deadline.
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		var blockedPastDeadline bool
		if err := holder.QueryRow(ctx, `SELECT $1::int=ANY(pg_blocking_pids($2::int))
			AND clock_timestamp() >= $3::timestamptz`, holderPID, claimantPID, deadline).Scan(&blockedPastDeadline); err != nil {
			t.Fatal(err)
		}
		if blockedPastDeadline {
			break
		}
		select {
		case err := <-claimResult:
			t.Fatalf("grade claim returned before waiting through the deadline: %v", err)
		case <-ctx.Done():
			t.Fatalf("grade claim did not wait on the API cooldown through the deadline: %v", ctx.Err())
		case <-poll.C:
		}
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-claimResult; !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("expired grade ClaimRun error = %v, want ErrNoRows", err)
	}

	var status string
	var generation int64
	var unassigned, unstamped bool
	if err := e.pool.QueryRow(ctx, `SELECT r.status, r.claim_generation, r.worker_id IS NULL,
		g.claiming_registration_nonce IS NULL FROM runs r JOIN eval_gradings g ON g.run_id=r.id
		WHERE r.id=$1`, grade).Scan(&status, &generation, &unassigned, &unstamped); err != nil {
		t.Fatal(err)
	}
	if status != "queued" || generation != 0 || !unassigned || !unstamped {
		t.Errorf("expired grade: status=%s generation=%d unassigned=%t nonce_unset=%t, want queued at generation zero with no worker or nonce",
			status, generation, unassigned, unstamped)
	}
	for _, origin := range []string{gitOrigin, apiOrigin} {
		if c := e.originCooldown(t, worker, origin); c.ReservationRunID.Valid {
			t.Errorf("expired grade left %s reserved by %v", origin, c.ReservationRunID)
		}
	}

	sibling := uuid.New()
	e.exec(t, `INSERT INTO runs (id, user_id, repo_id, kind, issue_iid, issue_title, issue_description, status)
		VALUES ($1,$2,$3,'issue',2,'Sibling','','queued')`, sibling, e.userID, e.repoID)
	run, err := e.q.ClaimRun(ctx, params)
	if err != nil || run.ID != sibling || run.ClaimGeneration != 1 {
		t.Fatalf("same-origin sibling claim: run=%s generation=%d error=%v, want %s at generation one",
			run.ID, run.ClaimGeneration, err, sibling)
	}
	for _, origin := range []string{gitOrigin, apiOrigin} {
		if c := e.originCooldown(t, worker, origin); !c.ReservationRunID.Valid || c.ReservationRunID.Bytes != sibling {
			t.Errorf("sibling did not reserve %s: reservation owner=%v", origin, c.ReservationRunID)
		}
	}
}
