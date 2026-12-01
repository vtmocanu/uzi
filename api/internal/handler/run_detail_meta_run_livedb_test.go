package handler

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4846 m3 (unit 3b): RunDetailMeta.Run is the run row the DTO was built from, so the Slack live
// run card draws its controls from exactly the state the DTO shows. Skipped unless
// UZI_TEST_DATABASE_URL is set (./e2e/run-store-it.sh).

func TestRunDetailMetaRunIsTheRowTheDTOWasBuiltFromLiveDB(t *testing.T) {
	e := newLeadOverlayEnv(t)
	h := e.h
	h.now = func() time.Time { return time.Now().UTC().Truncate(time.Second) }

	runID := seedCardRun(t, e, "running", "ok", `["m2"]`, true)
	cliMustExec(t, e.pool, `UPDATE runs SET budget_extension_seconds=600, budget_paused_seconds=30, budget_finalize_seconds=120,
		status_since = now() - interval '7 minutes' WHERE id=$1`, runID)

	dto, meta, err := h.RunDetail(t.Context(), e.viewer, runID, RunDetailOptions{OwnerOnly: true, ForCard: true})
	if err != nil {
		t.Fatalf("card read: %v", err)
	}
	row := meta.Run
	if row.ID != runID || row.UserID != e.owner {
		t.Fatalf("meta.Run is run %v of user %v, want %v of %v", row.ID, row.UserID, runID, e.owner)
	}
	if row.Status != dto.Status || row.Status != "running" {
		t.Errorf("meta.Run status %q, DTO status %q, want running", row.Status, dto.Status)
	}
	if row.BudgetExtensionSeconds != 600 || dto.BudgetExtensionSeconds != int(row.BudgetExtensionSeconds) {
		t.Errorf("meta.Run extension %d, DTO extension %d, want 600 in both", row.BudgetExtensionSeconds, dto.BudgetExtensionSeconds)
	}
	if row.BudgetPausedSeconds != 30 || row.BudgetFinalizeSeconds != 120 || !row.BudgetWallSeconds.Valid || row.BudgetWallSeconds.Int32 != 3600 {
		t.Errorf("meta.Run budget = wall %+v paused %d finalize %d, want 3600 / 30 / 120", row.BudgetWallSeconds, row.BudgetPausedSeconds, row.BudgetFinalizeSeconds)
	}
	if !row.StartedAt.Valid || dto.StartedAt == nil || !dto.StartedAt.Equal(row.StartedAt.Time) {
		t.Errorf("meta.Run started_at %+v, DTO started_at %v: want the same instant", row.StartedAt, dto.StartedAt)
	}
	if !row.StatusSince.Valid || dto.StatusSince == nil || !dto.StatusSince.Equal(row.StatusSince.Time) {
		t.Errorf("meta.Run status_since %+v, DTO status_since %v: want the same instant", row.StatusSince, dto.StatusSince)
	}
	if row.Kind != "issue" {
		t.Errorf("meta.Run kind %q, want issue", row.Kind)
	}

	// One read: a write that lands after RunDetail returned is in neither.
	cliMustExec(t, e.pool, `UPDATE runs SET budget_extension_seconds=3600, status='paused', hold_reason='budget_exhausted', status_since=now() WHERE id=$1`, runID)
	if meta.Run.Status != "running" || meta.Run.BudgetExtensionSeconds != 600 || dto.BudgetExtensionSeconds != 600 || dto.Status != "running" {
		t.Errorf("a later write reached the read: meta.Run %q/%d, DTO %q/%d", meta.Run.Status, meta.Run.BudgetExtensionSeconds, dto.Status, dto.BudgetExtensionSeconds)
	}

	// The next read sees the park, in the row and the DTO alike.
	dto2, meta2, err := h.RunDetail(t.Context(), e.viewer, runID, RunDetailOptions{OwnerOnly: true, ForCard: true})
	if err != nil {
		t.Fatalf("second card read: %v", err)
	}
	if meta2.Run.Status != "paused" || !meta2.Run.HoldReason.Valid || meta2.Run.HoldReason.String != "budget_exhausted" || dto2.Status != "paused" || meta2.Run.BudgetExtensionSeconds != 3600 {
		t.Errorf("second read: meta.Run %q hold %+v ext %d, DTO %q", meta2.Run.Status, meta2.Run.HoldReason, meta2.Run.BudgetExtensionSeconds, dto2.Status)
	}
}

// A run the viewer cannot see leaves the row zero: nothing reaches the card.
func TestRunDetailMetaRunIsZeroWhenTheReadFailsLiveDB(t *testing.T) {
	e := newLeadOverlayEnv(t)
	other := cliSeedUser(t, e.pool, false)
	t.Cleanup(func() { _, _ = e.pool.Exec(t.Context(), `DELETE FROM users WHERE id = $1`, other) })
	runID := seedCardRun(t, e, "running", "ok", `["m2"]`, false)

	_, meta, err := e.h.RunDetail(t.Context(), e.viewer, runID, RunDetailOptions{OwnerOnly: true, ForCard: true})
	if err != nil || meta.Run.ID != runID {
		t.Fatalf("the owner's read: %v, meta.Run.ID = %v", err, meta.Run.ID)
	}
	_, meta, err = e.h.RunDetail(t.Context(), store.User{ID: other}, runID, RunDetailOptions{OwnerOnly: true, ForCard: true})
	if !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("a foreign viewer's read: %v, want ErrRunNotFound", err)
	}
	if meta.Run.ID != uuid.Nil {
		t.Fatalf("a failed read left meta.Run = %v, want the zero row", meta.Run.ID)
	}
}
