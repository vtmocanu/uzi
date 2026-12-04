package slacksvc

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// PRD #4846 m3 (unit 3b): which controls the live run card draws, decided from the run row the
// card was read from. The expected labels, values and keys are spelled out here from the contract;
// the Extend values are decoded with workersvc's decoder and compared field by field with the run.

const (
	// cardTestCap is an extension cap that never limits the step (a day in seconds).
	cardTestCap = 24 * 3600
	// cardTestWall is the frozen wall the extend fixtures run under.
	cardTestWall = 7200
	// cardRoomBaseline is the extension total at which no room is left, with the wall under the
	// 72-hour reserve and no finalize allowance: the total-time limit less the reserve and the
	// one-time stop allowance. An extension of cardRoomBaseline-N leaves N seconds of room.
	cardRoomBaseline = workersvc.MaxRunWallSeconds - 72*3600 - workersvc.WallParkFinalizeSeconds
)

var (
	cardTestRunTimeout = 4 * time.Hour
	cardTestCeiling    = 8 * time.Hour
)

// cardRowOf is the run row that agrees with rc on every field the card's controls are decided from.
func cardRowOf(rc store.GetSlackRunContextRow) store.Run {
	return store.Run{
		ID: rc.ID, UserID: rc.UserID, Status: rc.Status, HoldReason: rc.HoldReason, StatusSince: rc.StatusSince,
		StartedAt: rc.StartedAt, BudgetWallSeconds: rc.BudgetWallSeconds, BudgetExtensionSeconds: rc.BudgetExtensionSeconds,
		BudgetPausedSeconds: rc.BudgetPausedSeconds, BudgetFinalizeSeconds: rc.BudgetFinalizeSeconds,
		Kind: rc.Kind, Interactive: rc.Interactive,
	}
}

// withTestControls draws the controls of a row that agrees with rc onto v, as of cardRead.
func withTestControls(v cardView, rc store.GetSlackRunContextRow, capSecs int) cardView {
	cardControlsFor(cardRowOf(rc), capSecs, cardTestRunTimeout, cardTestCeiling, cardRead).applyTo(&v)
	return v
}

// extendRC is a running issue run whose deadline is deadlineIn after cardRead: a 2 h frozen wall
// plus ext seconds of extension.
func extendRC(deadlineIn time.Duration, ext int32) store.GetSlackRunContextRow {
	rc := cardRCUsage(cardRC())
	rc.BudgetWallSeconds = pgtype.Int4{Int32: cardTestWall, Valid: true}
	rc.BudgetExtensionSeconds = ext
	total := time.Duration(cardTestWall+int64(ext)) * time.Second
	rc.StartedAt = ts(cardRead.Add(deadlineIn - total))
	return rc
}

// wallParkRC is a run parked at its time budget, with ext seconds of extension.
func wallParkRC(ext int32) store.GetSlackRunContextRow {
	rc := extendRC(-time.Minute, ext)
	rc.Status = "paused"
	rc.HoldReason = pgtype.Text{String: "budget_exhausted", Valid: true}
	rc.StatusSince = ts(time.Date(2026, 11, 29, 14, 20, 0, 123456000, time.UTC))
	return rc
}

func TestCardExtendLabels(t *testing.T) {
	for _, tc := range []struct {
		secs   int
		resume bool
		want   string
	}{
		{3600, false, "Extend 1 h"},
		{3600, true, "Extend 1 h and resume"},
		{3540, false, "Extend 59 min"},
		{1800, false, "Extend 30 min"},
		{1500, false, "Extend 25 min"},
		{1500, true, "Extend 25 min and resume"},
		{1559, false, "Extend 25 min 59 s"},
		{1559, true, "Extend 25 min 59 s and resume"},
		{90, false, "Extend 1 min 30 s"},
		{61, true, "Extend 1 min 1 s and resume"},
		{60, false, "Extend 1 min"},
		{3599, false, "Extend 59 min 59 s"},
	} {
		if got := cardExtendLabel(tc.secs, tc.resume); got != tc.want {
			t.Errorf("cardExtendLabel(%d, %v) = %q, want %q", tc.secs, tc.resume, got, tc.want)
		}
	}
}

