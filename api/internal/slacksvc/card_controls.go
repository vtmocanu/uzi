package slacksvc

import (
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// cardControls is what the live run card's action row offers (PRD #4846). It is computed by
// cardControlsOf in the same pass that reads the run, from the run context row the card renders,
// and read by cardBlocks. The zero value renders no action row.
type cardControls struct {
	// CancelRunID is the run the Cancel button names; the button's value carries it.
	CancelRunID uuid.UUID
	// Cancel is true when the card offers Cancel run.
	Cancel bool
	// A later milestone adds Extend here (its button needs the run's deadline and cap).
}

// cardControlConfig is the instance configuration the controls read: the process RUN_TIMEOUT
// fallback of a run with no frozen wall budget, and the RUN_WALL_CEILING that sizes the room an
// extension may use. The Cancel control reads neither.
type cardControlConfig struct {
	runTimeout     time.Duration
	runWallCeiling time.Duration
}

// cardControlsOf decides the controls of one card render. Cancel is offered on every card that is
// not final, whatever the run's kind, status or stop_kind. Whether a cancel can be applied is the
// run service's call, made under its locks (an eval trial, a result waiting on its worker and a run
// that finished in the meantime are refused there, each with its own copy).
//
// The unused parameters are the DTO the later controls compare with rc, the instant of that read
// and the instance configuration; the call site already passes them so Extend only adds a body.
func cardControlsOf(rc store.GetSlackRunContextRow, _ apitypes.RunDTO, _ time.Time, _ cardControlConfig) cardControls {
	if apitypes.IsTerminalRunStatus(rc.Status) {
		return cardControls{}
	}
	return cardControls{CancelRunID: rc.ID, Cancel: true}
}
