package workersvc

import (
	"errors"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pushbroker"
)

// How the three publication services (the live checkpoint publish, held publication and terminal
// preservation) answer the broker's disk scratch (issue #4910, D4).
//
// The broker's pre-send scratch failures come in two classes:
//
//   - busy: ErrScratchExhausted (ErrScratchDegraded is the same refusal while the boot accounting is
//     degraded), ErrScratchRequestBudget and ErrFetchedPackTooLarge, and ErrScratchRefusalUnreported,
//     which wraps whichever of them go-git swallowed. They are capacity or deterministic-size
//     refusals: nothing was sent, and the caller is told to come back (live: the benign "busy" skip;
//     held and terminal: ErrBrokerScratchBusy, the slot refusal's own 429).
//   - I/O: ErrScratchIO, a disk fault. It is transient (live: the 5xx of the fetch class; held and
//     terminal: the retryable forge_unavailable refusal), and it is never a stored refusal.
//
// Precedence is the point of this file. A latched disk error reaches a caller as
// errors.Join(ErrScratchIO, err), so errors.Is still matches whatever err matched (ErrPackInvalid,
// ErrCIConfigGuard, ErrNotDescendant, ErrTerminalPriorMoved ...): a consumer that tested a definitive
// sentinel first would store a refusal for what was a transient fault. Every consumer therefore
// asks brokerScratchClassOf BEFORE any definitive sentinel, busy first, then I/O. A context error
// never carries either class (the broker returns it unchanged), so the cancellation precedence of
// #4223 is untouched.

// ErrBrokerScratchBusy is what PublishHeld and PublishTerminal return when the broker's scratch was
// refused (the busy class above) during the preparation. It is returned BEFORE the invoke marker and
// the terminal binding are written, so a refused request leaves no row and no marker, and the
// handlers answer it exactly as they answer a request that found no upload slot.
var ErrBrokerScratchBusy = errors.New("broker scratch is busy")

// brokerScratchClass is which scratch class, if any, a broker error belongs to.
type brokerScratchClass uint8

const (
	brokerScratchNone brokerScratchClass = iota
	brokerScratchBusy
	brokerScratchIO
)

// brokerScratchClassOf classifies err, busy before I/O. A nil error and every error without a
// scratch sentinel are brokerScratchNone.
func brokerScratchClassOf(err error) brokerScratchClass {
	switch {
	case err == nil:
		return brokerScratchNone
	case errors.Is(err, pushbroker.ErrScratchExhausted),
		errors.Is(err, pushbroker.ErrScratchRequestBudget),
		errors.Is(err, pushbroker.ErrFetchedPackTooLarge):
		return brokerScratchBusy
	case errors.Is(err, pushbroker.ErrScratchIO):
		return brokerScratchIO
	}
	return brokerScratchNone
}

// logBrokerScratchRefusal logs a busy-class refusal with fixed tokens and ids only, never the
// error's text. A per-request budget or fetched-object-cap refusal is deterministic for its input
// (the same upload is refused on every attempt), so it logs at WARN and carries the repository's
// UUID for the operator. A degraded refusal adds scratch_degraded=true to its line and nothing
// else: the wire answer is the one every busy refusal gets. A refusal of the shared total is the
// ordinary load answer and logs at INFO.
func logBrokerScratchRefusal(path string, runID uuid.UUID, repoID pgtype.UUID, err error) {
	attrs := []any{"path", path, "run_id", runID.String(), "repo_id", brokerRepoID(repoID)}
	switch {
	case errors.Is(err, pushbroker.ErrScratchRequestBudget):
		slog.Warn(scratchRefusalMsg, append(attrs, "reason", "request_budget")...)
	case errors.Is(err, pushbroker.ErrFetchedPackTooLarge):
		slog.Warn(scratchRefusalMsg, append(attrs, "reason", "fetched_object_cap")...)
	case errors.Is(err, pushbroker.ErrScratchDegraded):
		slog.Warn(scratchRefusalMsg, append(attrs, "reason", "exhausted", "scratch_degraded", true)...)
	default:
		slog.Info(scratchRefusalMsg, append(attrs, "reason", "exhausted")...)
	}
}

// scratchRefusalMsg is the message of the line above. It deliberately does not start with "broker ",
// which is the prefix of the publication phase log's events (publish_trace.go).
const scratchRefusalMsg = "push broker scratch refused the request"

// brokerRepoID renders a run's repository id for a log line; empty for a run without one.
func brokerRepoID(id pgtype.UUID) string {
	if !id.Valid {
		return ""
	}
	return uuid.UUID(id.Bytes).String()
}