// decodeExtend decodes an Extend button's value and checks it names runID.
func decodeExtend(t *testing.T, runID uuid.UUID, value string) workersvc.CardExtendSnapshot {
	t.Helper()
	id, snap, err := workersvc.DecodeCardExtendValue(value)
	if err != nil || id != runID {
		t.Fatalf("the Extend value does not decode to run %v: %v, %v", runID, id, err)
	}
	return snap
}

func TestCardControlsFor(t *testing.T) {
	type want struct {
		cancel bool
		extend string // the label, or "" for no Extend
		mode   string
		secs   int
		wake   time.Duration // after cardRead, 0: none
	}
	issue := func(rc store.GetSlackRunContextRow) store.GetSlackRunContextRow { return rc }
	for _, tc := range []struct {
		name string
		rc   store.GetSlackRunContextRow
		cap  int
		want want
	}{
		{"far from the deadline: Cancel only, with a wake when the window opens", issue(extendRC(16*time.Minute, 0)), cardTestCap,
			want{cancel: true, wake: time.Minute}},
		{"a day from the deadline", issue(extendRC(24*time.Hour, 0)), cardTestCap,
			want{cancel: true, wake: 24*time.Hour - 15*time.Minute}},
		{"one second outside the window", issue(extendRC(15*time.Minute+time.Second, 0)), cardTestCap,
			want{cancel: true, wake: time.Second}},
		{"exactly at the window's edge", issue(extendRC(15*time.Minute, 0)), cardTestCap,
			want{cancel: true, extend: "Extend 1 h", mode: workersvc.CardExtendModeActive, secs: 3600}},
		{"near the deadline", issue(extendRC(10*time.Minute, 0)), cardTestCap,
			want{cancel: true, extend: "Extend 1 h", mode: workersvc.CardExtendModeActive, secs: 3600}},
		{"after the deadline, before the park", issue(extendRC(-time.Minute, 0)), cardTestCap,
			want{cancel: true, extend: "Extend 1 h", mode: workersvc.CardExtendModeActive, secs: 3600}},
		{"near the deadline of an extended run", issue(extendRC(5*time.Minute, 1200)), cardTestCap,
			want{cancel: true, extend: "Extend 1 h", mode: workersvc.CardExtendModeActive, secs: 3600}},
		{"a cap under an hour is the step", issue(extendRC(5*time.Minute, 0)), 1800,
			want{cancel: true, extend: "Extend 30 min", mode: workersvc.CardExtendModeActive, secs: 1800}},
		{"a cap that is not whole minutes", issue(extendRC(5*time.Minute, 0)), 90,
			want{cancel: true, extend: "Extend 1 min 30 s", mode: workersvc.CardExtendModeActive, secs: 90}},
		{"a cap under a minute offers nothing", issue(extendRC(5*time.Minute, 0)), 59, want{cancel: true}},
		{"cap 0: extending is off", issue(extendRC(5*time.Minute, 0)), 0, want{cancel: true}},
		{"room 1500 on an active run", issue(extendRC(5*time.Minute, cardRoomBaseline-1500)), cardTestCap,
			want{cancel: true, extend: "Extend 25 min", mode: workersvc.CardExtendModeActive, secs: 1500}},
		{"room 1559 on an active run", issue(extendRC(5*time.Minute, cardRoomBaseline-1559)), cardTestCap,
			want{cancel: true, extend: "Extend 25 min 59 s", mode: workersvc.CardExtendModeActive, secs: 1559}},
		{"room 59: the limit is reached", issue(extendRC(5*time.Minute, cardRoomBaseline-59)), cardTestCap, want{cancel: true}},
		{"no room left", issue(extendRC(5*time.Minute, cardRoomBaseline)), cardTestCap, want{cancel: true}},
		{"a wall park", wallParkRC(0), cardTestCap,
			want{cancel: true, extend: "Extend 1 h and resume", mode: workersvc.CardExtendModeWallPark, secs: 3600}},
		{"a wall park with room 1500", wallParkRC(cardRoomBaseline - 1500), cardTestCap,
			want{cancel: true, extend: "Extend 25 min and resume", mode: workersvc.CardExtendModeWallPark, secs: 1500}},
		{"a wall park with room 1559", wallParkRC(cardRoomBaseline - 1559), cardTestCap,
			want{cancel: true, extend: "Extend 25 min 59 s and resume", mode: workersvc.CardExtendModeWallPark, secs: 1559}},
		{"a wall park with cap 0", wallParkRC(0), 0, want{cancel: true}},
		{"a wall park with no room", wallParkRC(cardRoomBaseline), cardTestCap, want{cancel: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := cardRowOf(tc.rc)
			got := cardControlsFor(row, tc.cap, cardTestRunTimeout, cardTestCeiling, cardRead)
			if (got.CancelValue != "") != tc.want.cancel || (got.CancelValue != "" && got.CancelValue != `{"run_id":"`+row.ID.String()+`"}`) {
				t.Fatalf("Cancel value = %q, want present=%v for run %v", got.CancelValue, tc.want.cancel, row.ID)
			}
			if got.ExtendLabel != tc.want.extend || (got.ExtendValue != "") != (tc.want.extend != "") {
				t.Fatalf("Extend = %q (value %q), want label %q", got.ExtendLabel, got.ExtendValue, tc.want.extend)
			}
			if tc.want.extend != "" {
				snap := decodeExtend(t, row.ID, got.ExtendValue)
				if snap.Mode != tc.want.mode || snap.Secs != tc.want.secs || snap.Ext != tc.rc.BudgetExtensionSeconds {
					t.Fatalf("snapshot = %+v, want mode %s, %d s, extension %d", snap, tc.want.mode, tc.want.secs, tc.rc.BudgetExtensionSeconds)
				}
				if tc.want.mode == workersvc.CardExtendModeActive && !snap.StartedAt.Equal(tc.rc.StartedAt.Time) {
					t.Fatalf("the active snapshot's start %v differs from the run's %v", snap.StartedAt, tc.rc.StartedAt.Time)
				}
				if tc.want.mode == workersvc.CardExtendModeWallPark && !snap.StatusSince.Equal(tc.rc.StatusSince.Time) {
					t.Fatalf("the park snapshot's status_since %v differs from the run's %v", snap.StatusSince, tc.rc.StatusSince.Time)
				}
			}
			switch {
			case tc.want.wake == 0 && (!got.ExtendWakeAt.IsZero() || got.ExtendWakeKey != ""):
				t.Fatalf("unexpected wake %v %q", got.ExtendWakeAt, got.ExtendWakeKey)
			case tc.want.wake != 0:
				if !got.ExtendWakeAt.Equal(cardRead.Add(tc.want.wake)) {
					t.Fatalf("wake at %v, want %v", got.ExtendWakeAt, cardRead.Add(tc.want.wake))
				}
				deadline := tc.rc.StartedAt.Time.Add(time.Duration(cardTestWall+int64(tc.rc.BudgetExtensionSeconds)) * time.Second)
				wantKey := fmt.Sprintf("extend@%d|%d|%d", tc.rc.StartedAt.Time.UnixMicro(), tc.rc.BudgetExtensionSeconds, deadline.UnixMicro())
				if got.ExtendWakeKey != wantKey {
					t.Fatalf("wake key %q, want %q", got.ExtendWakeKey, wantKey)
				}
			}
		})
	}
}

