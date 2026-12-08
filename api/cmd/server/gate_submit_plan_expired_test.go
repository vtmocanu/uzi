package main

import (
	"errors"
	"fmt"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// Issue #5068: workersvc.ErrPlanExpired reaches Slack as ErrPlanExpired on both gate seams, and the
// claimed seam classifies it as nothing-written so the claim is restored.
func TestSlackGateTranslationsMapPlanExpired(t *testing.T) {
	wrapped := fmt.Errorf("approve: %w", workersvc.ErrPlanExpired)
	if got := translateGateSubmitErr(wrapped); !errors.Is(got, slacksvc.ErrPlanExpired) {
		t.Fatalf("translateGateSubmitErr = %v, want slacksvc.ErrPlanExpired", got)
	}
	got := translateClaimedGateErr(wrapped)
	if !errors.Is(got, slacksvc.ErrGateNotWritten) || !errors.Is(got, slacksvc.ErrPlanExpired) {
		t.Fatalf("translateClaimedGateErr = %v, want ErrGateNotWritten and ErrPlanExpired", got)
	}
	if errors.Is(got, slacksvc.ErrGateCommitUncertain) {
		t.Fatalf("a refused verdict must not read as uncertain: %v", got)
	}
}
