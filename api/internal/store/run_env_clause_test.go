package store_test

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The run_env claim clause (PRD #4416 M2, widened to user scope by M4) sits at every site that
// carries the issue_key_v1 claim clause, in the body of fn_placement_admitting_workers, and as the
// demand arm of ListUnplaceableQueuedRunsForEphemeral. Every site decides the run's lane with
// fn_run_env_lane and inlines no kind list, so the lane has one definition (the function, pinned
// to leadcfg.LeadLane by TestRunEnvLaneFunctionLiveDB), and decides the rest with
// fn_run_env_capability_ok, so the effective-set rule has one definition too (migration 00561).

// runEnvClauseRE is the whole capability-first claim clause. The aliases and the capability array
// are captured so every reference in one clause must use the same run alias and the same array.
var runEnvClauseRE = regexp.MustCompile(`AND \('run_env_v2' = ANY\(([^)\s]+)\) OR NOT fn_run_env_lane\((\w+)\.kind, (\w+)\.review_target_run_id, (\w+)\.egress_profile_id\) OR ` +
	`fn_run_env_capability_ok\(([^)\s,]+), (\w+)\.kind, (\w+)\.review_target_run_id, (\w+)\.egress_profile_id, (\w+)\.user_id, (\w+)\.repo_id, (\w+)\.id\)\)`)

func TestRunEnvClaimClauseCountPinned(t *testing.T) {
	raw, err := os.ReadFile("queries/runtime.sql")
	if err != nil {
		t.Fatal(err)
	}
	mention := regexp.MustCompile(`'run_env_v2' = ANY\(`)
	oldMention := regexp.MustCompile(`'run_env_v1' = ANY\(`)
	lane := regexp.MustCompile(`fn_run_env_lane\(`)
	capOK := regexp.MustCompile(`fn_run_env_capability_ok\(`)
	got := map[string]int{}
	mentions := map[string]int{}
	lanes := map[string]int{}
	capOKs := map[string]int{}
	for _, block := range strings.Split(string(raw), "\n-- name: ")[1:] {
		name := strings.Fields(block)[0]
		for _, m := range runEnvClauseRE.FindAllStringSubmatch(block, -1) {
			got[name]++
			if m[1] != m[5] {
				t.Errorf("%s: a run_env clause tests two capability arrays %q and %q", name, m[1], m[5])
			}
			for _, alias := range append(append([]string{}, m[2:5]...), m[6:]...) {
				if alias != m[2] {
					t.Errorf("%s: a run_env clause mixes run aliases %v", name, m[2:])
				}
			}
		}
		if n := len(oldMention.FindAllString(block, -1)); n > 0 {
			t.Errorf("%s still tests 'run_env_v1' directly (%d times): the v1 rule lives in fn_run_env_capability_ok", name, n)
		}
		if n := len(mention.FindAllString(block, -1)); n > 0 {
			mentions[name] = n
		}
		if n := len(lane.FindAllString(block, -1)); n > 0 {
			lanes[name] = n
		}
		if n := len(capOK.FindAllString(block, -1)); n > 0 {
			capOKs[name] = n
		}
	}
	wantClause := map[string]int{
		"ClaimRun":                             2, // the claimant and the fleet-spread peer arm
		"CountOnlineWorkersClaimableForRun":    1,
		"ListSaturationQueuedRunsForEphemeral": 2,
	}
	for name, n := range wantClause {
		if got[name] != n {
			t.Errorf("%s carries %d run_env claim clauses, want %d", name, got[name], n)
		}
		if mentions[name] != n {
			t.Errorf("%s mentions run_env_v2 %d times, want %d (only as the capability-first clause)", name, mentions[name], n)
		}
		if lanes[name] != n {
			t.Errorf("%s calls fn_run_env_lane %d times, want %d", name, lanes[name], n)
		}
		if capOKs[name] != n {
			t.Errorf("%s calls fn_run_env_capability_ok %d times, want %d", name, capOKs[name], n)
		}
	}
	// The wake-demand arm asks whether the run needs a run_env-capable worker: the lane function
	// and fn_run_env_capability_ok with an empty capability array, never a capability mention.
	if lanes["ListUnplaceableQueuedRunsForEphemeral"] != 1 || mentions["ListUnplaceableQueuedRunsForEphemeral"] != 0 || capOKs["ListUnplaceableQueuedRunsForEphemeral"] != 1 {
		t.Errorf("ListUnplaceableQueuedRunsForEphemeral: lane calls %d (want 1), capability mentions %d (want 0), capability_ok calls %d (want 1)",
			lanes["ListUnplaceableQueuedRunsForEphemeral"], mentions["ListUnplaceableQueuedRunsForEphemeral"], capOKs["ListUnplaceableQueuedRunsForEphemeral"])
	}
	// The health query asks the lane function once, asks capability_ok for the run with no
	// capabilities (something is delivered) and again per worker, and names run_env_v2 once
	// against the workers table; it carries no capability-first claim clause.
	if lanes["RunEnvWorkerMissingForRun"] != 1 || mentions["RunEnvWorkerMissingForRun"] != 1 || capOKs["RunEnvWorkerMissingForRun"] != 2 || got["RunEnvWorkerMissingForRun"] != 0 {
		t.Errorf("RunEnvWorkerMissingForRun: lane %d (want 1), capability mentions %d (want 1), capability_ok calls %d (want 2), claim clauses %d (want 0)",
			lanes["RunEnvWorkerMissingForRun"], mentions["RunEnvWorkerMissingForRun"], capOKs["RunEnvWorkerMissingForRun"], got["RunEnvWorkerMissingForRun"])
	}
	for name := range mentions {
		if _, ok := wantClause[name]; !ok && name != "RunEnvWorkerMissingForRun" {
			t.Errorf("%s mentions run_env_v2 but is not a known gate site", name)
		}
	}
	for name := range lanes {
		if _, ok := wantClause[name]; !ok && name != "RunEnvWorkerMissingForRun" && name != "ListUnplaceableQueuedRunsForEphemeral" {
			t.Errorf("%s calls fn_run_env_lane but is not a known gate site", name)
		}
	}
	for name := range capOKs {
		if _, ok := wantClause[name]; !ok && name != "RunEnvWorkerMissingForRun" && name != "ListUnplaceableQueuedRunsForEphemeral" {
			t.Errorf("%s calls fn_run_env_capability_ok but is not a known gate site", name)
		}
	}
	// No gate site inlines a kind list: runEnvClauseRE admits only the fn_run_env_lane call in
	// the lane position, so a clause that spelled the kinds out would not match and the counts
	// above would fail.
}

// TestRunEnvClauseLivesInThePlacementFunction pins the clause in the body of
// fn_placement_admitting_workers (its last definition across the migrations), the one place the
// capability-gap trigger and the wake-demand query read the per-worker claim clauses.
func TestRunEnvClauseLivesInThePlacementFunction(t *testing.T) {
	body := placementFunctionBody(t, "migrations")
	ms := runEnvClauseRE.FindAllStringSubmatch(body, -1)
	if len(ms) != 1 {
		t.Fatalf("fn_placement_admitting_workers carries %d run_env clauses, want 1", len(ms))
	}
	if ms[0][2] != "r" {
		t.Errorf("the placement function's run alias = %q, want r", ms[0][2])
	}
	if strings.Count(body, "fn_run_env_lane(") != 1 {
		t.Errorf("the placement function must decide the lane only through fn_run_env_lane")
	}
	if strings.Count(body, "fn_run_env_capability_ok(") != 1 || strings.Contains(body, "'run_env_v1'") {
		t.Errorf("the placement function must decide the rest only through fn_run_env_capability_ok")
	}
}
