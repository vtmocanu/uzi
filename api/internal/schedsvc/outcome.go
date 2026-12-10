package schedsvc

import "github.com/google/uuid"

// Started records one run a fire actually created: the issue it fired for (nil IssueIID
// for an issue-less prompt schedule), the run it produced, and the issue/prompt title so
// the UI can pair the issue with its run without a second fetch (PRD #308).
type Started struct {
	LabelRemoved      bool
	LabelRemoveFailed bool
	SelectorLabel     string
	IssueIID          *int64
	RunID             uuid.UUID
	Title             string
	// WebURL is the forge issue's web URL snapshotted at fire time (PRD #411); empty for
	// prompt schedules and for skips that never fetched the issue.
	WebURL string
}

// Skip records one candidate without an acknowledged start, with a typed
// reason (never free text). IssueIID is nil for an issue-less prompt schedule; Title may
// be empty when the candidate's title was not fetched (a pre-check skip does not pay for
// an extra forge call just to label a skip).
type Skip struct {
	Detail   string // optional machine-readable reason detail
	IssueIID *int64
	Title    string
	Reason   SkipReason
	// WebURL is the forge issue's web URL snapshotted at fire time (PRD #411); empty for
	// prompt schedules and for skips that never fetched the issue.
	WebURL string
}

// CapacityCheck is the advisory owner-wide snapshot for a gated sweep.
type CapacityCheck struct {
	InFlight   int64 `json:"in_flight"`
	Limit      int   `json:"limit"`
	RoomNeeded int   `json:"room_needed"`
	Room       int   `json:"room"`
	Blocked    bool  `json:"blocked"`
}

// FireOutcome is the structured result of one schedule fire (PRD #308). It replaces the
// bare []uuid.UUID the fire path used to return, carrying enough per-candidate detail to
// render the schedules UI and to persist a last-fire summary in a later milestone.
//
// Invariant: Matched == len(Started) + len(Skips). Every candidate a fire considers lands
// in exactly one bucket — a run it started, or a skip with a reason — so the tally always
// balances (PRD #308 Decision 4). A transient per-candidate sweep failure is a
// fetch_failed Skip, not a dropped candidate.
type FireOutcome struct {
	Capacity *CapacityCheck
	// Matched is the number of candidates EXAMINED this fire: sweep = candidates the
	// backfill walk actually attempted (issue #416: the cap counts runs STARTED, so a
	// slot lost to a skip is refilled from the next eligible candidate, and Matched may
	// exceed max_issues — it counts attempts, not the cap), issue = 0/1 (1 once the
	// pinned issue is considered), prompt = 1 (the schedule itself is the single candidate
	// whenever a fire is attempted).
	Matched int
	// Capped is set only by a sweep whose effective cap is present and the repo has more
	// ELIGIBLE open issues than the SCAN WINDOW (max_issues + backfillHeadroom) reached
	// (issue #416 widened the fetch, so "truncated" now means "beyond backfill's reach";
	// issue #1543 filters eligibility before the window), so the "newer issues not
	// reached" hint can be factual. Always false for issue/prompt and for a sweep with a
	// NULL effective cap (an ungated NULL cap fetches everything and cannot truncate).
	Capped bool
	// IneligibleMatched is set by label sweeps only (issue #1543): the number of open
	// issues matching the selector but not eligible (neither carrying the configured uzi
	// label nor assigned to the bot), counted over the whole selector backlog, not the
	// scan window. nil means not applicable/unknown (assigned sweeps, issue/prompt,
	// self-improve). These issues are never candidates, so they are outside Matched.
	IneligibleMatched *int64
	Started           []Started
	Skips             []Skip

	// admissionUncertain requests a bounded recurring advance after a lost COMMIT reply.
	admissionUncertain bool
}
