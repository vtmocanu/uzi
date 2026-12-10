package store_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestEvalTrialReclaimClauseSitesPinned pins issue #4900's capability gate at every eligibility and
// placement consumer of eval_trial_v1: each query that decides which worker may hold or be woken for an
// eval trial carries the reclaim clause the same number of times it carries the base clause (two mentions per
// site: the organization-funded arm and the generation arm), so a new consumer or a dropped mirror fails here
// instead of stranding a released trial on a worker that refuses it.
func TestEvalTrialReclaimClauseSitesPinned(t *testing.T) {
	want := map[string]int{
		"ClaimRun":                              4, // the claimant and the fleet-spread peer
		"CountOnlineWorkersClaimableForRun":     2,
		"ListUnplaceableQueuedRunsForEphemeral": 2,
		"ListSaturationQueuedRunsForEphemeral":  4,
		"WorkerHasPendingWakeDemand":            2,
		"HibernationWakeProvenanceAdmits":       2,
		"ListStaleHibernationWakes":             2,
		"RunHasWakingHibernationWake":           2,
		"HibernationWakeSuppresses":             2,
		"ListHibernationWakeDemand":             4,
		// The hosted reaper's two copies stay byte-identical; arm (i) names the capability once in each.
		"LockReapableEphemeralWorkers": 1,
		"DeleteLockedEphemeralWorkers": 1,
	}
	// Trial and grade decisions share the same census, apart from the claimed grade input fence.
	evalSites := map[string]int{
		"ClaimRun":                              2,
		"CountOnlineWorkersClaimableForRun":     1,
		"CountOnlineWorkersSatisfyingProvider":  1,
		"ListUnplaceableQueuedRunsForEphemeral": 1,
		"ListSaturationQueuedRunsForEphemeral":  2,
		"WorkerHasPendingWakeDemand":            1,
		"HibernationWakeProvenanceAdmits":       1,
		"ListStaleHibernationWakes":             1,
		"RunHasWakingHibernationWake":           1,
		"HibernationWakeSuppresses":             1,
		"ListHibernationWakeDemand":             2,
		"LockReapableEphemeralWorkers":          1,
		"DeleteLockedEphemeralWorkers":          1,
		"GetClaimedEvalGrade":                   1,
	}
	// Match the admission operands as well as counting the calls. A NULL
	// provider mode would bypass the organization-funded guard.
	trialMode := regexp.MustCompile(`fn_codex_operator_eval_protocol_admits\([^,]+, (?:r\.harness, r\.model_provider_key_mode|run\.harness, run\.model_provider_key_mode)\)`)
	gradeMode := regexp.MustCompile(`fn_eval_grade_run_protocol_admits\([^,]+, (?:r\.harness, r\.model_provider_key_mode IS NOT NULL, r\.model_provider_key_mode, r\.id|run\.harness, run\.model_provider_key_mode IS NOT NULL, run\.model_provider_key_mode, run\.id)\)`)
	reclaim := map[string]int{}
	base := map[string]int{}
	seen := map[string]bool{}
	files, err := filepath.Glob("queries/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("no query files (%v)", err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			t.Fatal(err)
		}
		for _, block := range strings.Split(string(raw), "\n-- name: ")[1:] {
			name := strings.Fields(block)[0]
			code := stripSQLCommentLines(block)
			seen[name] = true
			wantTrial, wantGrade := evalSites[name], evalSites[name]
			if name == "GetClaimedEvalGrade" {
				wantTrial = 0
			}
			if n := strings.Count(code, "fn_codex_operator_eval_protocol_admits("); n != wantTrial {
				t.Errorf("%s has %d Codex operator eval trial capability clauses, want %d", name, n, wantTrial)
			}
			if n := strings.Count(code, "fn_eval_grade_run_protocol_admits("); n != wantGrade {
				t.Errorf("%s has %d eval grade protocol clauses, want %d", name, n, wantGrade)
			}
			compact := strings.Join(strings.Fields(code), " ")
			trialOperands, gradeOperands := len(trialMode.FindAllStringIndex(compact, -1)), len(gradeMode.FindAllStringIndex(compact, -1))
			if name == "CountOnlineWorkersSatisfyingProvider" {
				trialOperands = strings.Count(compact, "fn_codex_operator_eval_protocol_admits(w.protocol_capabilities, @engine::text, sqlc.narg('model_provider_key_mode')::text)")
				gradeOperands = strings.Count(compact, "fn_eval_grade_run_protocol_admits(w.protocol_capabilities, @engine::text, true, sqlc.narg('model_provider_key_mode')::text, sqlc.narg(eval_grade_run_id)::uuid)")
			}
			if trialOperands != wantTrial || gradeOperands != wantGrade {
				t.Errorf("%s passes the frozen provider mode to %d/%d trial and %d/%d grade admission calls",
					name, trialOperands, wantTrial, gradeOperands, wantGrade)
			}
			if n := strings.Count(code, "'eval_trial_reclaim_v1'"); n > 0 {
				reclaim[name] = n
			}
			if n := strings.Count(code, "'eval_trial_v1'"); n > 0 {
				base[name] = n
			}
		}
	}
	wakeDemand := generatedQuerySQL(t, "hibernation.sql.go", "listHibernationWakeDemand")
	recordedWake := "fn_codex_operator_eval_protocol_admits(hww.protocol_capabilities, r.harness, r.model_provider_key_mode)"
	if strings.Count(wakeDemand, recordedWake) != 1 {
		t.Errorf("ListHibernationWakeDemand must check the recorded worker's capabilities against the run's frozen mode")
	}
	for name := range evalSites {
		if !seen[name] {
			t.Errorf("missing eval eligibility query %s", name)
		}
	}
	for name, n := range want {
		if reclaim[name] != n {
			t.Errorf("%s names eval_trial_reclaim_v1 %d times, want %d", name, reclaim[name], n)
		}
	}
	for name, n := range reclaim {
		if _, ok := want[name]; !ok && name != "ReleaseUndeliveredEvalTrialClaim" {
			t.Errorf("%s names eval_trial_reclaim_v1 %d times but is not a pinned site", name, n)
		}
	}
	for name := range base {
		if strings.Contains(name, "Reapable") || strings.Contains(name, "EphemeralWorkers") {
			continue
		}
		if _, ok := want[name]; !ok {
			t.Errorf("%s gates on eval_trial_v1 without the reclaim clause", name)
		}
	}
}
