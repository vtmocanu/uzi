package slacksvc

import (
	"context"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// The live run card's owner controls (PRD #4846): which of Cancel run and Extend the card offers
// now. The card writer draws them from the run row the card's own read was made from
// (RunCardRowSource), and only while that row agrees with the notifier's run context row on every
// field the controls are decided from, so a button never carries a value for a state the card does
// not show. The decision itself is cardControlsFor, a pure function of the row, the instance's
// extension cap and run timeouts, and the instant the row was read.

// RunCardRowSource is the optional second half of a RunCardSource: the run row the DTO was built
// from, read once with it. The writer uses it in place of RunCard when the source has it. A source
// without it draws no controls at all, Cancel included, because a control is decided from the row
// and a row the card did not read cannot be told to agree with it.
type RunCardRowSource interface {
	RunCardRow(ctx context.Context, ownerID, runID uuid.UUID) (dto apitypes.RunDTO, readAt time.Time, row store.Run, err error)
}

// cardExtendOffer is how close to its deadline a running run has to be for the card to offer Extend.
// The service accepts a press a minute later than this (workersvc's cardExtendWindow), which is the
// minute a press may take to arrive.
const cardExtendOffer = 15 * time.Minute

// extendWakePrefix keys the WakeAt that re-renders a running card when its deadline comes within
// cardExtendOffer. The identity after it is the run's started_at, its extension total and its
// deadline, so a change to any of them is a new wake.
const extendWakePrefix = "extend@"

// cardControls is what the card offers: the Cancel run button's value (empty: no Cancel) and the
// Extend button's value and label (empty: no Extend). ExtendWakeAt and ExtendWakeKey are the quiet-run
// wake of an active run that is Extend-eligible apart from the window and whose window has not
// opened yet: when to re-render and the identity of that wake (zero and empty: none).
type cardControls struct {
	CancelValue string
	ExtendValue string
	ExtendLabel string

	ExtendWakeAt  time.Time
	ExtendWakeKey string
}

// cardRowAgrees reports whether the notifier's run context row and the run row the card was read
// from describe the same state of the run, on every field a control is decided from: the status and
// its hold, when the status began, when the run started, the wall budget, the extension, paused and
// finalize seconds, the kind and whether the run is interactive. The two are read at different
// moments, so an event landing between them makes them differ; the card then draws no controls.
func cardRowAgrees(rc store.GetSlackRunContextRow, row store.Run) bool {
	return rc.Status == row.Status &&
		sameText(rc.HoldReason, row.HoldReason) &&
		sameTime(rc.StatusSince, row.StatusSince) &&
		sameTime(rc.StartedAt, row.StartedAt) &&
		sameInt4(rc.BudgetWallSeconds, row.BudgetWallSeconds) &&
		rc.BudgetExtensionSeconds == row.BudgetExtensionSeconds &&
		rc.BudgetPausedSeconds == row.BudgetPausedSeconds &&
		rc.BudgetFinalizeSeconds == row.BudgetFinalizeSeconds &&
		rc.Kind == row.Kind &&
		rc.Interactive == row.Interactive
}

func sameText(a, b pgtype.Text) bool {
	return a.Valid == b.Valid && (!a.Valid || a.String == b.String)
}

func sameInt4(a, b pgtype.Int4) bool {
	return a.Valid == b.Valid && (!a.Valid || a.Int32 == b.Int32)
}

func sameTime(a, b pgtype.Timestamptz) bool {
	return a.Valid == b.Valid && (!a.Valid || a.Time.Equal(b.Time))
}

// cardControlsFor decides the card's controls from row, the run row the card was read from. capSecs
// is the instance's per-request extension cap (zero: extending is off), runTimeout and wallCeiling
// the instance's RUN_TIMEOUT and RUN_WALL_CEILING, and now the instant row was read.
//
// Cancel is offered on every non-terminal run except an eval trial or holdout, which its eval owns
// (workersvc.EvalControlsRun); such a run gets no control at all.
//
// Extend is offered when the run is wall-timed and not interactive, is not held on its base
// attestation, the cap and the room left under the total-time limit allow a step of at least
// workersvc.CardExtendMinSeconds, the step fits a button value, and either the run is running with a
// deadline at most cardExtendOffer away (an active Extend) or it is parked at its time budget (an
// Extend and resume). The step is workersvc.CardExtendStepSeconds, and the snapshot and the value
// are workersvc's, so the press can re-derive every one of them.
func cardControlsFor(row store.Run, capSecs int, runTimeout, wallCeiling time.Duration, now time.Time) cardControls {
	var c cardControls
	if apitypes.IsTerminalRunStatus(row.Status) {
		return c
	}
	if workersvc.EvalControlsRun(row.Kind) {
		return c
	}
	c.CancelValue = encodeCardCancelValue(row.ID)
	if !runkind.WallTimed(row.Kind) || row.Interactive || workersvc.IsBaseAttestationHeld(row) || capSecs <= 0 {
		return c
	}
	step := workersvc.CardExtendStepSeconds(row, capSecs, runTimeout, wallCeiling)
	if step < workersvc.CardExtendMinSeconds {
		return c
	}
	snap, ok := workersvc.CardExtendSnapshotFor(row, runTimeout, step)
	if !ok {
		return c
	}
	value, ok := workersvc.EncodeCardExtendValue(row.ID, snap)
	if !ok {
		return c
	}
	switch snap.Mode {
	case workersvc.CardExtendModeWallPark:
		c.ExtendValue, c.ExtendLabel = value, cardExtendLabel(step, true)
	case workersvc.CardExtendModeActive:
		deadline := workersvc.RunDeadline(row.StartedAt, row.BudgetWallSeconds, row.BudgetPausedSeconds, row.Kind, row.Interactive,
			row.Status, runTimeout, row.BudgetExtensionSeconds, row.BudgetFinalizeSeconds)
		if deadline == nil {
			return c
		}
		if deadline.Sub(now) <= cardExtendOffer {
			c.ExtendValue, c.ExtendLabel = value, cardExtendLabel(step, false)
			return c
		}
		if wake := deadline.Add(-cardExtendOffer); wake.After(now) {
			c.ExtendWakeAt = wake
			c.ExtendWakeKey = extendWakePrefix + strconv.FormatInt(row.StartedAt.Time.UnixMicro(), 10) + "|" +
				strconv.FormatInt(int64(row.BudgetExtensionSeconds), 10) + "|" + strconv.FormatInt(deadline.UnixMicro(), 10)
		}
	}
	return c
}

// cardExtendLabel is the Extend button's label for a step of secs seconds: "Extend 1 h" for an hour,
// "Extend N min" for a whole number of minutes, "Extend N min S s" otherwise. A park appends
// " and resume", for every step.
func cardExtendLabel(secs int, resume bool) string {
	var label string
	switch {
	case secs == 3600:
		label = "Extend 1 h"
	case secs%60 == 0:
		label = "Extend " + strconv.Itoa(secs/60) + " min"
	default:
		label = "Extend " + strconv.Itoa(secs/60) + " min " + strconv.Itoa(secs%60) + " s"
	}
	if resume {
		label += " and resume"
	}
	return label
}

// cardExtensionCap is the per-request extension cap right now: zero when no reader is wired or the
// read fails, which draws no Extend.
func (n *Notifier) cardExtensionCap(ctx context.Context) int {
	if n.extensionCap == nil {
		return 0
	}
	capSecs, err := n.extensionCap(ctx)
	if err != nil {
		return 0
	}
	return capSecs
}

// cardAgreeWakePrefix keys the wake that asks for the one re-read after a disagreement. The
// identity after it is the instant of the read that armed it, so a wake that already fired is never
// armed again; armAgreeRetry arms one only while the run has none pending, so a disagreement that
// lasts keeps one retry chain per run.
const cardAgreeWakePrefix = "card-agree@"

// cardControlsOf decides one pass's controls. A source that gave no row draws none and asks for
// nothing. A row that disagrees with the run context row draws none and arms a one-shot wake for one
// more pass after the telemetry floor, unless the run already has one pending (armAgreeRetry), so
// the card is not left without controls once the two read the same state again. The retry is a
// wake, not a hold on the run: a hold would delay every later mark of the run, a decision or
// terminal one included, up to the floor, whereas a wake only marks the run at status priority
// when it is due (decision and terminal marks outrank it) and can serve a pending lower one
// early. Like any pass that reads, its read restarts the telemetry floor, and a re-read that
// fails backs off like any failed pass, which a mark landing while the re-read is in flight, or a
// status mark landing during the backoff, can wait out. The quiet-run Extend wake
// (cardControls.ExtendWakeAt, through setExtendWake / clearExtendWake) is settled here, whatever
// the pass goes on to write: a run that is not running drops it; a row that agrees with the run
// context row arms the wake it asks for, or drops the pending one when it asks for none (the
// deadline is already inside the window, the run has no deadline, or it is no longer
// Extend-eligible), so an obsolete wake and its memo key do not outlive the state they were armed
// for; a row that disagrees, or no row, leaves a running run's wake as it is, because that pass
// decided nothing about the deadline.
func (n *Notifier) cardControlsOf(ctx context.Context, rc store.GetSlackRunContextRow, row store.Run, haveRow bool, readAt time.Time) cardControls {
	w := n.cards
	if rc.Status != "running" {
		w.clearExtendWake(rc.ID)
	}
	if !haveRow {
		return cardControls{}
	}
	if !cardRowAgrees(rc, row) {
		w.armAgreeRetry(rc.ID, readAt.Add(cardTelemetryFloor), cardAgreeWakePrefix+strconv.FormatInt(readAt.UnixMicro(), 10))
		return cardControls{}
	}
	ctl := cardControlsFor(row, n.cardExtensionCap(ctx), n.runTimeout, n.runWallCeiling, readAt)
	if ctl.ExtendWakeKey != "" {
		w.setExtendWake(rc.ID, ctl.ExtendWakeAt, ctl.ExtendWakeKey)
	} else {
		w.clearExtendWake(rc.ID)
	}
	return ctl
}

// applyTo sets the card view's action row from the controls.
func (c cardControls) applyTo(v *cardView) {
	v.CancelValue, v.ExtendValue, v.ExtendLabel = c.CancelValue, c.ExtendValue, c.ExtendLabel
}