func TestCardControlsForRefusals(t *testing.T) {
	const near = 5 * time.Minute
	edit := func(f func(*store.GetSlackRunContextRow)) store.GetSlackRunContextRow {
		rc := extendRC(near, 0)
		f(&rc)
		return rc
	}
	for _, tc := range []struct {
		name       string
		rc         store.GetSlackRunContextRow
		wantCancel bool
	}{
		{"an interactive run has no wall clock", edit(func(rc *store.GetSlackRunContextRow) { rc.Interactive = true }), true},
		{"an attestation hold", edit(func(rc *store.GetSlackRunContextRow) {
			rc.Status = "paused"
			rc.HoldReason = pgtype.Text{String: workersvc.HoldReasonBaseAttestationMissing, Valid: true}
		}), true},
		{"another hold", edit(func(rc *store.GetSlackRunContextRow) {
			rc.Status = "paused"
			rc.HoldReason = pgtype.Text{String: "iteration_budget_exhausted", Valid: true}
		}), true},
		{"a paused run with no hold", edit(func(rc *store.GetSlackRunContextRow) { rc.Status = "paused" }), true},
		{"a queued run", edit(func(rc *store.GetSlackRunContextRow) { rc.Status = "queued" }), true},
		{"a run waiting for a decision", edit(func(rc *store.GetSlackRunContextRow) { rc.Status = "awaiting_approval" }), true},
		{"a run that never started", edit(func(rc *store.GetSlackRunContextRow) { rc.StartedAt = pgtype.Timestamptz{} }), true},
		{"a chat run", edit(func(rc *store.GetSlackRunContextRow) { rc.Kind = runkind.Chat }), true},
		{"a job run", edit(func(rc *store.GetSlackRunContextRow) { rc.Kind = runkind.Job }), true},
		{"an eval trial has no controls at all", edit(func(rc *store.GetSlackRunContextRow) { rc.Kind = runkind.EvalTrial }), false},
		{"an eval holdout has no controls at all", edit(func(rc *store.GetSlackRunContextRow) { rc.Kind = runkind.EvalHoldout }), false},
		{"a completed run", edit(func(rc *store.GetSlackRunContextRow) { rc.Status = "completed" }), false},
		{"a failed run", edit(func(rc *store.GetSlackRunContextRow) { rc.Status = "failed" }), false},
		{"a cancelled run", edit(func(rc *store.GetSlackRunContextRow) { rc.Status = "cancelled" }), false},
		{"a terminal wall-park lookalike", edit(func(rc *store.GetSlackRunContextRow) {
			rc.Status = "cancelled"
			rc.HoldReason = pgtype.Text{String: "budget_exhausted", Valid: true}
		}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := cardControlsFor(cardRowOf(tc.rc), cardTestCap, cardTestRunTimeout, cardTestCeiling, cardRead)
			if got.ExtendValue != "" || got.ExtendLabel != "" || !got.ExtendWakeAt.IsZero() || got.ExtendWakeKey != "" {
				t.Fatalf("Extend or a wake was offered: %+v", got)
			}
			if (got.CancelValue != "") != tc.wantCancel {
				t.Fatalf("Cancel offered = %v, want %v", got.CancelValue != "", tc.wantCancel)
			}
		})
	}
}

