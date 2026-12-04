package workersvc

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// The value of the Slack run card's Extend button (PRD #4846). Slack limits a button's value, so
// the press carries a compact, canonical JSON object that names the run and the state of the run
// the card was drawn against, and the press is accepted only while the locked run still matches
// it. ExtendFromCard (card_extend.go) is the consumer. A card is meant to be drawn from
// CardExtendSnapshotFor and CardExtendStepSeconds; the press recomputes the step with
// CardExtendStepSeconds and compares the snapshot field by field with the locked run
// (cardExtendSnapshotMatches). Render and press run at different times, so they can disagree, and
// a press that does is refused: ErrExtendStale, or the more specific refusal ExtendFromCard
// documents (ErrExtendModeChanged, ErrExtensionLimitReached, ErrExtendDisabled).

// ErrCardValueInvalid is what DecodeCardExtendValue returns for a value that is not exactly the
// canonical encoding of a valid snapshot. Nothing about the press is trusted then.
var ErrCardValueInvalid = errors.New("the card control's value is not valid")

const (
	// CardExtendModeActive is the snapshot of a running run: the card quotes its wall-clock
	// deadline and extends it in place.
	CardExtendModeActive = "active"
	// CardExtendModeWallPark is the snapshot of a run parked at its time budget (paused, hold
	// budget_exhausted): the card extends it and resumes it.
	CardExtendModeWallPark = "wall_park"

	// CardExtendValueMaxBytes is the longest value a card control may carry.
	CardExtendValueMaxBytes = 200
	// CardExtendMinSeconds and CardExtendMaxSeconds bound one card Extend's step: the web floor
	// of an extension, and one hour.
	CardExtendMinSeconds = 60
	CardExtendMaxSeconds = 3600

	cardExtendTokenVersion = "1"
	cardExtendTagActive    = "a"
	cardExtendTagWallPark  = "w"
	// cardExtendTimeLayout renders a timestamp at the precision PostgreSQL stores, in UTC.
	cardExtendTimeLayout = "2006-01-02T15:04:05.000000Z07:00"
	// cardExtendNanosPrefix marks a wall that is the service's RUN_TIMEOUT in nanoseconds, the
	// wall of a run whose budget_wall_seconds is NULL.
	cardExtendNanosPrefix = "g"
)

// CardExtendSnapshot is the state of a run a card's Extend was drawn against.
type CardExtendSnapshot struct {
	// Mode is CardExtendModeActive or CardExtendModeWallPark.
	Mode string
	// Ext is runs.budget_extension_seconds.
	Ext int32
	// StartedAt is runs.started_at (active mode).
	StartedAt time.Time
	// StatusSince is runs.status_since (wall-park mode): the park's own timestamp.
	StatusSince time.Time
	// WallSeconds is runs.budget_wall_seconds, nil when the column is NULL (active mode).
	WallSeconds *int32
	// RunTimeoutNanos is the service's RUN_TIMEOUT in nanoseconds when WallSeconds is nil, the wall
	// the run's deadline falls back to; it is zero when WallSeconds is set (active mode).
	RunTimeoutNanos int64
	// PausedSeconds is runs.budget_paused_seconds and FinalizeSeconds runs.budget_finalize_seconds
	// (active mode).
	PausedSeconds, FinalizeSeconds int32
	// Secs is the step the card offered, in [CardExtendMinSeconds, CardExtendMaxSeconds].
	Secs int
}

// CardExtendStepSeconds is the step a card's Extend offers and a press re-derives:
// min(one hour, the instance's per-request cap, the room left under the total-time limit).
// It is meant for both the renderer and the press; they run at different times, against
// possibly different rows and caps, and a press whose step differs from the card's is refused
// (ErrExtendStale, or the more specific refusal ExtendFromCard documents: ErrExtendModeChanged,
// ErrExtensionLimitReached, ErrExtendDisabled).
func CardExtendStepSeconds(run store.Run, capSeconds int, runTimeout, wallCeiling time.Duration) int {
	return min(CardExtendMaxSeconds, capSeconds,
		ExtensionRoomSeconds(run.BudgetWallSeconds, run.BudgetExtensionSeconds, run.BudgetFinalizeSeconds, runTimeout, wallCeiling))
}

