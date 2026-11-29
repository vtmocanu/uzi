package store

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PRD #4416 M4: the effective-set rule (fn_run_env_effective_versions), the capability gate
// (fn_run_env_capability_ok and the claim-clause expression built on it) and the claim reads that
// share them, against a real PostgreSQL. Skipped without UZI_TEST_DATABASE_URL.

func envUserScopeDB(t *testing.T) (*pgxpool.Pool, *Queries) {
	t.Helper()
	pool, _ := codexJudgeMigrationDB(t, migrationVersionByName(t, "run_env_user_scope"))
	return pool, New(pool)
}

// matrixRow is one stored version row. state is live, disabled, retired or pending (the last two
// are secret by the table's own check).
type matrixRow struct {
	scope  string // "repo" or "user"
	name   string
	state  string
	secret bool
}

// matrixCase is one effective-set scenario. wantEff lists "scope:name" of every variable the
// claim delivers; wantRedact is the number of secret receipts the claim does not deliver.
type matrixCase struct {
	name       string
	rows       []matrixRow
	receipt    []string // "scope:name" of each row an earlier claim delivered, so a secret receipt names it
	wantEff    []string
	wantRedact int
	// wantMask, when set, lists "scope:name" of every masking row the claim carries, in
	// var_id order; each must name that row's own var_id at rev 1.
	wantMask []string
}

func envMatrixCases() []matrixCase {
	return []matrixCase{
		{name: "repo only", rows: []matrixRow{{"repo", "A", "live", false}}, wantEff: []string{"repo:A"}},
		{name: "user only", rows: []matrixRow{{"user", "A", "live", false}}, wantEff: []string{"user:A"}},
		{name: "both scopes, same name: repo wins", rows: []matrixRow{{"repo", "A", "live", false}, {"user", "A", "live", false}}, wantEff: []string{"repo:A"}},
		{name: "both scopes, different names", rows: []matrixRow{{"repo", "A", "live", false}, {"user", "B", "live", true}}, wantEff: []string{"repo:A", "user:B"}},
		{name: "repo disabled over user enabled: still suppressed", rows: []matrixRow{{"repo", "A", "disabled", false}, {"user", "A", "live", false}}, wantEff: nil},
		{name: "repo disabled, user other name", rows: []matrixRow{{"repo", "A", "disabled", false}, {"user", "B", "live", false}}, wantEff: []string{"user:B"}},
		{name: "repo pending deletion over user: user delivered", rows: []matrixRow{{"repo", "A", "pending", true}, {"user", "A", "live", false}}, wantEff: []string{"user:A"}},
		{name: "repo retired over user: user delivered", rows: []matrixRow{{"repo", "A", "retired", true}, {"user", "A", "live", false}}, wantEff: []string{"user:A"}},
		{name: "retired rows only", rows: []matrixRow{{"repo", "A", "retired", true}, {"user", "B", "retired", true}}, wantEff: nil},
		{name: "user disabled", rows: []matrixRow{{"user", "A", "disabled", false}}, wantEff: nil},
		{name: "user pending deletion", rows: []matrixRow{{"user", "A", "pending", true}}, wantEff: nil},
		{name: "receipt only", receipt: []string{"user:A"}, rows: []matrixRow{{"user", "A", "retired", true}}, wantEff: nil, wantRedact: 1, wantMask: []string{"user:A"}},
		{name: "delivered user secret shadowed by a new repo variable", rows: []matrixRow{{"user", "A", "live", true}, {"repo", "A", "live", false}}, receipt: []string{"user:A"}, wantEff: []string{"repo:A"}, wantRedact: 1, wantMask: []string{"user:A"}},
		{name: "delivered user secret still effective", rows: []matrixRow{{"user", "A", "live", true}}, receipt: []string{"user:A"}, wantEff: []string{"user:A"}},
		{name: "nothing at all", wantEff: nil},
	}
}

// envCapsCases are the capability sets the gate is evaluated for.
var envCapsCases = []struct {
	name string
	caps []string
	v1   bool
	v2   bool
}{
	{"none", []string{}, false, false},
	{"v1", []string{"run_env_v1"}, true, false},
	{"v2", []string{"run_env_v1", "run_env_v2"}, true, true},
}

