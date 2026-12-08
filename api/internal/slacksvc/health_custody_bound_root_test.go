package slacksvc

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4224: a queued run at its OWN custody hold bound (#4162) carries health
// waiting_worker with reason apitypes.ReasonCustodyRunHoldBound. Its Slack root context label
// names that bound instead of the generic "waiting for a worker", which is misleading for it.

const custodyBoundRootLabel = "at its own custody hold limit"

func healthRunReason(status, health, reason string) store.GetSlackRunContextRow {
	rc := healthRun(status, health)
	if reason != "" {
		rc.HealthReason = pgtype.Text{String: reason, Valid: true}
	}
	return rc
}

// rootContext renders the legacy root and returns its context-block text.
func rootContext(t *testing.T, rc store.GetSlackRunContextRow) string {
	t.Helper()
	blocks, _ := rootBlocks(rc, "https://uzi.example")
	return contextText(blocks)
}

// cardHealthLabel returns the card projection's health label for rc.
func cardHealthLabel(rc store.GetSlackRunContextRow) string {
	return projectCard(apitypes.RunDTO{ID: rc.ID.String(), Status: rc.Status}, rc, nil, cardRead).HealthLabel
}

func TestRootLabelCustodyRunHoldBoundNamesOwnLimit(t *testing.T) {
	rc := healthRunReason("queued", healthWaitingWorker, apitypes.ReasonCustodyRunHoldBound)

	ctx := rootContext(t, rc)
	if !strings.Contains(ctx, "⚠️ "+custodyBoundRootLabel) {
		t.Fatalf("root context = %q, want the per-run label %q", ctx, "⚠️ "+custodyBoundRootLabel)
	}
	if strings.Contains(ctx, "waiting for a worker") {
		t.Fatalf("root context = %q, must not say waiting for a worker for the per-run bound", ctx)
	}
	if got := cardHealthLabel(rc); got != custodyBoundRootLabel {
		t.Fatalf("card HealthLabel = %q, want %q", got, custodyBoundRootLabel)
	}
}

func TestRootLabelOtherWaitingWorkerReasonsStayGeneric(t *testing.T) {
	for _, reason := range []string{"no worker is online to pick up this run", reasonVerdictUndelivered, ""} {
		rc := healthRunReason("queued", healthWaitingWorker, reason)
		ctx := rootContext(t, rc)
		if !strings.Contains(ctx, "⚠️ waiting for a worker") || strings.Contains(ctx, custodyBoundRootLabel) {
			t.Errorf("reason %q: root context = %q, want the generic waiting-for-a-worker label", reason, ctx)
		}
		if got := cardHealthLabel(rc); got != "waiting for a worker" {
			t.Errorf("reason %q: card HealthLabel = %q, want the generic label", reason, got)
		}
	}
}

func TestRootLabelCustodyRunHoldBoundSuppressedWhenHealthyOrTerminal(t *testing.T) {
	cases := []store.GetSlackRunContextRow{
		healthRunReason("queued", "ok", apitypes.ReasonCustodyRunHoldBound),
		healthRunReason("completed", healthWaitingWorker, apitypes.ReasonCustodyRunHoldBound),
		healthRunReason("failed", healthWaitingWorker, apitypes.ReasonCustodyRunHoldBound),
	}
	for _, rc := range cases {
		if got := healthContextLabel(rc); got != "" {
			t.Errorf("%s/%s: healthContextLabel = %q, want no badge", rc.Status, rc.Health, got)
		}
		if ctx := rootContext(t, rc); strings.Contains(ctx, "⚠️") {
			t.Errorf("%s/%s: root context = %q, want no ⚠️ health element", rc.Status, rc.Health, ctx)
		}
	}
}
