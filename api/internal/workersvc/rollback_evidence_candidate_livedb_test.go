//go:build rollbackevidence

package workersvc

// rollback_evidence_candidate_livedb_test.go is the CANDIDATE half of the PRD #4540 M2 R14 image-only
// rollback evidence: it seeds the database the old-image harness (rollback_evidence_livedb_test.go, whose
// header documents the exact command sequence) runs against, and verifies the outcome afterwards. It is
// never copied into an old export, so it may use any candidate helper.

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/google/uuid"
)

// TestRollbackEvidenceSeedLiveDB claims real operator_key-bound runs of every lane through the CANDIDATE's
// claim path (a granted recipient: each is delivered the organization key and left claimed, exactly the
// rows an older image would be handed in a rolling upgrade), queues two more for the older image's own
// public claim path, and writes their ids. It then ends the process: the fixtures' cleanups would delete
// these rows, and the older image needs them.
func TestRollbackEvidenceSeedLiveDB(t *testing.T) {
	idsPath := os.Getenv("UZI_ROLLBACK_EVIDENCE_IDS")
	if idsPath == "" || os.Getenv("UZI_ROLLBACK_EVIDENCE_SEED") != "1" {
		// The seeder ends the process: it runs only when asked for explicitly, never as part of a broader
		// tagged run (which it would otherwise end before the verifier ran).
		t.Skip("UZI_ROLLBACK_EVIDENCE_IDS and UZI_ROLLBACK_EVIDENCE_SEED=1 not set; see the command sequence in rollback_evidence_livedb_test.go")
	}
	var ids rollbackEvidenceIDs
	add := func(lane, kind string, run, worker, user uuid.UUID) {
		ids.Runs = append(ids.Runs, rollbackEvidenceRun{Lane: lane, Kind: kind, RunID: run.String(), WorkerID: worker.String(), UserID: user.String()})
	}
	delivered := func(kind string, want uuid.UUID, p *ClaimPayload, err error) {
		t.Helper()
		if err != nil || p == nil || p.RunID != want.String() || p.Secrets.Provider == nil || p.Secrets.Provider.KeyMode != providerKeyModeOperator {
			t.Fatalf("the candidate's claim of the %s run = (delivered=%t, %v), want the organization binding delivered", kind, p != nil, err)
		}
	}

	f := newOpClaim(t)
	f.d.grant()
	issue := f.issue(t)
	p, err := f.claim(t)
	delivered("issue", issue, p, err)
	add("finish", "issue", issue, f.workerID, f.userID)
	task := f.taskRun(t)
	p, err = f.claim(t)
	delivered("task", task, p, err)
	add("finish", "task", task, f.workerID, f.userID)
	chat := f.chatRun(t)
	cp, err := f.claimChat(t)
	if err != nil || cp == nil || cp.RunID != chat.String() || cp.Secrets.Provider == nil {
		t.Fatalf("the candidate's claim of the chat = (delivered=%t, %v)", cp != nil, err)
	}
	add("finish", "chat", chat, f.workerID, f.userID)

	pj := newPJFix(t)
	jd := newOpDef(t, pj.env, pj.userID)
	jd.grant()
	judge := pj.createdJudge()
	jd.bindRun(judge.ID)
	p, err = pj.svc.Claim(pj.env.ctx, pj.worker(), nil)
	delivered("judge", judge.ID, p, err)
	add("finish", "judge", judge.ID, pj.workerID, pj.userID)

	pjob := newPJobFix(t)
	jod := newOpDef(t, pjob.env, pjob.userID)
	jod.grant()
	job := pjob.mustCreate()
	jod.bindRun(job.ID)
	jw := pjob.jobWorker(pjobWorkerCaps...)
	p, err = pjob.claim(jw)
	delivered("job", job.ID, p, err)
	add("finish", "job", job.ID, jw.ID, pjob.userID)

	// Queued runs for the older image's own claim path (its claim SQL on the M2 schema, its assembly's
	// refusal, its finisher), each in its own fixture so the claim can only pick that run.
	qi := newOpClaim(t)
	qi.d.grant()
	add("claim", "issue", qi.issue(t), qi.workerID, qi.userID)
	qc := newOpClaim(t)
	qc.d.grant()
	add("claim", "chat", qc.chatRun(t), qc.workerID, qc.userID)

	raw, err := json.MarshalIndent(ids, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(idsPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("SEEDED %d operator_key-bound runs into %s\n", len(ids.Runs), idsPath)
	// syscall.Exit, not os.Exit: the testing package panics on os.Exit(0) during a test, and the fixtures'
	// cleanups (which run on every normal return) must not delete the seeded rows.
	syscall.Exit(0)
}

// TestRollbackEvidenceVerifyLiveDB checks one old image's recorded outcomes against the database and then
// runs the re-upgrade survival checks of the current code over the rows that image left.
func TestRollbackEvidenceVerifyLiveDB(t *testing.T) {
	outPath, idsPath := os.Getenv("UZI_ROLLBACK_EVIDENCE_OUT"), os.Getenv("UZI_ROLLBACK_EVIDENCE_IDS")
	if outPath == "" || idsPath == "" {
		t.Skip("UZI_ROLLBACK_EVIDENCE_OUT and UZI_ROLLBACK_EVIDENCE_IDS not set; see the command sequence in rollback_evidence_livedb_test.go")
	}
	var ids rollbackEvidenceIDs
	var res rollbackEvidenceResult
	for path, into := range map[string]any{idsPath: &ids, outPath: &res} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, into); err != nil {
			t.Fatal(err)
		}
	}
	if len(res.Rows) != len(ids.Runs) || len(ids.Runs) == 0 {
		t.Fatalf("the old image recorded %d rows for %d seeded runs", len(res.Rows), len(ids.Runs))
	}
	if res.Image == "" {
		t.Fatal("the result file names no image (UZI_ROLLBACK_EVIDENCE_IMAGE was unset)")
	}
	seeded := make(map[string]bool, len(ids.Runs))
	for _, r := range ids.Runs {
		seeded[r.RunID] = true
	}
	for _, row := range res.Rows {
		if !seeded[row.RunID] {
			t.Fatalf("the result file records run %s, which this seed did not create", row.RunID)
		}
		delete(seeded, row.RunID)
	}
	if len(seeded) != 0 {
		t.Fatalf("the result file misses %d seeded runs", len(seeded))
	}
	env := setupCodexLiveDB(t)
	svc := New(env.q, env.box, testParams())
	svc.SetTxBeginner(env.pool)
	var runs []residueRun
	for _, row := range res.Rows {
		wantBranch := "parked:provider_binding_stale"
		if row.Kind == "judge" || row.Kind == "job" {
			wantBranch = "failed:credential_unavailable/provider_binding_stale"
		}
		if row.Branch != wantBranch || row.Delivered || row.CallError != "" || !row.BindingPreserved || row.VendorWritten {
			t.Errorf("image %s, %s run %s (%s lane): branch=%s delivered=%t error=%q binding preserved=%t vendor written=%t; want %s with no delivery",
				res.Image, row.Kind, row.RunID, row.Lane, row.Branch, row.Delivered, row.CallError, row.BindingPreserved, row.VendorWritten, wantBranch)
		}
		// The recorded outcome is re-read from the database, not trusted.
		status, hold, origin, reason, binding, vendor, err := rollbackEvidenceRead(env.ctx, env.pool, row.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if status != row.StatusAfter || hold != row.HoldReason || origin != row.FailOrigin || reason != row.FailureReason ||
			binding != row.BindingBefore || vendor || !strings.Contains(binding, "operator_key") {
			t.Errorf("image %s, run %s: database reads %s/%s/%s/%s binding=%s vendor=%t, the harness recorded %s/%s/%s/%s binding=%s",
				res.Image, row.RunID, status, hold, origin, reason, binding, vendor, row.StatusAfter, row.HoldReason, row.FailOrigin, row.FailureReason, row.BindingBefore)
		}
		runID, err := uuid.Parse(row.RunID)
		if err != nil {
			t.Fatal(err)
		}
		userID, err := uuid.Parse(row.UserID)
		if err != nil {
			t.Fatal(err)
		}
		runs = append(runs, residueRun{id: runID, userID: userID, kind: row.Kind, parked: row.Kind != "judge" && row.Kind != "job"})
	}
	wantReupgradeSurvival(t, env, svc, runs)
	t.Logf("VERIFIED image=%s: %d runs refused as stale with zero deliveries and the binding preserved; the current code ignores, refuses to resume and preserves them", res.Image, len(runs))
}
