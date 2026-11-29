package hostedsvc

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestEvalTrialReplacesLegacyBoundWorkerLiveDB(t *testing.T) {
	testEvalReplacesLegacyBoundWorker(t, "eval_trial", "eval_trial_v1")
}

func TestEvalGradeReplacesLegacyBoundWorkerLiveDB(t *testing.T) {
	testEvalReplacesLegacyBoundWorker(t, "eval_grade", "eval_grade_v1")
}

func testEvalReplacesLegacyBoundWorker(t *testing.T, kind, capability string) {
	t.Helper()
	e := newWakeEnv(t, true)
	run := e.queuedRun()
	e.exec("UPDATE runs SET kind=$2, issue_iid=NULL, branch=NULL, harness='claude', report_only=true WHERE id=$1", run, kind)
	if kind == "eval_grade" {
		e.exec(`WITH parent AS (
			INSERT INTO evals (owner_user_id, repo_id, idempotency_key, issue_iid, issue_title, issue_body,
				issue_digest, base_sha, max_trials, admission_summary, status, confirmed_at)
			SELECT user_id,repo_id,'reap-grade',1,'fixture','',repeat('b',64),repeat('a',40),1,'{}','grading',now()
			FROM runs WHERE id=$1 RETURNING id,base_sha
		), candidate AS (
			INSERT INTO eval_candidates (eval_id,label,harness,model,effort,trials)
			SELECT id,'a','claude','haiku','medium',1 FROM parent RETURNING id,eval_id
		), trial AS (
			INSERT INTO eval_trials (eval_id,candidate_id,ordinal,base_sha,status,finished_at)
			SELECT p.id,c.id,1,p.base_sha,'completed',now() FROM parent p JOIN candidate c ON c.eval_id=p.id
			RETURNING id,eval_id
		)
		INSERT INTO eval_gradings (eval_id,trial_id,reviewer,run_id,deadline_at)
		SELECT eval_id,id,'lead',$1,clock_timestamp()+interval '15 minutes' FROM trial`, run)
		t.Cleanup(func() { e.exec("DELETE FROM eval_gradings WHERE run_id=$1", run) })
	}
	if got := e.provision(); got != 1 {
		t.Fatalf("initial provision = %d, want 1", got)
	}

	boundWorker := func() uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := e.pool.QueryRow(e.ctx, "SELECT id FROM workers WHERE ephemeral AND ephemeral_run_id=$1", run).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	tryClaim := func(worker uuid.UUID, caps []string) (store.Run, error) {
		now := time.Now()
		return e.q.ClaimRun(e.ctx, store.ClaimRunParams{
			UserID: e.user, WorkerID: pgconv.UUID(worker),
			IsEphemeral: true, EphemeralRunID: pgconv.UUID(run), WorkerProtocolCaps: caps,
			AffinityCutoff: pgconv.Time(now.Add(-2 * time.Hour)), SpreadCutoff: pgconv.Time(now.Add(-time.Minute)),
			HeartbeatCutoff: pgconv.Time(now.Add(-time.Minute)),
		})
	}

	legacy := boundWorker()
	if _, err := e.prov.ReapPass(e.ctx); err != nil {
		t.Fatalf("reap before registration: %v", err)
	}
	if got := boundWorker(); got != legacy {
		t.Fatalf("unregistered worker changed: got %s, want %s", got, legacy)
	}
	e.exec("UPDATE workers SET status='online', online_since=now(), last_heartbeat_at=now() WHERE id=$1", legacy)
	if _, err := tryClaim(legacy, []string{}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("legacy bound worker claim = %v, want no rows", err)
	}
	if _, err := e.prov.ReapPass(e.ctx); err != nil {
		t.Fatalf("reap legacy worker: %v", err)
	}
	if got := e.provision(); got != 1 {
		t.Fatalf("replacement provision = %d, want 1", got)
	}
	replacement := boundWorker()
	if replacement == legacy {
		t.Fatal("replacement reused legacy worker identity")
	}
	caps := []string{capability}
	e.exec("UPDATE workers SET status='online', online_since=now(), last_heartbeat_at=now(), protocol_capabilities=$2, snapshot_register_nonce='eval-fixture' WHERE id=$1", replacement, caps)
	if _, err := e.prov.ReapPass(e.ctx); err != nil {
		t.Fatalf("reap with capable worker: %v", err)
	}
	if got := boundWorker(); got != replacement {
		t.Fatalf("capable worker replaced: got %s, want %s", got, replacement)
	}
	if claimed, err := tryClaim(replacement, caps); err != nil || claimed.ID != run {
		t.Fatalf("capable replacement claim = %s, %v, want %s", claimed.ID, err, run)
	}
}