// A running run without a start time has no deadline: no Extend and no wake. A NULL wall falls back
// to the instance's RUN_TIMEOUT, which the card's snapshot records.
func TestCardControlsForNullWallAndNoDeadline(t *testing.T) {
	rc := extendRC(5*time.Minute, 0)
	rc.StartedAt = pgtype.Timestamptz{}
	got := cardControlsFor(cardRowOf(rc), cardTestCap, cardTestRunTimeout, cardTestCeiling, cardRead)
	if got.ExtendValue != "" || got.ExtendWakeKey != "" || !got.ExtendWakeAt.IsZero() || got.CancelValue == "" {
		t.Fatalf("a run with no start: %+v, want Cancel only and no wake", got)
	}

	rc = extendRC(5*time.Minute, 0)
	rc.BudgetWallSeconds = pgtype.Int4{}
	rc.StartedAt = ts(cardRead.Add(5*time.Minute - cardTestRunTimeout)) // deadline from RUN_TIMEOUT
	got = cardControlsFor(cardRowOf(rc), cardTestCap, cardTestRunTimeout, cardTestCeiling, cardRead)
	if got.ExtendLabel != "Extend 1 h" {
		t.Fatalf("a NULL wall near RUN_TIMEOUT: %+v, want Extend 1 h", got)
	}
	if snap := decodeExtend(t, rc.ID, got.ExtendValue); snap.WallSeconds != nil || snap.RunTimeoutNanos != int64(cardTestRunTimeout) {
		t.Fatalf("snapshot = %+v, want a NULL wall and RUN_TIMEOUT %v", snap, cardTestRunTimeout)
	}
	// With no RUN_TIMEOUT to fall back on, the run has no deadline and no value can name its wall.
	if got := cardControlsFor(cardRowOf(rc), cardTestCap, 0, cardTestCeiling, cardRead); got.ExtendValue != "" || got.ExtendWakeKey != "" {
		t.Fatalf("a NULL wall without a RUN_TIMEOUT: %+v, want no Extend and no wake", got)
	}
}

