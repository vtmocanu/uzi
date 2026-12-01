package workersvc

import (
	"errors"
	"testing"

	"github.com/google/uuid"
)

func TestEvalPublicationRefsRefusedAtAutomationEntryPoints(t *testing.T) {
	for _, prefix := range []string{"", "refs/heads/"} {
		ref := prefix + "uzi/eval/21814e18-89df-4d8c-a934-aac4049cd5cd/00000000000000000000000000000001"
		t.Run(ref, func(t *testing.T) {
			ctx := t.Context()
			owner, repo, run := uuid.New(), uuid.New(), uuid.New()
			// No database or forge is available. Rejection must precede either.
			svc := &Service{}
			if _, err := svc.CreateCIFixRun(ctx, owner, repo, ref, "", "", FailureSnapshot{}, nil); !errors.Is(err, ErrCIFixReservedEvalRef) {
				t.Fatalf("manual CI fix: %v", err)
			}
			if _, err := svc.CreateAutoCIFixRun(ctx, owner, repo, ref, "", "", FailureSnapshot{}, nil); !errors.Is(err, ErrCIFixReservedEvalRef) {
				t.Fatalf("automatic CI fix: %v", err)
			}
			if _, err := svc.CreateAutoMRReworkRun(ctx, owner, repo, ref, 1, run, "", "", nil); !errors.Is(err, ErrBranchInUse) {
				t.Fatalf("automatic MR rework: %v", err)
			}
			if _, err := svc.CreateManualMRReworkRun(ctx, owner, repo, ref, 1, run, "", "", nil, ReviewPlan{}, nil); !errors.Is(err, ErrBranchInUse) {
				t.Fatalf("manual MR rework: %v", err)
			}
		})
	}
}
