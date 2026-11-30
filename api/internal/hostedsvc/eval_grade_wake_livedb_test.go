package hostedsvc

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

func TestEvalGradeHibernationWakeLiveDB(t *testing.T) {
	t.Run("native", func(t *testing.T) { testEvalGradeHibernationWake(t, false) })
	t.Run("provider", func(t *testing.T) { testEvalGradeHibernationWake(t, true) })
}

func testEvalGradeHibernationWake(t *testing.T, provider bool) {
	e := newWakeEnv(t, false)
	trialCaps := []string{capability.EvalTrialV1}
	gradeCaps := []string{capability.EvalTrialV1, capability.EvalGradeV1}
	if provider {
		trialCaps = append(trialCaps, capability.EvalGradeV1, capability.EvalGradeProviderV1, capability.ClaudeProviderV1)
		gradeCaps = append(gradeCaps, capability.EvalGradeProviderV1, capability.ClaudeProviderV1, capability.ClaudeProviderJudgeV1)
	}
	old := e.sleeper(nil, trialCaps, 2*time.Hour)
	run := e.queuedRun()
	e.exec(`UPDATE runs SET kind='eval_grade', issue_iid=NULL, branch=NULL,
		harness='claude', report_only=true WHERE id=$1`, run)
	if provider {
		e.exec(`UPDATE runs SET model_provider_id=$2, model_provider_revision=1, model_provider_key_mode='user_key',
			model_provider_key_secret_id=$3, model_provider_key_rev=1 WHERE id=$1`, run, uuid.New(), uuid.New())
	}

	checkDemand := func(want uuid.UUID) {
		t.Helper()
		now := time.Now()
		rows, err := e.q.ListHibernationWakeDemand(e.ctx, store.ListHibernationWakeDemandParams{
			CrossCheckEvaluatedAt:    pgconv.Time(now),
			CrossCheckAffinityCutoff: pgconv.Time(now.Add(-2 * time.Minute)),
			CodexCuratedModels:       workersvc.CodexCuratedModels(),
			AffinityCutoff:           pgconv.Time(now.Add(-2 * time.Hour)),
			HeartbeatCutoff:          pgconv.Time(now.Add(-45 * time.Second)),
			DockerRepoAllowlist:      []uuid.UUID{},
			EphemeralLease:           workersvc.LeaseInterval(0),
			BackgroundGraceCutoff:    pgconv.Time(now.Add(-15 * time.Minute)),
			MaxRows:                  1000,
		})
		if err != nil {
			t.Fatal(err)
		}
		got := uuid.Nil
		for _, row := range rows {
			if row.RunID == run {
				got = row.WorkerID
				break
			}
		}
		if got != want {
			t.Fatalf("grade wake candidate=%s, want %s", got, want)
		}
	}
	checkDemand(uuid.Nil)
	if got, err := e.svc.DemandWake(e.ctx, run, old); err != nil || got != workersvc.DemandWakeNone {
		t.Fatalf("direct demand for trial-only sleeper=%v, %v, want no wake", got, err)
	}

	grader := e.sleeper(nil, gradeCaps, time.Hour)
	checkDemand(grader) // Skip the older trial-only sleeper.
	e.exec(`UPDATE workers SET status='online', last_heartbeat_at=now(), hibernation_state='none',
		hibernation_op_id=NULL, hibernated_at=NULL WHERE id=$1`, old)
	checkDemand(grader) // An online trial worker cannot serve this grade.
	e.exec("UPDATE workers SET protocol_capabilities=$2 WHERE id=$1", old, gradeCaps)
	checkDemand(uuid.Nil)
	e.exec("UPDATE workers SET protocol_capabilities=$2 WHERE id=$1", old, trialCaps)

	e.wake()
	wake, err := e.q.GetHibernationWake(e.ctx, run)
	if err != nil || wake.WorkerID != grader || e.state(grader) != "waking" {
		t.Fatalf("wake pass recorded worker=%s, err=%v, want waking grader %s", wake.WorkerID, err, grader)
	}

	checkWake := func(want bool) {
		t.Helper()
		pending, err := e.q.WorkerHasPendingWakeDemand(e.ctx, grader)
		if err != nil || pending != want {
			t.Errorf("grader pending wake demand=%t, err=%v, want %t", pending, err, want)
		}
		waking, err := e.q.RunHasWakingHibernationWake(e.ctx, run)
		if err != nil || waking != want {
			t.Errorf("run has waking grader=%t, err=%v, want %t", waking, err, want)
		}
		suppressed, err := e.prov.wakeSuppressesProvision(e.ctx, e.q, run, 0)
		if err != nil || suppressed != want {
			t.Errorf("grade provisioning suppressed=%t, err=%v, want %t", suppressed, err, want)
		}
		stale, err := e.q.ListStaleHibernationWakes(e.ctx, 1000)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, row := range stale {
			found = found || (row.RunID == run && row.WorkerID == grader)
		}
		if found == want {
			t.Errorf("grader wake listed as stale=%t, want %t", found, !want)
		}
	}

	replacement := e.sleeper(nil, gradeCaps, time.Hour)
	checkWake(true)
	checkDemand(uuid.Nil) // The capable recorded wake excludes demand for the replacement.

	e.exec("UPDATE workers SET protocol_capabilities=$2 WHERE id=$1", grader, trialCaps)
	checkWake(false)
	// Query demand before reconciliation so the stale-row anti-join is exercised.
	checkDemand(replacement)
	e.wake()
	wake, err = e.q.GetHibernationWake(e.ctx, run)
	if err != nil || wake.WorkerID != replacement || e.state(replacement) != "waking" {
		t.Fatalf("wake pass after downgrade recorded worker=%s, err=%v, want waking replacement %s", wake.WorkerID, err, replacement)
	}
}
