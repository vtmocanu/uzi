package schedsvc

import (
	"encoding/json"
	"time"
)

// The persisted last-fire wire shape (PRD #308 M2, Decision 1). This is the serialized
// form of a FireOutcome written into run_schedules.last_fire on the success/benign
// advance path only. The json tags below are a CONTRACT: M3 mirrors them in
// apitypes.LastFire (which json.Unmarshals the raw column bytes), and the CLI/web read
// them, so they must not drift. Keep the tags exactly as written.
//
// The types are package-internal (exported-lowercase): the marshal side lives here, and
// the M3 handler unmarshals the raw bytes into its OWN apitypes struct with matching
// tags — it does not need these Go types.

// lastFireStarted is one run a fire actually created.
type lastFireStarted struct {
	LabelRemoved      bool   `json:"label_removed,omitempty"`
	LabelRemoveFailed bool   `json:"label_remove_failed,omitempty"`
	SelectorLabel     string `json:"selector_label,omitempty"`
	IssueIID          *int64 `json:"issue_iid"` // nil for a prompt schedule
	RunID             string `json:"run_id"`    // uuid string
	Title             string `json:"title"`
	WebURL            string `json:"web_url"` // forge issue URL snapshotted at fire time (PRD #411); empty for prompt/unfetched
}

// lastFireSkip is one candidate a fire considered but started nothing for, with its
// typed reason (a SkipReason string, never free text).
type lastFireSkip struct {
	Detail   string `json:"detail,omitempty"`
	IssueIID *int64 `json:"issue_iid"`
	Title    string `json:"title"`
	Reason   string `json:"reason"`  // a SkipReason string
	WebURL   string `json:"web_url"` // forge issue URL snapshotted at fire time (PRD #411); empty for prompt/unfetched
}

// lastFireRecord is the top-level persisted summary of the last scheduled fire. FiredAt
// is the advance instant (the scheduler's now at persist time), so the UI can show WHEN
// the last fire happened alongside WHAT it did.
type lastFireRecord struct {
	Capacity *CapacityCheck `json:"capacity,omitempty"`
	FiredAt  time.Time      `json:"fired_at"`
	Matched  int            `json:"matched"`
	Capped   bool           `json:"capped"`
	// IneligibleMatched is FireOutcome.IneligibleMatched (issue #1543): omitted when nil
	// (non-label sweeps, issue/prompt), emitted when set — including 0.
	IneligibleMatched *int64            `json:"ineligible_matched,omitempty"`
	Started           []lastFireStarted `json:"started"`
	Skips             []lastFireSkip    `json:"skips"`
}

// marshalLastFire builds a lastFireRecord from a fire outcome and serializes it to the
// jsonb bytes AdvanceSchedule persists. Started/Skips are non-nil empty slices so the
// JSON carries "started":[]/"skips":[] rather than null (matching the mock's convention
// and keeping clients simple). It is called only on the success/benign advance path; a
// marshal error is the caller's cue to persist SQL NULL rather than wedge the cadence.
func marshalLastFire(out FireOutcome, firedAt time.Time) ([]byte, error) {
	rec := lastFireRecord{
		FiredAt:           firedAt,
		Capacity:          out.Capacity,
		Matched:           out.Matched,
		Capped:            out.Capped,
		IneligibleMatched: out.IneligibleMatched,
		Started:           make([]lastFireStarted, 0, len(out.Started)),
		Skips:             make([]lastFireSkip, 0, len(out.Skips)),
	}
	for _, s := range out.Started {
		rec.Started = append(rec.Started, lastFireStarted{
			LabelRemoved:      s.LabelRemoved,
			LabelRemoveFailed: s.LabelRemoveFailed,
			SelectorLabel:     s.SelectorLabel,
			IssueIID:          s.IssueIID,
			RunID:             s.RunID.String(),
			Title:             s.Title,
			WebURL:            s.WebURL,
		})
	}
	for _, s := range out.Skips {
		rec.Skips = append(rec.Skips, lastFireSkip{
			IssueIID: s.IssueIID,
			Title:    s.Title,
			Reason:   string(s.Reason),
			Detail:   s.Detail,
			WebURL:   s.WebURL,
		})
	}
	return json.Marshal(rec)
}
