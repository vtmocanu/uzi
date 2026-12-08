package store_test

import (
	"fmt"
	"strings"
	"testing"
)

// Issue #5068: CancelRunByWorkerPlanExpiry must be CancelRunByWorker plus FIXED additions and
// nothing else. This DB-free guard normalizes both queries (normalizeCancelSQL, which drops
// comments and formatting whitespace) and requires:
//   - the SET list to equal the base SET list with the three expiry assignments inserted
//     immediately before `updated_at = now()`;
//   - the candidates WHERE and the final UPDATE WHERE to equal the base text with the fixed guard
//     appended LAST (so a changed or reordered base predicate cannot hide behind the addition);
//   - everything else (the parent-lock chain) to be byte-equal.

const cancelPlanExpiryQuery = "CancelRunByWorkerPlanExpiry"

// planExpiryWhereAddition is the fixed guard appended to both WHERE clauses, written out
// independently of the SQL file.
const planExpiryWhereAddition = `AND runs.claim_generation = @claim_generation
  AND runs.status = 'awaiting_approval'
  AND runs.gate_revision = @gate_revision
  AND runs.stop_kind IS NULL
  AND NOT EXISTS (SELECT 1 FROM run_user_inputs i
                  WHERE i.run_id = runs.id AND i.applied_at IS NULL
                    AND i.disposition IS DISTINCT FROM 'superseded'
                    AND i.kind IN ('approve_plan', 'revise_plan')
                    AND (i.gate_revision = @gate_revision OR i.gate_binding IS NULL
                         OR (i.gate_binding = 'unbound' AND i.kind = 'revise_plan')))`

// planExpirySetAddition is the fixed SET addition, inserted immediately before updated_at.
const planExpirySetAddition = `stop_kind = 'cancelled', stop_reason = 'plan approval timed out', plan_expired_at = now(),`

func mustNormalizeCancel(t *testing.T, what, sql string) string {
	t.Helper()
	got, err := normalizeCancelSQL(sql)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	return got
}

// planExpiryParity returns a non-nil error naming the first divergence between the two query blocks.
func planExpiryParity(t *testing.T, base, expiry string) error {
	t.Helper()
	_, baseBody, ok1 := strings.Cut(base, "\n")
	_, expiryBody, ok2 := strings.Cut(expiry, "\n")
	if !ok1 || !ok2 {
		return fmt.Errorf("query block has no body")
	}
	b := mustNormalizeCancel(t, cancelBaseQuery, baseBody)
	e := mustNormalizeCancel(t, cancelPlanExpiryQuery, expiryBody)
	add := mustNormalizeCancel(t, "where addition", planExpiryWhereAddition)
	set := mustNormalizeCancel(t, "set addition", planExpirySetAddition)

	const candEnd = "),parent_mapping AS"
	const setAnchor = "updated_at=now()WHERE runs.id=@id"
	if strings.Count(b, candEnd) != 1 || strings.Count(b, setAnchor) != 1 || !strings.HasSuffix(b, ";") {
		return fmt.Errorf("base query shape changed; anchors not found in:\n%s", b)
	}
	want := strings.Replace(b, candEnd, add+candEnd, 1)
	want = strings.Replace(want, setAnchor, set+setAnchor, 1)
	want = strings.TrimSuffix(want, ";") + add + ";"
	if want != e {
		return fmt.Errorf("%s diverged from %s plus the fixed additions:\nwant: %s\n got: %s", cancelPlanExpiryQuery, cancelBaseQuery, want, e)
	}
	return nil
}

func readPlanExpiryQueries(t *testing.T) (string, string) {
	t.Helper()
	const file = "queries/runtime.sql"
	return readQueryBlock(t, file, cancelBaseQuery), readQueryBlock(t, file, cancelPlanExpiryQuery)
}

func TestCancelRunByWorkerPlanExpiryIsBasePlusFixedAdditions(t *testing.T) {
	base, expiry := readPlanExpiryQueries(t)
	if err := planExpiryParity(t, base, expiry); err != nil {
		t.Fatal(err)
	}
}

// The guard must catch drift in either copy and in each fixed addition.
func TestCancelRunByWorkerPlanExpiryParityMutants(t *testing.T) {
	base, expiry := readPlanExpiryQueries(t)
	mutate := func(s, old, repl string) string {
		got := strings.Replace(s, old, repl, 1)
		if got == s {
			t.Fatalf("mutant did not apply: %q not found", old)
		}
		return got
	}
	for _, tc := range []struct {
		name  string
		apply func() (string, string)
	}{
		{"base SET value drifts", func() (string, string) { return mutate(base, "health = 'ok'", "health = 'degraded'"), expiry }},
		{"expiry SET value drifts", func() (string, string) { return base, mutate(expiry, "health = 'ok'", "health = 'degraded'") }},
		{"stop_reason text", func() (string, string) {
			return base, mutate(expiry, "stop_reason        = 'plan approval timed out'", "stop_reason        = 'timed out'")
		}},
		{"plan_expired_at dropped", func() (string, string) { return base, mutate(expiry, "plan_expired_at    = now(),", "") }},
		{"gate revision guard dropped from UPDATE", func() (string, string) {
			// the SECOND occurrence is in the final UPDATE WHERE
			i := strings.LastIndex(expiry, "AND runs.gate_revision = @gate_revision")
			return base, expiry[:i] + expiry[i+len("AND runs.gate_revision = @gate_revision"):]
		}},
		{"pending verdict guard weakened", func() (string, string) {
			return base, mutate(expiry, "i.applied_at IS NULL", "i.applied_at IS NOT NULL")
		}},
		{"candidates WHERE gains a base guard drift", func() (string, string) {
			return mutate(base, "runs.claim_released_at IS NULL", "runs.claim_released_at IS NOT NULL"), expiry
		}},
		{"parent lock order", func() (string, string) { return base, mutate(expiry, "ORDER BY lead.id", "ORDER BY lead.id DESC") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, e := tc.apply()
			if planExpiryParity(t, b, e) == nil {
				t.Fatal("parity guard passed a drifted copy")
			}
		})
	}
}