func TestRunEnvUserScopeEquivalenceMatrixLiveDB(t *testing.T) {
	ctx := context.Background()
	pool, q := envUserScopeDB(t)
	// Variables of another user and of another repo of the same user never leak into a run.
	for _, c := range envMatrixCases() {
		t.Run(c.name, func(t *testing.T) {
			user, other := cjSeedUser(t, pool, nil), cjSeedUser(t, pool, nil)
			s := seedEnvRepo(t, pool, user)
			sibling := seedEnvRepo(t, pool, user).repo
			otherRepo := seedEnvRepo(t, pool, other).repo
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(envInsert(pool, user, sibling, "SIBLING_ONLY", false, 1, uuid.New(), "live"))
			must(envInsert(pool, other, uuid.Nil, "OTHER_USER", false, 1, uuid.New(), "live"))
			must(envInsert(pool, other, otherRepo, "OTHER_REPO", false, 1, uuid.New(), "live"))

			run := seedEnvRun(t, pool, user, s.repo)
			varIDs := map[string]uuid.UUID{}
			for _, r := range c.rows {
				id := uuid.New()
				varIDs[r.scope+":"+r.name] = id
				repo := s.repo
				if r.scope == "user" {
					repo = uuid.Nil
				}
				state := r.state
				if state == "disabled" {
					state = "live"
				}
				must(envInsert(pool, user, repo, r.name, r.secret, 1, id, state))
				if r.state == "disabled" {
					cjExec(t, pool, `UPDATE run_env_vars SET disabled_at=now() WHERE var_id=$1`, id)
				}
			}
			hasSecretReceipt := false
			for _, key := range c.receipt {
				id, ok := varIDs[key]
				if !ok {
					t.Fatalf("receipt names unknown row %q", key)
				}
				scope, name, _ := strings.Cut(key, ":")
				cjExec(t, pool, `INSERT INTO run_env_receipts (run_id,user_id,var_id,rev,scope,name,secret,first_claim_generation,last_claim_generation)
 VALUES ($1,$2,$3,1,$4,$5,true,1,1)`, run, user, id, scope, name)
				hasSecretReceipt = true
			}

			eff, err := q.ListRunEnvEffectiveKeysForRun(ctx, run)
			must(err)
			full, err := q.ListRunEnvEffectiveForRun(ctx, run)
			must(err)
			red, err := q.ListRunEnvRedactKeysForRun(ctx, run)
			must(err)
			redFull, err := q.ListRunEnvRedactForRun(ctx, run)
			must(err)

			var got []string
			seen := map[string]bool{}
			needsV2 := false
			for _, e := range eff {
				scope := "repo"
				if e.UserScope {
					scope, needsV2 = "user", true
				}
				got = append(got, scope+":"+e.Name)
				if seen[e.Name] {
					t.Errorf("effective set holds the name %s twice", e.Name)
				}
				seen[e.Name] = true
			}
			sort.Strings(got)
			want := append([]string(nil), c.wantEff...)
			sort.Strings(want)
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("effective keys = %v, want %v", got, want)
			}
			if len(full) != len(eff) || len(redFull) != len(red) || len(red) != c.wantRedact {
				t.Fatalf("effective %d/%d, redact %d/%d (want %d): the full and key reads disagree", len(full), len(eff), len(redFull), len(red), c.wantRedact)
			}
			for _, e := range full {
				if e.UserID != user {
					t.Errorf("effective row of owner %s delivered to a run of %s", e.UserID, user)
				}
			}
			// Row identity, not only counts: both effective reads order by name and both
			// redact reads by (var_id, rev), so the i-th rows must be the same version.
			for i, e := range full {
				k := eff[i]
				if e.VarID != k.VarID || e.Rev != k.Rev || e.Name != k.Name || !e.RepoID.Valid != k.UserScope {
					t.Errorf("effective row %d: full (%s rev %d %s user=%v) != key (%s rev %d %s user=%v)",
						i, e.VarID, e.Rev, e.Name, !e.RepoID.Valid, k.VarID, k.Rev, k.Name, k.UserScope)
				}
			}
			for i, r := range redFull {
				k := red[i]
				if r.VarID != k.VarID || r.Rev != k.Rev || r.Name != k.Name || r.Scope != k.Scope || r.RowID.Valid != k.Present {
					t.Errorf("redact row %d: full (%s rev %d %s %s) != key (%s rev %d %s %s)",
						i, r.VarID, r.Rev, r.Name, r.Scope, k.VarID, k.Rev, k.Name, k.Scope)
				}
			}
			if c.wantMask != nil {
				if len(red) != len(c.wantMask) {
					t.Fatalf("masking rows = %d, want %d", len(red), len(c.wantMask))
				}
				for i, key := range c.wantMask {
					scope, name, _ := strings.Cut(key, ":")
					k := red[i]
					if k.VarID != varIDs[key] || k.Rev != 1 || k.Scope != scope || k.Name != name || !k.Present {
						t.Errorf("masking row %d = (%s rev %d %s:%s present=%v), want %s (%s rev 1, present)",
							i, k.VarID, k.Rev, k.Scope, k.Name, k.Present, key, varIDs[key])
					}
				}
			}

			// The claim needs a worker capability when anything is delivered or masked, and
			// run_env_v2 when a user-scope variable is delivered; a run with neither never does.
			needsAny := len(eff) > 0 || len(red) > 0
			if needsAny != (len(eff) > 0 || hasSecretReceipt) {
				t.Fatalf("receipt model disagrees: eff=%d redact=%d receipt=%v", len(eff), len(red), hasSecretReceipt)
			}
			for _, cc := range envCapsCases {
				workerOK := !needsAny || ((cc.v1 || cc.v2) && (!needsV2 || cc.v2))
				var fnOK, clauseOK bool
				must(pool.QueryRow(ctx, `SELECT fn_run_env_capability_ok($1::text[], r.kind, r.review_target_run_id, r.egress_profile_id, r.user_id, r.repo_id, r.id),
 ('run_env_v2' = ANY($1::text[]) OR NOT fn_run_env_lane(r.kind, r.review_target_run_id, r.egress_profile_id) OR fn_run_env_capability_ok($1::text[], r.kind, r.review_target_run_id, r.egress_profile_id, r.user_id, r.repo_id, r.id))
 FROM runs r WHERE r.id=$2`, cc.caps, run).Scan(&fnOK, &clauseOK))
				// The clause admits v2 whatever is delivered, so a v2 worker is always admitted;
				// fn_run_env_capability_ok alone is the v1 rule.
				if clauseOK != workerOK {
					t.Errorf("caps %s: claim clause admits=%v, claim would be deliverable=%v", cc.name, clauseOK, workerOK)
				}
				if !cc.v2 && fnOK != workerOK {
					t.Errorf("caps %s: fn_run_env_capability_ok=%v, claim would be deliverable=%v", cc.name, fnOK, workerOK)
				}
			}
		})
	}
}