func TestCardRowAgrees(t *testing.T) {
	rc := wallParkRC(600)
	rc.BudgetPausedSeconds, rc.BudgetFinalizeSeconds = 30, 120
	row := cardRowOf(rc)
	if !cardRowAgrees(rc, row) {
		t.Fatal("a row built from rc disagrees with it")
	}
	later := ts(rc.StatusSince.Time.Add(time.Microsecond))
	for name, mod := range map[string]func(*store.Run){
		"status":                func(r *store.Run) { r.Status = "running" },
		"hold reason":           func(r *store.Run) { r.HoldReason = pgtype.Text{String: "iteration_budget_exhausted", Valid: true} },
		"hold reason cleared":   func(r *store.Run) { r.HoldReason = pgtype.Text{} },
		"status since":          func(r *store.Run) { r.StatusSince = later },
		"status since cleared":  func(r *store.Run) { r.StatusSince = pgtype.Timestamptz{} },
		"started at":            func(r *store.Run) { r.StartedAt = ts(r.StartedAt.Time.Add(time.Microsecond)) },
		"started at cleared":    func(r *store.Run) { r.StartedAt = pgtype.Timestamptz{} },
		"wall":                  func(r *store.Run) { r.BudgetWallSeconds = pgtype.Int4{Int32: cardTestWall + 1, Valid: true} },
		"wall cleared":          func(r *store.Run) { r.BudgetWallSeconds = pgtype.Int4{} },
		"extension":             func(r *store.Run) { r.BudgetExtensionSeconds++ },
		"paused seconds":        func(r *store.Run) { r.BudgetPausedSeconds++ },
		"finalize seconds":      func(r *store.Run) { r.BudgetFinalizeSeconds++ },
		"kind":                  func(r *store.Run) { r.Kind = runkind.Task },
		"interactive":           func(r *store.Run) { r.Interactive = true },
		"hold reason, empty":    func(r *store.Run) { r.HoldReason = pgtype.Text{String: "", Valid: true} },
		"wall of zero, present": func(r *store.Run) { r.BudgetWallSeconds = pgtype.Int4{Valid: true} },
	} {
		t.Run(name, func(t *testing.T) {
			r := row
			mod(&r)
			if cardRowAgrees(rc, r) {
				t.Fatalf("a row whose %s differs still agrees", name)
			}
		})
	}
}

// ---- the renders ----

// cardControlsGolden renders the case with the controls of a row that agrees with rc, as of cardRead.
func cardControlsGolden(t *testing.T, name string, rc store.GetSlackRunContextRow, capSecs int) {
	t.Helper()
	dto := cardDTO()
	dto.Status = rc.Status
	renderGolden(t, name, withTestControls(projectCard(dto, rc, nil, cardRead), rc, capSecs))
}

func TestCardExtendGoldens(t *testing.T) {
	cases := []struct {
		name string
		rc   store.GetSlackRunContextRow
		cap  int
	}{
		{"extend_far", extendRC(40*time.Minute, 0), cardTestCap},
		{"extend_near", extendRC(10*time.Minute, 0), cardTestCap},
		{"extend_wall_park", wallParkRC(0), cardTestCap},
		{"extend_wall_park_room_1500", wallParkRC(cardRoomBaseline - 1500), cardTestCap},
		{"extend_active_room_1500", extendRC(10*time.Minute, cardRoomBaseline-1500), cardTestCap},
		{"extend_active_room_1559", extendRC(10*time.Minute, cardRoomBaseline-1559), cardTestCap},
		{"extend_cap_zero", extendRC(10*time.Minute, 0), 0},
		{"extend_attestation_hold", func() store.GetSlackRunContextRow {
			rc := extendRC(10*time.Minute, 0)
			rc.Status = "paused"
			rc.HoldReason = pgtype.Text{String: workersvc.HoldReasonBaseAttestationMissing, Valid: true}
			return rc
		}(), cardTestCap},
		{"extend_interactive", func() store.GetSlackRunContextRow {
			rc := extendRC(10*time.Minute, 0)
			rc.Interactive = true
			return rc
		}(), cardTestCap},
		{"extend_terminal", func() store.GetSlackRunContextRow {
			rc := extendRC(10*time.Minute, 0)
			rc.Status = "failed"
			return rc
		}(), cardTestCap},
		{"extend_eval_trial", func() store.GetSlackRunContextRow {
			rc := extendRC(10*time.Minute, 0)
			rc.Kind = runkind.EvalTrial
			return rc
		}(), cardTestCap},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { cardControlsGolden(t, c.name, c.rc, c.cap) })
	}
}