// CardExtendSnapshotFor is the snapshot a card is drawn against: the active snapshot of a running
// run that has started, the wall-park snapshot of a run paused with hold budget_exhausted, and
// false for any other run. A NULL wall is recorded as runTimeout, the wall the deadline falls
// back to, so a press under another RUN_TIMEOUT does not match.
func CardExtendSnapshotFor(run store.Run, runTimeout time.Duration, secs int) (CardExtendSnapshot, bool) {
	switch {
	case run.Status == "running":
		if !run.StartedAt.Valid {
			return CardExtendSnapshot{}, false
		}
		snap := CardExtendSnapshot{
			Mode:            CardExtendModeActive,
			Ext:             run.BudgetExtensionSeconds,
			StartedAt:       run.StartedAt.Time,
			PausedSeconds:   run.BudgetPausedSeconds,
			FinalizeSeconds: run.BudgetFinalizeSeconds,
			Secs:            secs,
		}
		if run.BudgetWallSeconds.Valid && run.BudgetWallSeconds.Int32 > 0 {
			wall := run.BudgetWallSeconds.Int32
			snap.WallSeconds = &wall
		} else {
			snap.RunTimeoutNanos = int64(runTimeout)
		}
		return snap, true
	case isBudgetExhaustedWallPark(run):
		if !run.StatusSince.Valid {
			return CardExtendSnapshot{}, false
		}
		return CardExtendSnapshot{
			Mode:        CardExtendModeWallPark,
			Ext:         run.BudgetExtensionSeconds,
			StatusSince: run.StatusSince.Time,
			Secs:        secs,
		}, true
	default:
		return CardExtendSnapshot{}, false
	}
}

// isBudgetExhaustedWallPark reports whether run is parked at its wall-clock budget.
func isBudgetExhaustedWallPark(run store.Run) bool {
	return run.Status == "paused" && run.HoldReason.Valid && run.HoldReason.String == "budget_exhausted"
}

// EncodeCardExtendValue renders the card control's value for runID: the canonical JSON object
//
//	{"run_id":"<uuid>","mode":"active","ext":<int>,"dl":"<token>","secs":<int>}
//
// with exactly those keys in that order. dl is the unpadded URL-safe base64 of a pipe-separated
// token: 1|a|<started_at>|<wall>|<paused>|<finalize> for an active snapshot (wall is the seconds
// of budget_wall_seconds, or g<nanoseconds of RUN_TIMEOUT> when the column is NULL) and
// 1|w|<status_since> for a wall park, timestamps in UTC to the microsecond. It returns ok=false
// for a snapshot that is not valid (an unknown mode, a negative count, a step outside
// [CardExtendMinSeconds, CardExtendMaxSeconds], a NULL wall without a RUN_TIMEOUT) and for a
// value longer than CardExtendValueMaxBytes: such a card offers no Extend.
func EncodeCardExtendValue(runID uuid.UUID, snap CardExtendSnapshot) (string, bool) {
	v, err := canonicalCardExtendValue(runID, snap)
	if err != nil || len(v) > CardExtendValueMaxBytes {
		return "", false
	}
	return v, true
}

