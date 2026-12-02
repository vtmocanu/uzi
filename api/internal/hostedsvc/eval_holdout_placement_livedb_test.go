package hostedsvc

import (
	"testing"
	"time"
)

func TestEvalHoldoutRefusesOrdinaryHostedPlacementLiveDB(t *testing.T) {
	e := newWakeEnv(t, true)
	worker := e.sleeper(nil, []string{"eval_holdout_v1"}, time.Hour)
	run := e.queuedRun()
	e.exec("UPDATE runs SET kind='eval_holdout', issue_iid=NULL, branch=NULL, report_only=true WHERE id=$1", run)
	if got := e.wake(); got != 0 {
		t.Fatalf("holdout woke %d warm workers", got)
	}
	if got := e.state(worker); got != "hibernated" {
		t.Fatalf("worker state after holdout wake pass = %q", got)
	}
	if got := e.wakeRows(); got != 0 {
		t.Fatalf("holdout created %d wake leases", got)
	}
	if got := e.provision(); got != 0 {
		t.Fatalf("holdout provisioned %d ordinary ephemeral workers", got)
	}
	if got := e.ephemeralWorkers(); got != 0 {
		t.Fatalf("holdout left %d ordinary ephemeral workers", got)
	}
}
