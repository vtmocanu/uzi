package handler

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4846 m3 (unit 3b): RunDetailMeta.Run is the run row the DTO was built from, so the Slack live
// run card draws its controls from exactly the state the DTO shows. Skipped unless
// UZI_TEST_DATABASE_URL is set (./e2e/run-store-it.sh).

// runContextDiffs names every field on which the Slack notifier's run context row (the real
// GetSlackRunContext query) and the run row of a card read differ, among the fields the card's
// agreement gate (slacksvc cardRowAgrees) compares: status, hold_reason, status_since, started_at,
// budget_wall_seconds, budget_extension_seconds, budget_paused_seconds, budget_finalize_seconds,
// kind and interactive. The gate withholds the card's controls whenever the two differ, so the two
// queries have to agree on a run nothing wrote to between the reads.
func runContextDiffs(rc store.GetSlackRunContextRow, row store.Run) []string {
	var diff []string
	check := func(name string, same bool) {
		if !same {
			diff = append(diff, name)
		}
	}
	sameText := func(a, b pgtype.Text) bool { return a.Valid == b.Valid && (!a.Valid || a.String == b.String) }
	sameInt4 := func(a, b pgtype.Int4) bool { return a.Valid == b.Valid && (!a.Valid || a.Int32 == b.Int32) }
	sameTime := func(a, b pgtype.Timestamptz) bool { return a.Valid == b.Valid && (!a.Valid || a.Time.Equal(b.Time)) }
	check("status", rc.Status == row.Status)
	check("hold_reason", sameText(rc.HoldReason, row.HoldReason))
	check("status_since", sameTime(rc.StatusSince, row.StatusSince))
	check("started_at", sameTime(rc.StartedAt, row.StartedAt))
	check("budget_wall_seconds", sameInt4(rc.BudgetWallSeconds, row.BudgetWallSeconds))
	check("budget_extension_seconds", rc.BudgetExtensionSeconds == row.BudgetExtensionSeconds)
	check("budget_paused_seconds", rc.BudgetPausedSeconds == row.BudgetPausedSeconds)
	check("budget_finalize_seconds", rc.BudgetFinalizeSeconds == row.BudgetFinalizeSeconds)
	check("kind", rc.Kind == row.Kind)
	check("interactive", rc.Interactive == row.Interactive)
	return diff
}

// wantRunContextAgrees reads the run context the way the Slack notifier does and fails when it
// differs from the card read's run row (meta.Run) on any field of the gate. The caller makes no write
// between the card read that produced meta and this call.
func wantRunContextAgrees(t *testing.T, e *leadOverlayEnv, runID uuid.UUID, meta RunDetailMeta) {
	t.Helper()
	rc, err := store.New(e.pool).GetSlackRunContext(t.Context(), runID)
	if err != nil {
		t.Fatalf("GetSlackRunContext: %v", err)
	}
	if diff := runContextDiffs(rc, meta.Run); len(diff) != 0 {
		t.Fatalf("the run context row and meta.Run differ on %v of an unchanged run:\n run context: status %q hold %+v since %+v started %+v wall %+v ext %d paused %d finalize %d kind %q interactive %v\n meta.Run:    status %q hold %+v since %+v started %+v wall %+v ext %d paused %d finalize %d kind %q interactive %v",
			diff,
			rc.Status, rc.HoldReason, rc.StatusSince, rc.StartedAt, rc.BudgetWallSeconds, rc.BudgetExtensionSeconds, rc.BudgetPausedSeconds, rc.BudgetFinalizeSeconds, rc.Kind, rc.Interactive,
			meta.Run.Status, meta.Run.HoldReason, meta.Run.StatusSince, meta.Run.StartedAt, meta.Run.BudgetWallSeconds, meta.Run.BudgetExtensionSeconds, meta.Run.BudgetPausedSeconds, meta.Run.BudgetFinalizeSeconds, meta.Run.Kind, meta.Run.Interactive)
	}
}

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

	// The Slack agreement gate depends on the card read's row and the notifier's run context row
	// being the same on a run nothing wrote to between the two reads: here a running run with a wall.
	wantRunContextAgrees(t, e, runID, meta)

	// The control: a write that lands after the card read makes the two differ, on exactly the fields it
	// changed, so the check above can fail.
	cliMustExec(t, e.pool, `UPDATE runs SET budget_extension_seconds=3600, status='paused', hold_reason='budget_exhausted', status_since=now() WHERE id=$1`, runID)
	later, err := store.New(e.pool).GetSlackRunContext(t.Context(), runID)
	if err != nil {
		t.Fatalf("GetSlackRunContext after the write: %v", err)
	}
	want := []string{"status", "hold_reason", "status_since", "budget_extension_seconds"}
	if got := runContextDiffs(later, meta.Run); !slices.Equal(got, want) {
		t.Errorf("after a write the run context differs from the earlier card read on %v, want %v", got, want)
	}

	// The next read sees the park, in the row and the DTO alike, and agrees with the run context again.
	dto2, meta2, err := h.RunDetail(t.Context(), e.viewer, runID, RunDetailOptions{OwnerOnly: true, ForCard: true})
	if err != nil {
		t.Fatalf("second card read: %v", err)
	}
	if meta2.Run.Status != "paused" || !meta2.Run.HoldReason.Valid || meta2.Run.HoldReason.String != "budget_exhausted" || dto2.Status != "paused" || meta2.Run.BudgetExtensionSeconds != 3600 {
		t.Errorf("second read: meta.Run %q hold %+v ext %d, DTO %q", meta2.Run.Status, meta2.Run.HoldReason, meta2.Run.BudgetExtensionSeconds, dto2.Status)
	}
	// A wall park.
	wantRunContextAgrees(t, e, runID, meta2)
}