// The user-scope arm is empty when the run has no repo: no repo, no user variable reaches it.
func TestRunEnvEffectiveVersionsNoRepoLiveDB(t *testing.T) {
	ctx := context.Background()
	pool, _ := envUserScopeDB(t)
	user := cjSeedUser(t, pool, nil)
	if err := envInsert(pool, user, uuid.Nil, "A", false, 1, uuid.New(), "live"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM fn_run_env_effective_versions($1, NULL)`, user).Scan(&n); err != nil || n != 0 {
		t.Fatalf("effective versions with no repo = %d, %v; want 0", n, err)
	}
}

// ListRunEnvEffectiveKeysForRun reads the effective set through the function. Postgres inlines a
// simple SQL set-returning function into the calling query; the plan below is what the claim and
// the finish transaction actually run. The assertion records the planner's decision rather than
// forcing it: a Function Scan is correct but is a plan the placement queries would pay for per
// candidate run.
func TestRunEnvEffectiveKeysPlanInlinesFunctionLiveDB(t *testing.T) {
	ctx := context.Background()
	pool, _ := envUserScopeDB(t)
	user := cjSeedUser(t, pool, nil)
	s := seedEnvRepo(t, pool, user)
	run := seedEnvRun(t, pool, user, s.repo)
	var raw []byte
	if err := pool.QueryRow(ctx, "EXPLAIN (VERBOSE, COSTS OFF, FORMAT JSON) "+listRunEnvEffectiveKeysForRun, run).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	t.Logf("plan:\n%s", raw)
	var doc []struct {
		Plan envPlanNode `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc) != 1 {
		t.Fatalf("EXPLAIN returned %d plans, want 1", len(doc))
	}
	sawVars := false
	var walk func(n envPlanNode)
	walk = func(n envPlanNode) {
		// VERBOSE reports the schema in its own key, so the function name is compared unqualified.
		// A Function Scan with no name is a non-plain call; this query has no other function scan.
		if n.NodeType == "Function Scan" && (n.FunctionName == "fn_run_env_effective_versions" || n.FunctionName == "") {
			t.Errorf("fn_run_env_effective_versions was not inlined: Function Scan %q", n.FunctionName)
		}
		if n.ParentRel == "SubPlan" {
			t.Errorf("plan holds a SubPlan (a correlated call of the function): %+v", n)
		}
		if n.RelationName == "run_env_vars" {
			sawVars = true
		}
		for _, c := range n.Plans {
			walk(c)
		}
	}
	walk(doc[0].Plan)
	if !sawVars {
		t.Error("plan never scans run_env_vars: the walk did not reach the inlined function body")
	}
}

// envPlanNode is one node of an EXPLAIN (FORMAT JSON) plan.
type envPlanNode struct {
	NodeType     string        `json:"Node Type"`
	FunctionName string        `json:"Function Name"`
	RelationName string        `json:"Relation Name"`
	ParentRel    string        `json:"Parent Relationship"`
	Plans        []envPlanNode `json:"Plans"`
}