// The action row's shape: Extend first, primary and without a confirm dialog; Cancel run second,
// danger, behind its confirm dialog; at the existing position, after the plan and before the footer.
func TestCardActionRowOrderAndStyle(t *testing.T) {
	rc := extendRC(10*time.Minute, 0)
	blocks := mustBlocks(withTestControls(projectCard(cardDTO(), rc, nil, cardRead), rc, cardTestCap))
	btns := actionButtons(blocks)
	if len(btns) != 2 {
		t.Fatalf("want two buttons, got %d", len(btns))
	}
	ext, cancel := btns[0], btns[1]
	if ext.ActionID != "slack_card_extend" || ext.Text.Text != "Extend 1 h" || ext.Text.Type != slack.PlainTextType || ext.Style != slack.StylePrimary || ext.Confirm != nil {
		t.Fatalf("Extend = %q %q type %q style %q confirm %v", ext.ActionID, ext.Text.Text, ext.Text.Type, ext.Style, ext.Confirm)
	}
	if cancel.ActionID != "slack_card_cancel" || cancel.Text.Text != "Cancel run" || cancel.Style != slack.StyleDanger || cancel.Confirm == nil ||
		cancel.Confirm.Title.Text != "Cancel this run?" || cancel.Confirm.Deny.Text != "Keep running" {
		t.Fatalf("Cancel run = %+v", cancel)
	}
	n := len(blocks)
	if row, ok := blocks[n-2].(*slack.ActionBlock); !ok || row.BlockID != "card_actions" || len(row.Elements.ElementSet) != 2 {
		t.Fatalf("the action row must be the last block before the footer: %T at %d", blocks[n-2], n-2)
	}
	if f, ok := blocks[n-1].(*slack.ContextBlock); !ok || f.BlockID != "card_footer" {
		t.Fatalf("the footer must be last, got %T", blocks[n-1])
	}
	// The plan, when shown, is above the row.
	planAt, rowAt := -1, -1
	for i, b := range blocks {
		if _, ok := b.(planBlock); ok {
			planAt = i
		}
		if ab, ok := b.(*slack.ActionBlock); ok && ab.BlockID == "card_actions" {
			rowAt = i
		}
	}
	if planAt < 0 || planAt >= rowAt {
		t.Fatalf("the plan block must sit above the action row: plan %d, row %d", planAt, rowAt)
	}
	if cardFingerprint("f", blocks) == "" {
		t.Fatal("the card with the Extend button does not fingerprint")
	}
}

// The buttons feed the fingerprint: a card that gains, loses or relabels Extend re-edits.
func TestCardFingerprintCoversTheActionRow(t *testing.T) {
	fp := func(rc store.GetSlackRunContextRow, capSecs int) string {
		return fpOf(withTestControls(projectCard(cardDTO(), rc, nil, cardRead), rc, capSecs), fixedNonce)
	}
	far, near := fp(extendRC(40*time.Minute, 0), cardTestCap), fp(extendRC(10*time.Minute, 0), cardTestCap)
	step := fp(extendRC(10*time.Minute, cardRoomBaseline-1500), cardTestCap)
	park := fp(wallParkRC(0), cardTestCap)
	seen := map[string]string{}
	for name, f := range map[string]string{"far": far, "near": near, "room 1500": step, "park": park} {
		if other, dup := seen[f]; dup {
			t.Errorf("%s and %s share a fingerprint", name, other)
		}
		seen[f] = name
	}
	// Same state, same card.
	if again := fp(extendRC(10*time.Minute, 0), cardTestCap); again != near {
		t.Error("an unchanged card changed its fingerprint")
	}
}
