package workersvc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestEvalHoldoutOrdinaryClaimRefused(t *testing.T) {
	var svc Service
	run := store.Run{Kind: runkind.EvalHoldout, Status: "claimed"}
	payload, err := svc.assembleAndFinishRunClaim(context.Background(), store.Worker{}, run, false)
	if payload != nil || !errors.Is(err, ErrRunNotOwned) {
		t.Fatalf("claim = (%v, %v), want no payload and ErrRunNotOwned", payload, err)
	}
}

func TestEvalHoldoutSkipsOrdinaryHealthDiagnostics(t *testing.T) {
	var svc Service
	now := time.Now()
	run := store.ListActiveRunsForHealthRow{
		Kind:        runkind.EvalHoldout,
		Status:      "queued",
		StatusSince: pgconv.Time(now.Add(-time.Hour)),
	}
	if target, reason := svc.healthTargetFor(context.Background(), now, run, healthThresholds{queued: time.Minute}); target != healthOK || reason != "" {
		t.Fatalf("health = (%q, %q), want no ordinary worker diagnostic", target, reason)
	}
}

func TestEvalHoldoutSharedSwitchRefusals(t *testing.T) {
	run := cxRun()
	run.Kind = runkind.EvalHoldout
	worker := store.Worker{ID: ncWorker, UserID: run.UserID}
	for _, stage := range []switchStage{switchStageFull, switchStageObserved, switchStageLocked} {
		if err := codexSwitchRefusal(run, worker, switchFacts{Stage: stage}); !errors.Is(err, ErrCredentialOverrideLaneNotSwitchable) {
			t.Errorf("Codex stage %d returned %v, want lane refusal", stage, err)
		}
	}
	run.Harness = harnessClaude
	if err := anthropicSwitchRefusal(run, worker, switchFacts{}); !errors.Is(err, ErrCredentialOverrideLaneNotSwitchable) {
		t.Errorf("Claude returned %v, want lane refusal", err)
	}
}