// DecodeCardExtendValue parses a card control's value. It accepts exactly the bytes
// EncodeCardExtendValue produces for the snapshot it returns: a value of at most
// CardExtendValueMaxBytes that is one JSON object with only the known fields, whose dl token
// decodes strictly with the exact field count, version 1 and a tag that agrees with mode, whose
// integers are canonical, whose step is within [CardExtendMinSeconds, CardExtendMaxSeconds], and
// which equals its own canonical re-encoding byte for byte (so case-variant or duplicate keys,
// whitespace and non-canonical uuids and integers are refused). Every failure is
// ErrCardValueInvalid.
func DecodeCardExtendValue(raw string) (uuid.UUID, CardExtendSnapshot, error) {
	if len(raw) > CardExtendValueMaxBytes {
		return uuid.Nil, CardExtendSnapshot{}, fmt.Errorf("%w: %d bytes", ErrCardValueInvalid, len(raw))
	}
	var wire struct {
		RunID string `json:"run_id"`
		Mode  string `json:"mode"`
		Ext   int32  `json:"ext"`
		Dl    string `json:"dl"`
		Secs  int    `json:"secs"`
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		return uuid.Nil, CardExtendSnapshot{}, fmt.Errorf("%w: %w", ErrCardValueInvalid, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return uuid.Nil, CardExtendSnapshot{}, fmt.Errorf("%w: data after the object", ErrCardValueInvalid)
	}
	runID, err := uuid.Parse(wire.RunID)
	if err != nil {
		return uuid.Nil, CardExtendSnapshot{}, fmt.Errorf("%w: run_id: %w", ErrCardValueInvalid, err)
	}
	snap := CardExtendSnapshot{Mode: wire.Mode, Ext: wire.Ext, Secs: wire.Secs}
	if err := parseCardExtendToken(wire.Dl, &snap); err != nil {
		return uuid.Nil, CardExtendSnapshot{}, fmt.Errorf("%w: dl: %w", ErrCardValueInvalid, err)
	}
	canonical, err := canonicalCardExtendValue(runID, snap)
	if err != nil {
		return uuid.Nil, CardExtendSnapshot{}, err
	}
	if canonical != raw {
		return uuid.Nil, CardExtendSnapshot{}, fmt.Errorf("%w: not the canonical encoding", ErrCardValueInvalid)
	}
	return runID, snap, nil
}

// canonicalCardExtendValue is the one encoder: it validates snap and renders the canonical value.
func canonicalCardExtendValue(runID uuid.UUID, snap CardExtendSnapshot) (string, error) {
	if snap.Secs < CardExtendMinSeconds || snap.Secs > CardExtendMaxSeconds {
		return "", fmt.Errorf("%w: step %d outside [%d, %d]", ErrCardValueInvalid, snap.Secs, CardExtendMinSeconds, CardExtendMaxSeconds)
	}
	if snap.Ext < 0 {
		return "", fmt.Errorf("%w: negative extension", ErrCardValueInvalid)
	}
	var token string
	switch snap.Mode {
	case CardExtendModeActive:
		wall, err := cardExtendWallField(snap)
		if err != nil {
			return "", err
		}
		started, err := cardExtendTime(snap.StartedAt)
		if err != nil {
			return "", err
		}
		if snap.PausedSeconds < 0 || snap.FinalizeSeconds < 0 {
			return "", fmt.Errorf("%w: negative paused or finalize seconds", ErrCardValueInvalid)
		}
		token = strings.Join([]string{cardExtendTokenVersion, cardExtendTagActive, started, wall,
			strconv.FormatInt(int64(snap.PausedSeconds), 10), strconv.FormatInt(int64(snap.FinalizeSeconds), 10)}, "|")
	case CardExtendModeWallPark:
		since, err := cardExtendTime(snap.StatusSince)
		if err != nil {
			return "", err
		}
		token = strings.Join([]string{cardExtendTokenVersion, cardExtendTagWallPark, since}, "|")
	default:
		return "", fmt.Errorf("%w: unknown mode %q", ErrCardValueInvalid, snap.Mode)
	}
	// The pieces are a uuid, one of two fixed mode names, decimal integers and unpadded URL-safe
	// base64, none of which needs JSON escaping, so the object is spelled out and its key order is
	// fixed by construction.
	return `{"run_id":"` + runID.String() + `","mode":"` + snap.Mode + `","ext":` + strconv.FormatInt(int64(snap.Ext), 10) +
		`,"dl":"` + base64.RawURLEncoding.EncodeToString([]byte(token)) + `","secs":` + strconv.Itoa(snap.Secs) + `}`, nil
}

// cardExtendWallField renders the wall of an active snapshot: the seconds of a set
// budget_wall_seconds, or g<RUN_TIMEOUT nanoseconds> for a NULL one.
func cardExtendWallField(snap CardExtendSnapshot) (string, error) {
	if snap.WallSeconds != nil {
		if *snap.WallSeconds <= 0 {
			return "", fmt.Errorf("%w: non-positive wall", ErrCardValueInvalid)
		}
		return strconv.FormatInt(int64(*snap.WallSeconds), 10), nil
	}
	if snap.RunTimeoutNanos <= 0 {
		return "", fmt.Errorf("%w: a NULL wall needs the run timeout", ErrCardValueInvalid)
	}
	return cardExtendNanosPrefix + strconv.FormatInt(snap.RunTimeoutNanos, 10), nil
}

// cardExtendTime renders t at the stored precision in UTC; a year outside 1..9999 does not
// survive the layout.
func cardExtendTime(t time.Time) (string, error) {
	t = t.UTC()
	if t.Year() < 1 || t.Year() > 9999 {
		return "", fmt.Errorf("%w: timestamp year %d", ErrCardValueInvalid, t.Year())
	}
	return t.Format(cardExtendTimeLayout), nil
}

// parseCardExtendToken decodes dl into snap, which already carries the mode. It checks the base64
// strictly, the field count, the version and that the tag names the mode; the caller's canonical
// re-encoding check refuses everything that is not byte-exact.
func parseCardExtendToken(dl string, snap *CardExtendSnapshot) error {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(dl)
	if err != nil {
		return err
	}
	fields := strings.Split(string(raw), "|")
	if len(fields) < 2 || fields[0] != cardExtendTokenVersion {
		return errors.New("unknown token version")
	}
	switch snap.Mode {
	case CardExtendModeActive:
		if len(fields) != 6 || fields[1] != cardExtendTagActive {
			return errors.New("not an active token")
		}
		started, err := parseCardExtendTime(fields[2])
		if err != nil {
			return err
		}
		snap.StartedAt = started
		if strings.HasPrefix(fields[3], cardExtendNanosPrefix) {
			nanos, err := parseCardExtendInt(strings.TrimPrefix(fields[3], cardExtendNanosPrefix), 64)
			if err != nil {
				return err
			}
			snap.RunTimeoutNanos = nanos
		} else {
			wall, err := parseCardExtendInt32(fields[3])
			if err != nil {
				return err
			}
			snap.WallSeconds = &wall
		}
		if snap.PausedSeconds, err = parseCardExtendInt32(fields[4]); err != nil {
			return err
		}
		if snap.FinalizeSeconds, err = parseCardExtendInt32(fields[5]); err != nil {
			return err
		}
	case CardExtendModeWallPark:
		if len(fields) != 3 || fields[1] != cardExtendTagWallPark {
			return errors.New("not a wall-park token")
		}
		since, err := parseCardExtendTime(fields[2])
		if err != nil {
			return err
		}
		snap.StatusSince = since
	default:
		return fmt.Errorf("unknown mode %q", snap.Mode)
	}
	return nil
}

// parseCardExtendInt parses a canonical base-10 integer of the given width: no sign other than a
// leading minus on a non-zero value, no leading zeros.
func parseCardExtendInt(s string, bits int) (int64, error) {
	n, err := strconv.ParseInt(s, 10, bits)
	if err != nil {
		return 0, err
	}
	if strconv.FormatInt(n, 10) != s {
		return 0, fmt.Errorf("non-canonical integer %q", s)
	}
	return n, nil
}

// parseCardExtendInt32 is parseCardExtendInt for a value that must fit int32.
func parseCardExtendInt32(s string) (int32, error) {
	n, err := parseCardExtendInt(s, 32)
	if err != nil {
		return 0, err
	}
	if n < math.MinInt32 || n > math.MaxInt32 {
		return 0, fmt.Errorf("integer %q out of range", s)
	}
	return int32(n), nil
}

// parseCardExtendTime parses a timestamp in exactly the layout the encoder writes.
func parseCardExtendTime(s string) (time.Time, error) {
	t, err := time.Parse(cardExtendTimeLayout, s)
	if err != nil {
		return time.Time{}, err
	}
	if t.UTC().Format(cardExtendTimeLayout) != s {
		return time.Time{}, fmt.Errorf("non-canonical timestamp %q", s)
	}
	return t.UTC(), nil
}