// The agreement holds for the other states the gate sees: a run with no wall (NULL budget_wall_seconds),
// an interactive run and a park that has a hold reason and a status_since of its own.
func TestRunDetailMetaRunAgreesWithTheRunContextLiveDB(t *testing.T) {
	e := newLeadOverlayEnv(t)
	h := e.h
	h.now = func() time.Time { return time.Now().UTC().Truncate(time.Second) }

	for _, tc := range []struct {
		name string
		sql  string
		want func(t *testing.T, row store.Run)
	}{
		{
			name: "a running run with no wall",
			sql:  `UPDATE runs SET budget_wall_seconds = NULL, budget_paused_seconds = 45 WHERE id=$1`,
			want: func(t *testing.T, row store.Run) {
				if row.BudgetWallSeconds.Valid || row.BudgetPausedSeconds != 45 {
					t.Errorf("meta.Run wall %+v paused %d, want a NULL wall and 45", row.BudgetWallSeconds, row.BudgetPausedSeconds)
				}
			},
		},
		{
			name: "a running interactive run",
			sql:  `UPDATE runs SET interactive = true, budget_extension_seconds = 1800 WHERE id=$1`,
			want: func(t *testing.T, row store.Run) {
				if !row.Interactive || row.BudgetExtensionSeconds != 1800 {
					t.Errorf("meta.Run interactive %v extension %d, want true and 1800", row.Interactive, row.BudgetExtensionSeconds)
				}
			},
		},
		{
			name: "a park at the wall with an extension",
			sql: `UPDATE runs SET status = 'paused', hold_reason = 'budget_exhausted', budget_extension_seconds = 900,
				budget_finalize_seconds = 60, status_since = now() - interval '3 minutes' WHERE id=$1`,
			want: func(t *testing.T, row store.Run) {
				if row.Status != "paused" || !row.HoldReason.Valid || row.HoldReason.String != "budget_exhausted" || !row.StatusSince.Valid ||
					row.BudgetExtensionSeconds != 900 || row.BudgetFinalizeSeconds != 60 || !row.BudgetWallSeconds.Valid {
					t.Errorf("meta.Run = status %q hold %+v since %+v ext %d finalize %d wall %+v, want a wall park with 900 / 60",
						row.Status, row.HoldReason, row.StatusSince, row.BudgetExtensionSeconds, row.BudgetFinalizeSeconds, row.BudgetWallSeconds)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID := seedCardRun(t, e, "running", "ok", `["m2"]`, false)
			cliMustExec(t, e.pool, tc.sql, runID)

			_, meta, err := h.RunDetail(t.Context(), e.viewer, runID, RunDetailOptions{OwnerOnly: true, ForCard: true})
			if err != nil {
				t.Fatalf("card read: %v", err)
			}
			tc.want(t, meta.Run)
			wantRunContextAgrees(t, e, runID, meta)
		})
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
