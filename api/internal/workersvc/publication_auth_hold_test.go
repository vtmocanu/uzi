package workersvc

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4838: publication_forge_auth_rejected is a worker-reportable publication hold reason.
func TestValidatePublicationHoldReportAcceptsForgeAuthRejected(t *testing.T) {
	for _, reason := range []string{
		"publication_model_required", "publication_source_unavailable", "publication_intent_mismatch",
		"publication_forge_auth_rejected",
	} {
		if err := validatePublicationPark(pubHoldReport(2, reason)); err != nil {
			t.Errorf("%s: %v", reason, err)
		}
	}
	err := validatePublicationPark(pubHoldReport(2, "publication_custodian_unavailable"))
	if !errors.Is(err, ErrInvalidState) {
		t.Fatalf("server-only reason: err=%v, want ErrInvalidState", err)
	}
	if !strings.Contains(err.Error(), "publication_forge_auth_rejected") {
		t.Errorf("the 400 text must name the new reason: %v", err)
	}
	// The new reason still obeys the hold report shape.
	withSurface := pubHoldReport(2, "publication_forge_auth_rejected")
	withSurface.PublicationSurface = strPtr("git")
	if err := validatePublicationPark(withSurface); !errors.Is(err, ErrInvalidState) {
		t.Errorf("hold with surface: err=%v, want ErrInvalidState", err)
	}
}

func authFencedRun(status string, gen int64, fenceGen int64, stop string) store.Run {
	run := store.Run{Status: status, ClaimGeneration: gen}
	if fenceGen > 0 {
		run.PublicationAuthHoldGeneration = pgtype.Int8{Int64: fenceGen, Valid: true}
	}
	if stop != "" {
		run.StopKind = pgtype.Text{String: stop, Valid: true}
	}
	return run
}

func TestOwnerHoldRefusesReportPublicationAuthFence(t *testing.T) {
	tests := []struct {
		name string
		run  store.Run
		req  StateRequest
		want bool
	}{
		{"failed on the fenced recovery_wait row", authFencedRun("recovery_wait", 3, 3, ""), StateRequest{State: "failed"}, true},
		{"failed on the fenced queued row", authFencedRun("queued", 3, 3, ""), StateRequest{State: "failed"}, true},
		{"failed with a stamped cancel still ends the run", authFencedRun("recovery_wait", 3, 3, "cancelled"), StateRequest{State: "failed"}, false},
		{"failed after a newer claim is not fenced", authFencedRun("running", 4, 3, ""), StateRequest{State: "failed"}, false},
		{"failed with no fence is unchanged", authFencedRun("running", 3, 0, ""), StateRequest{State: "failed"}, false},
		{"queued awaiting_input", authFencedRun("queued", 3, 3, ""), StateRequest{State: "awaiting_input"}, true},
		{"queued awaiting_followup", authFencedRun("queued", 3, 3, ""), StateRequest{State: "awaiting_followup"}, true},
		{"queued awaiting_approval", authFencedRun("queued", 3, 3, ""), StateRequest{State: "awaiting_approval"}, true},
		{"queued completed", authFencedRun("queued", 3, 3, ""), StateRequest{State: "completed"}, true},
		{"queued running is not widened", authFencedRun("queued", 3, 3, ""), StateRequest{State: "running"}, false},
		{"a retried typed park reaches the park writer", authFencedRun("queued", 3, 3, ""), pubHoldReport(3, "publication_forge_auth_rejected"), false},
		{"queued gate report after a newer claim", authFencedRun("queued", 4, 3, ""), StateRequest{State: "awaiting_input"}, false},
		{"unrelated recovery_wait awaiting_input is unchanged", authFencedRun("recovery_wait", 3, 3, ""), StateRequest{State: "awaiting_input"}, false},
		{"unfenced queued awaiting_input is unchanged", authFencedRun("queued", 3, 0, ""), StateRequest{State: "awaiting_input"}, false},
	}
	activeHold := authFencedRun("recovery_wait", 3, 3, "")
	activeHold.RecoveryWaitCause = pgtype.Text{String: "forge_unreachable", Valid: true}
	activeHold.RecoveryWaitPhase = pgtype.Text{String: publicationPhase, Valid: true}
	for _, state := range []string{"awaiting_input", "awaiting_followup"} {
		if !ownerHoldRefusesReport(activeHold, StateRequest{State: state}) {
			t.Errorf("active publication auth hold accepted %s", state)
		}
	}
	for _, tc := range tests {
		if got := ownerHoldRefusesReport(tc.run, tc.req); got != tc.want {
			t.Errorf("%s: ownerHoldRefusesReport = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// With no transaction beginner the park cannot run atomically; the auth hold must be refused
// without writing, never routed to the degraded failed path.
func TestSetStatePublicationAuthHoldNoTxBeginnerRefuses(t *testing.T) {
	run := runningRun(false)
	fs, svc, wkr := limitParkFixture(t, run)
	if svc.txBeginner != nil {
		t.Fatal("fixture unexpectedly wired a tx beginner; this test needs the nil path")
	}
	_, applied, err := svc.SetState(context.Background(), wkr, run.ID, pubHoldReport(1, "publication_forge_auth_rejected"))
	if !errors.Is(err, ErrPublicationHoldUnavailable) {
		t.Fatalf("err = %v, want ErrPublicationHoldUnavailable", err)
	}
	if applied {
		t.Fatal("applied = true for a refused hold")
	}
	if fs.setFailed != nil || fs.setRecoveryWait != nil {
		t.Fatalf("a refused hold wrote: setFailed=%v setRecoveryWait=%v", fs.setFailed, fs.setRecoveryWait)
	}
}

// The other worker holds keep the degraded failed path (unchanged behaviour).
func TestSetStateOtherPublicationHoldNoTxBeginnerUnchanged(t *testing.T) {
	run := runningRun(false)
	fs, svc, wkr := limitParkFixture(t, run)
	if _, _, err := svc.SetState(context.Background(), wkr, run.ID, pubHoldReport(1, "publication_model_required")); err != nil {
		t.Fatalf("SetState: %v", err)
	}
	if fs.setFailed == nil {
		t.Fatal("SetRunFailed was not called for a non-auth hold with no tx beginner")
	}
}
