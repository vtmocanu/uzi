package workersvc

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/runkind"
)

// TestReleasesContendedEvalClaimTrigger pins the narrow trigger of issue #4900's release at the predicate:
// no realistic LiveDB injection point yields a second, non-definition 55P03 for an eval trial (the vendor
// secret locks it takes block rather than fail), so the discrimination is proven here.
func TestReleasesContendedEvalClaimTrigger(t *testing.T) {
	lock := &pgconn.PgError{Code: "55P03"}
	contended := fmt.Errorf("%w: %w", errEvalDefinitionContended, lock)
	for _, tc := range []struct {
		name string
		kind string
		err  error
		want bool
	}{
		{"eval trial, definition fence", runkind.EvalTrial, contended, true},
		{"eval trial, wrapped further", runkind.EvalTrial, fmt.Errorf("finish: %w", contended), true},
		{"eval trial, other 55P03", runkind.EvalTrial, lock, false},
		{"eval trial, other error", runkind.EvalTrial, errors.New("boom"), false},
		{"eval trial, nil", runkind.EvalTrial, nil, false},
		{"issue run, definition fence", runkind.Issue, contended, false},
		{"eval grade, definition fence", runkind.EvalGrade, contended, false},
	} {
		if got := releasesContendedEvalClaim(tc.kind, tc.err); got != tc.want {
			t.Errorf("%s: releasesContendedEvalClaim = %t, want %t", tc.name, got, tc.want)
		}
	}
}
