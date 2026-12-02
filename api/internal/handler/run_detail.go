package handler

import (
	"errors"
	"time"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// RunDetailOptions carries the inputs GetRun used to read from the HTTP request, plus the
// card-read switches.
type RunDetailOptions struct {
	// ReconciliationBeforeGateRevision holds the raw values of the
	// reconciliation_before_gate_revision query parameter; HasReconciliationParam reports whether
	// the parameter was present at all. They are parsed (and 400-validated) only inside the
	// owner block, so status precedence matches the HTTP read: not found, then semantic 500s,
	// then the bad request; a non-owner admin with a bad value still reads the run.
	ReconciliationBeforeGateRevision []string
	HasReconciliationParam           bool
	// OwnerOnly reads through the owner-scoped run query even when the viewer is an admin.
	OwnerOnly bool
	// ForCard trims the read to what the Slack live run card projects. It skips these overlays,
	// which the card never reads or whose failure must not blank a card: the semantic gate and
	// drift, completion-pending, the milestone reconciliation audit, the reset-state digest,
	// the disk size (overlayRunDiskSize), failed-run salvage (overlayRunSalvage), the
	// landing-state capture lookup, live milestone lanes (MilestonesLive), Codex account
	// actions (overlayCodexAccountActions) and forge-origin cooldowns
	// (overlayRunForgeOriginCooldowns). It keeps progress and revising, the current activity and
	// phase, the now note, lead config, queue reasons, usage and publication intents.
	ForCard bool
}

// RunDetailMeta describes one RunDetail read.
type RunDetailMeta struct {
	// ReadAt is the clock reading RunDetail used for the milestones-live derivation, exposed so
	// the card's budget computation uses the same instant.
	ReadAt time.Time
	// Run is the run row the DTO was built from: the same single read, so a caller that draws
	// controls from the row (the Slack live run card) sees exactly the state the DTO shows. It is
	// the zero row when RunDetail returned before reading one (a not-found or failed read).
	Run store.Run
}

// ErrRunNotFound is returned by RunDetail when the run does not exist or is not visible to the viewer.
var ErrRunNotFound = errors.New("run not found")

// ErrRunDetailBadRequest is a caller input error; Msg is the text GetRun answers with.
type ErrRunDetailBadRequest struct{ Msg string }

func (e ErrRunDetailBadRequest) Error() string { return e.Msg }

// ErrRunDetailInternal is a server-side failure; Msg is the text GetRun answers with.
type ErrRunDetailInternal struct {
	Msg   string
	Cause error
}

func (e ErrRunDetailInternal) Error() string {
	if e.Cause != nil {
		return e.Msg + ": " + e.Cause.Error()
	}
	return e.Msg
}

func (e ErrRunDetailInternal) Unwrap() error { return e.Cause }
