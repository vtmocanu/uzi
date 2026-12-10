package apitypes

import (
	"encoding/json"
	"time"
)

// CredentialOverrideRequest is the inner write shape of a schedule's per-run credential
// override (PRD #1247 M6). It MIRRORS the create-run request's inline credential_override
// type ({mode, secret_id?}), NOT the response DTO CredentialOverrideDTO{mode,label}: a
// request names the mode and (for a pinned mode) the token by id, while the response snaps
// the token's label for display. Mode is one of pinned/auto/default/inherit; SecretID is
// set only for a pinned mode (a malformed uuid is a 400 in the handler). "inherit" clears
// the override; an omitted secret_id on a pinned mode is a 400.
type CredentialOverrideRequest struct {
	Mode     string  `json:"mode"`
	SecretID *string `json:"secret_id,omitempty"`
}

// OptionalCredentialOverride is a request-presence / tri-state wrapper for the schedule
// PATCH/create credential_override field (PRD #1247 M6, blocker 2). A plain *T pointer
// collapses an OMITTED field with an explicit null (Go sets a pointer field to nil for a
// JSON null WITHOUT calling UnmarshalJSON), which is WRONG here: an omitted override must
// SEED-AND-KEEP the stored columns, while an explicit null/inherit must be VALIDATED and
// written. This value-typed wrapper records presence in UnmarshalJSON so the three cases
// stay distinct on decode:
//
//   - key absent            → Present=false            (omitted: seed-and-keep)
//   - "credential_override": null → Present=true, Value=nil (explicit clear-to-inherit)
//   - "credential_override": {…}  → Present=true, Value=&{…} (explicit mode)
//
// On ENCODE it carries `omitzero` (Go 1.24+) + IsZero so a Present=false value is OMITTED
// from the marshaled body — which is what lets the CLI leave credential_override out of a
// PATCH unless --token was passed, so an unrelated edit never restates (and so never
// re-validates or clears) the stored override.
type OptionalCredentialOverride struct {
	Present bool
	Value   *CredentialOverrideRequest
}

// UnmarshalJSON records that the key was present (even for an explicit null) and, for a
// non-null value, decodes the inner request. See the type doc for the tri-state contract.
func (o *OptionalCredentialOverride) UnmarshalJSON(b []byte) error {
	o.Present = true
	if string(b) == "null" {
		o.Value = nil
		return nil
	}
	var v CredentialOverrideRequest
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	o.Value = &v
	return nil
}

// MarshalJSON emits the inner value (or JSON null when Present with no value). A
// Present=false wrapper is never reached because IsZero + the `omitzero` tag omit the
// whole key; it still marshals to null defensively if a caller forces it.
func (o OptionalCredentialOverride) MarshalJSON() ([]byte, error) {
	if o.Value == nil {
		return []byte("null"), nil
	}
	return json.Marshal(o.Value)
}

// IsZero drives the `omitzero` tag: an omitted (Present=false) wrapper is treated as the
// zero value and dropped from the marshaled body.
func (o OptionalCredentialOverride) IsZero() bool { return !o.Present }

// OptionalHarness is a request-presence / tri-state wrapper for the schedule PATCH/create
// harness field (PRD #1429 M4a, Part A), mirroring OptionalCredentialOverride exactly (see
// its doc for the WHY a plain *string cannot distinguish omitted from an explicit null):
//
//   - key absent          → Present=false             (omitted: seed-and-keep the stored pin)
//   - "harness": null     → Present=true, Value=nil    (explicit clear: back to implicit D11)
//   - "harness": "codex"  → Present=true, Value=&"codex" (explicit pin, validated claude|codex)
//
// On ENCODE it carries `omitzero` (Go 1.24+) + IsZero so a Present=false value is OMITTED
// from the marshaled body — the CLI (M5) leaves harness out of a PATCH unless --harness was
// passed, so an unrelated edit never restates (and so never re-validates or clears) the pin.
type OptionalHarness struct {
	Present bool
	Value   *string
}

// UnmarshalJSON records that the key was present (even for an explicit null) and, for a
// non-null value, decodes the inner string. See the type doc for the tri-state contract.
func (o *OptionalHarness) UnmarshalJSON(b []byte) error {
	o.Present = true
	if string(b) == "null" {
		o.Value = nil
		return nil
	}
	var v string
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	o.Value = &v
	return nil
}

// MarshalJSON emits the inner value (or JSON null when Present with no value). A
// Present=false wrapper is never reached because IsZero + the `omitzero` tag omit the
// whole key; it still marshals to null defensively if a caller forces it.
func (o OptionalHarness) MarshalJSON() ([]byte, error) {
	if o.Value == nil {
		return []byte("null"), nil
	}
	return json.Marshal(*o.Value)
}

// IsZero drives the `omitzero` tag: an omitted (Present=false) wrapper is treated as the
// zero value and dropped from the marshaled body.
func (o OptionalHarness) IsZero() bool { return !o.Present }

// OptionalInteger distinguishes an omitted capacity setting from null and an integer.
type OptionalInteger struct {
	Present bool
	Value   *int
}

// UnmarshalJSON records that the key was present (even for an explicit null) and, for a
// non-null value, decodes the integer.
func (o *OptionalInteger) UnmarshalJSON(b []byte) error {
	o.Present = true
	if string(b) == "null" {
		o.Value = nil
		return nil
	}
	var v int
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	o.Value = &v
	return nil
}

// MarshalJSON emits the inner value (or JSON null when Present with no value). A
// Present=false wrapper is never reached because IsZero + the `omitzero` tag omit the
// whole key; it still marshals to null defensively if a caller forces it.
func (o OptionalInteger) MarshalJSON() ([]byte, error) {
	if o.Value == nil {
		return []byte("null"), nil
	}
	return json.Marshal(*o.Value)
}

// IsZero drives the `omitzero` tag: an omitted (Present=false) wrapper is treated as the
// zero value and dropped from the marshaled body.
func (o OptionalInteger) IsZero() bool { return !o.Present }

// OptionalCIWorkflows preserves PATCH presence: absent keeps selectors, null or
// [] clears to all workflows. The handler validates at most 20 entries of 1..200 bytes.
type OptionalCIArtifacts = OptionalCIWorkflows

type OptionalCIWorkflows struct {
	Present bool
	Value   []string
}

func (o *OptionalCIWorkflows) UnmarshalJSON(b []byte) error {
	o.Present = true
	return json.Unmarshal(b, &o.Value)
}

func (o OptionalCIWorkflows) MarshalJSON() ([]byte, error) { return json.Marshal(o.Value) }
func (o OptionalCIWorkflows) IsZero() bool                 { return !o.Present }

// CIEpisodeCursor is an opaque base64 encoding of an exclusive workflow key,
// ordered by UTF-8 bytes. The handler validates the decoded key is 1..200 bytes.
type CIEpisodeCursor string

// CIEpisodeDTO exposes durable loop history; run IDs are forge execution IDs.
type CIEpisodeDTO struct {
	WorkflowKey       string     `json:"workflow_key"`
	LastHandledRunID  *int64     `json:"last_handled_run_id"`
	ObservedCreatedAt *time.Time `json:"observed_created_at"`
	ObservedUpdatedAt *time.Time `json:"observed_updated_at"`
	ObservedRunID     *int64     `json:"observed_run_id"`
	LastSignature     *string    `json:"last_signature"`
	Attempts          int        `json:"attempts"`
	HaltedReason      *string    `json:"halted_reason"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

// CIEpisodePage contains at most 100 entries (default 100); a nil next cursor
// means exhausted. The endpoint emits [] for an empty page.
type CIEpisodePage struct {
	Episodes   []CIEpisodeDTO   `json:"episodes"`
	NextCursor *CIEpisodeCursor `json:"next_cursor"`
}

// ScheduleRequest is the create/patch input for a run schedule (PRD #241 M4).
//
// On CREATE, omitted pointer fields take their documented defaults (auto_approve=true
// per Decision 4 except for a ci_watch schedule, which defaults to false because it reads
// attacker-influenceable CI logs (PRD #2865 D10), wait_on_limit=true, enabled=true). On PATCH the pointers carry
// "omitted = keep the current value" semantics: a nil AutoApprove/WaitOnLimit/Enabled
// leaves that flag untouched, so a caller can toggle one field without restating the
// rest. Timing/target-specific fields (CronExpr, RunAt, Timezone, IssueIID, Labels,
// Prompt) are validated per target/timing by the handler's pure validateScheduleConfig.
//
// MaxIssues is the sweep fan-out cap (PRD #274 M2, sweep target ONLY): the max number of
// issues one sweep fire starts, oldest-first. A nil/absent value means unlimited; a new
// sweep defaults to 10. It carries "present, even to clear" tri-state — the web sends an
// explicit null to clear a sweep back to unlimited (see mergeSchedule's replace-semantics).
//
// Guidance is optional owner-authored steering (PRD #274 M3, issue/sweep targets ONLY):
// injected into the run instruction as a clearly delineated "how" section after the issue
// body, without changing WHAT the task is or any eligibility gate. A nil/absent OR blank
// value means none; the prompt target rejects it (a prompt carries its own text). It
// carries the same "present, even to clear" tri-state as MaxIssues — an explicit null (or
// empty/whitespace, normalized to nil) clears stored guidance.
//
// Model is the per-schedule model override (PRD #300, all targets): the model a schedule
// fires its runs on, frozen onto each run at fire time and taking precedence over the
// owner's per-user Worker model at claim assembly. A nil/absent OR blank value means
// inherit the owner default (NULL in the DB). Validated later via agenttmpl.ValidateModel;
// it carries the same "present, even to clear" replace-semantics on PATCH (see mergeSchedule).
type ScheduleRequest struct {
	Provider              OptionalText        `json:"provider,omitzero"`
	CIArtifacts           OptionalCIArtifacts `json:"ci_artifacts,omitzero"`
	CIWorkflows           OptionalCIWorkflows `json:"ci_workflows,omitzero"`
	RemoveLabelOnDispatch *bool               `json:"remove_label_on_dispatch,omitempty"`
	CapacityLimit         OptionalInteger     `json:"capacity_limit,omitzero"`
	CapacityRoomNeeded    OptionalInteger     `json:"capacity_room_needed,omitzero"`
	Target                string              `json:"target"`
	// RepoID repoints a schedule to another repo on PATCH (Feature A, PRD #344). It is
	// honored ONLY on PATCH: CreateSchedule takes the repo from the URL and ignores a
	// body repo_id, so a create caller has no reason to send it. Empty = keep the current
	// repo (keep-on-empty in mergeSchedule), NOT replace-semantics.
	RepoID      string     `json:"repo_id"`
	IssueIID    *int64     `json:"issue_iid"`
	Labels      []string   `json:"labels"`
	Prompt      string     `json:"prompt"`
	Timing      string     `json:"timing"`
	CronExpr    string     `json:"cron_expr"`
	RunAt       *time.Time `json:"run_at"`
	Timezone    string     `json:"timezone"`
	AutoApprove *bool      `json:"auto_approve"`
	WaitOnLimit *bool      `json:"wait_on_limit"`
	// MrReworkEnabled is the per-schedule MR-rework override (PRD #841 M2), tri-state:
	// nil/absent = inherit the owner default (the schedule's default per D5), true/false
	// = explicit override that a scheduled run stamps onto itself. On a config PATCH it
	// takes replace-semantics (an explicit null clears back to inherit), like Model.
	MrReworkEnabled *bool   `json:"mr_rework_enabled"`
	Enabled         *bool   `json:"enabled"`
	MaxIssues       *int    `json:"max_issues"`
	Guidance        *string `json:"guidance"`
	Model           *string `json:"model"`
	// OutputMode is the per-schedule output mode (PRD #929 M1, prompt target ONLY): "mr"
	// (write an idea file, open an MR — today's behavior) or "issues" (file the proposal as
	// a forge issue server-side). Tri-state: a nil/absent value means inherit the catalog/job
	// default (NULL in the DB, resolved to "mr" at fire time), a value is an explicit override.
	// Sweep/issue targets reject it (their output is a run on an existing issue, not a
	// proposal). It carries the same "present, even to clear" replace-semantics as Model.
	OutputMode *string `json:"output_mode"`
	// OverrideSubagentModel is the per-schedule "apply model also to agents" opt-in (PRD
	// #305, all targets): when true, a fired run's resolved model overrides every
	// subagent's own model pin too, not just the lead. Boolean, not tri-state (Decision 5):
	// nil ≡ false (off) under replace semantics — an omitted value turns it off, which the
	// web avoids by always sending the full config. Default off is byte-identical to today.
	OverrideSubagentModel *bool `json:"override_subagent_model"`
	// SiblingGroupID is the display-only group tag a multi-repo custom create fans its N
	// rows into (PRD #636 Decision 4), so the web renders them as one expandable summary.
	// It is honored ONLY on CREATE and is validated as a uuid (malformed → 400); like the
	// RepoID create-vs-PATCH asymmetry documented at :33-36, UpdateRunSchedule's SET list
	// omits it, so a PATCH can neither set nor clobber it (create-only, Decision 4). A
	// nil/absent value stores NULL (a standalone single-repo row, the common case).
	SiblingGroupID *string `json:"sibling_group_id"`
	// CredentialOverride is the schedule's per-run Anthropic credential override (PRD #1247
	// M6, D5): every fired run inherits it. It is request-presence / tri-state (see
	// OptionalCredentialOverride) so an OMITTED field seeds-and-keeps the stored columns
	// (an unrelated retime/model edit must neither re-validate nor clear the override),
	// while an EXPLICIT value (incl. {"mode":"inherit"} or null) is validated through the
	// one credential-override validator and written. `omitzero` drops it from the marshaled
	// body when absent, so the CLI only sends it when --token was passed.
	CredentialOverride OptionalCredentialOverride `json:"credential_override,omitzero"`
	// Harness is the schedule's per-run harness pin (PRD #1429 M4a, D2): every fired run
	// either resolves through this explicit pin (frozen onto the run, never falling back to
	// the other harness) or, when null, through implicit D11 at fire time. It is
	// request-presence / tri-state (see OptionalHarness) so an OMITTED field seeds-and-keeps
	// the stored pin (an unrelated retime/model edit must neither re-validate nor clear it,
	// same as CredentialOverride above), while an EXPLICIT value ({"harness":"codex"} or
	// null) is validated against the closed claude|codex enum and written. `omitzero` drops
	// it from the marshaled body when absent, so the CLI (M5) only sends it when --harness
	// was passed. Unlike CredentialOverride, a harness pin is a SELECTION rather than a
	// per-run credential override, so it is allowed on every lane including self_improve —
	// self-improve creation resolves through the same D11 seam (M2), and the fire-time
	// codexOverrideConflict gate (schedsvc) already documents that a pinned-Codex schedule
	// can never ALSO store an Anthropic override; that invariant is enforced here at
	// write time (see resolveScheduleHarness / resolveScheduleCredentialOverride ordering).
	Harness OptionalHarness `json:"harness,omitzero"`
}

// ScheduleDTO is the response view of a run schedule (PRD #241 M4). All fields are
// snake_case JSON. NextFires is a computed preview (up to 3 upcoming fires) for a
// recurring schedule; it is empty for a once/terminal schedule. RepoPath is a
// best-effort display value and may be "" when the repo can no longer be resolved
// (disconnected or no longer owned).
type ScheduleDTO struct {
	// Provider is the saved UUID, "none" for vendor-only, or absent for account inheritance.
	Provider     *string `json:"provider,omitempty"`
	ProviderName *string `json:"provider_name,omitempty"`
	// CIWorkflows nil/empty means all; CIEpisodes is populated only on CI detail.
	CIArtifacts           []string       `json:"ci_artifacts,omitempty"`
	CIWorkflows           []string       `json:"ci_workflows,omitempty"`
	CIEpisodes            *CIEpisodePage `json:"ci_episodes,omitempty"`
	RemoveLabelOnDispatch bool           `json:"remove_label_on_dispatch"`
	CapacityLimit         *int           `json:"capacity_limit"`
	CapacityRoomNeeded    *int           `json:"capacity_room_needed"`
	ID                    string         `json:"id"`
	RepoID                string         `json:"repo_id"`
	RepoPath              string         `json:"repo_path"`
	Target                string         `json:"target"`
	IssueIID              *int64         `json:"issue_iid"`
	// IssueKey is the issue tracker key of IssueIID on a linked repo, omitted otherwise (PRD #4173 M6).
	IssueKey    string     `json:"issue_key,omitempty"`
	Labels      []string   `json:"labels"`
	Prompt      string     `json:"prompt"`
	Timing      string     `json:"timing"`
	CronExpr    string     `json:"cron_expr"`
	RunAt       *time.Time `json:"run_at"`
	Timezone    string     `json:"timezone"`
	NextFireAt  *time.Time `json:"next_fire_at"`
	LastFiredAt *time.Time `json:"last_fired_at"`
	AutoApprove bool       `json:"auto_approve"`
	WaitOnLimit bool       `json:"wait_on_limit"`
	// MrReworkEnabled is the per-schedule MR-rework override (PRD #841 M2): nil means
	// inherit the owner default (NULL in the DB, the schedule default per D5), a value is
	// an explicit override a scheduled run stamps onto itself. It is *bool (tri-state),
	// NOT the plain bool WaitOnLimit uses, because mr_rework is inherit-capable.
	MrReworkEnabled *bool `json:"mr_rework_enabled"`
	Enabled         bool  `json:"enabled"`
	// MaxIssues is the sweep fan-out cap (PRD #274 M2, sweep target only): nil means
	// unlimited (NULL in the DB), a value is the oldest-first per-fire limit. New sweeps
	// default to 10.
	MaxIssues *int `json:"max_issues"`
	// Guidance is optional owner-authored steering (PRD #274 M3, issue/sweep targets only):
	// injected into the run instruction as a delineated "how" section. nil means none (NULL
	// or empty in the DB). For a default SWEEP row (issue #675) Guidance is the owner OVERLAY
	// composed onto the baked catalog guidance at fire time (the baked value is in
	// BakedGuidance), not the catalog value itself.
	Guidance *string `json:"guidance"`
	// BakedGuidance carries the RESOLVED catalog guidance for a default SWEEP row
	// (issue #675), shown read-only in the modal. It is nil for prompt/self_improve/user
	// rows (a prompt default's baked content is Prompt). Guidance is reserved for the
	// owner overlay appended at fire time.
	BakedGuidance *string `json:"baked_guidance"`
	// Model is the per-schedule model override (PRD #300, all targets): nil means inherit
	// the owner's per-user Worker model (NULL or empty in the DB), a value is the model a
	// schedule fires its runs on. Validated via agenttmpl.ValidateModel; replace-semantics
	// on PATCH (see mergeSchedule).
	Model *string `json:"model"`
	// OutputMode is the per-schedule output mode (PRD #929 M1, prompt target only): nil
	// means inherit the catalog/job default (NULL in the DB, resolves to "mr" at fire time),
	// a value ("mr" or "issues") is an explicit override. For a default prompt row it carries
	// the stored resolved value (seeded from the catalog "mr"/"issues"); it is nil for a
	// sweep/issue/self_improve row, which reject the setting.
	OutputMode *string `json:"output_mode"`
	// OverrideSubagentModel is the per-schedule "apply model also to agents" opt-in (PRD
	// #305, all targets): true means a fired run's resolved model overrides every subagent's
	// own model pin too, not just the lead. Boolean, not tri-state (Decision 5): nil ≡ false
	// (off) under replace semantics. Default off is byte-identical to PRD #300's behaviour.
	OverrideSubagentModel *bool  `json:"override_subagent_model"`
	Status                string `json:"status"`
	// Origin is 'user' for an owner-authored schedule or 'default' for one enabled from
	// the builtin schedtmpl catalog (PRD #589). CatalogSlug is the catalog slug a default
	// row was seeded from (nil for a user row). Customized is true once a user has edited a
	// default row's editable fields away from the catalog values (so the web renders a
	// "customized" state and offers Reset); it is always false for a user row. For a default
	// row the Prompt/Labels/Guidance above carry the RESOLVED catalog values (resolved when
	// building the DTO), not the NULL columns, so the modal can show the read-only baked prompt.
	Origin      string  `json:"origin"`
	CatalogSlug *string `json:"catalog_slug"`
	Customized  bool    `json:"customized"`
	// SiblingGroupID is the display-only group tag for a multi-repo custom job (PRD #636
	// Decision 2): non-nil means this row is one sibling of a group the web can collapse
	// into an expandable summary; nil means a standalone row. It carries no behavior —
	// editing/pausing one sibling never touches another, and schedsvc's fire path ignores it.
	SiblingGroupID *string   `json:"sibling_group_id"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	// NextFires is the live "next N fires" preview (up to 3), computed from the same
	// cron/next-fire logic the modal preview endpoint uses so the list and the modal
	// agree.
	NextFires []time.Time `json:"next_fires"`
	// LastFire is the structured summary of this schedule's most recent persisted fire
	// (PRD #308 M3), unmarshalled straight from the run_schedules.last_fire jsonb column
	// (its json tags mirror schedsvc's package-internal persisted wire shape exactly). A
	// nil value means the schedule has never persisted a fire. Only the success/benign
	// advance path and the credential-disabled hold persist it; a parked-or-transient
	// fire leaves the prior summary (or none) in place rather than overwriting it.
	LastFire *LastFire `json:"last_fire"`
	// RecentFires (issue #2519) is up to 10 scheduled fires that did something (matched >
	// 0), newest first, unmarshalled from the run_schedules.recent_fires jsonb column. It is
	// always emitted: an empty array when there are none. LastFire is the latest persisted
	// tick and may differ from RecentFires[0].
	RecentFires []LastFire `json:"recent_fires"`
	// CredentialOverride is the schedule's per-run credential override (PRD #1247 M1,
	// D5): null = inherit (the fired run follows the worker binding), else {mode, label}.
	// The twin of RunDTO.CredentialOverride — a fired run inherits this choice (M6). Null
	// for every schedule until M6 wires the picker.
	CredentialOverride *CredentialOverrideDTO `json:"credential_override"`
	// Harness is the schedule's stored harness pin (PRD #1429 M4a, D2): nil means implicit —
	// the fired run resolves through D11 at fire time (schedsvc already honors this, M2) — a
	// value ("claude" or "codex") is an explicit pin frozen onto every fired run. The
	// schedule-side twin of RunDTO.Harness, and what lets the edit form / `uzi schedule get`
	// (M5) round-trip the pin.
	Harness *string `json:"harness"`
}

// LastFireStarted is one run a persisted fire actually created (PRD #308 M3). Its json
// tags mirror schedsvc's package-internal lastFireStarted exactly, since apitypes.LastFire
// is json.Unmarshalled straight from the persisted last_fire jsonb bytes.
type LastFireStarted struct {
	LabelRemoved      bool   `json:"label_removed,omitempty"`
	LabelRemoveFailed bool   `json:"label_remove_failed,omitempty"`
	SelectorLabel     string `json:"selector_label,omitempty"`
	IssueIID          *int64 `json:"issue_iid"` // nil for a prompt schedule
	RunID             string `json:"run_id"`    // uuid string
	Title             string `json:"title"`
	// WebURL is the forge issue's web URL snapshotted at fire time (PRD #411). Empty for
	// prompt schedules, for skips that never fetched the issue, and for pre-#411 persisted
	// summaries (which lack the key → unmarshals to "").
	WebURL string `json:"web_url"`
}

// LastFireSkip is one candidate a persisted fire considered but started nothing for, with
// its typed reason (a SkipReason string, never free text). Tags mirror schedsvc's
// lastFireSkip exactly.
type LastFireSkip struct {
	Detail   string `json:"detail,omitempty"`
	IssueIID *int64 `json:"issue_iid"`
	Title    string `json:"title"`
	Reason   string `json:"reason"`
	// WebURL is the forge issue's web URL snapshotted at fire time (PRD #411). Empty for
	// prompt schedules, for skips that never fetched the issue, and for pre-#411 persisted
	// summaries (which lack the key → unmarshals to "").
	WebURL string `json:"web_url"`
}

// CapacityCheck is the owner-wide admission snapshot for a gated sweep.
type CapacityCheck struct {
	InFlight   int64 `json:"in_flight"`
	Limit      int   `json:"limit"`
	RoomNeeded int   `json:"room_needed"`
	Room       int   `json:"room"`
	Blocked    bool  `json:"blocked"`
}

// LastFire is the top-level persisted summary of a schedule's last fire (PRD #308 M3).
// FiredAt is the advance instant; Matched == len(Started) + len(Skips) balances (Decision
// 4). Tags mirror schedsvc's lastFireRecord exactly so the raw jsonb column unmarshals
// straight into this struct.
type LastFire struct {
	Capacity *CapacityCheck `json:"capacity,omitempty"`
	FiredAt  time.Time      `json:"fired_at"`
	Matched  int            `json:"matched"`
	Capped   bool           `json:"capped"`
	// IneligibleMatched (issue #1543, label sweeps only) is the number of open issues that
	// match the sweep's selector but are not eligible (neither carrying the configured uzi
	// label nor assigned to the bot), over the whole selector backlog. Absent/nil (a
	// historical fire, or a non-label-sweep fire) means UNKNOWN, NOT zero.
	IneligibleMatched *int64            `json:"ineligible_matched,omitempty"`
	Started           []LastFireStarted `json:"started"`
	Skips             []LastFireSkip    `json:"skips"`
}

// CatalogEntryDTO is the wire view of one builtin default scheduled job (PRD #589). It
// surfaces the catalog entry's shipped, read-only shape so the web can render the
// enable-a-default UI. auto_approve is the job's own default (the catalog file's
// auto_approve frontmatter key, true when absent, schedtmpl.DefaultJob.AutoApprove) and
// wait_on_limit is the fixed run flag every default is seeded with (schedtmpl.WaitOnLimit). For a prompt entry
// Guidance/Labels/MaxIssues are empty; for a sweep entry Prompt is empty.
type CatalogEntryDTO struct {
	RemoveLabelOnDispatch bool   `json:"remove_label_on_dispatch"`
	CapacityLimit         *int   `json:"capacity_limit"`
	CapacityRoomNeeded    *int   `json:"capacity_room_needed"`
	Slug                  string `json:"slug"`
	Name                  string `json:"name"`
	Description           string `json:"description"`
	Target                string `json:"target"`
	Cron                  string `json:"cron"`
	Timezone              string `json:"timezone"`
	Model                 string `json:"model"`
	// OutputMode is a prompt entry's resolved output mode (PRD #929 M1): "mr" (the
	// default) or "issues", resolved from the catalog `output:` frontmatter via
	// DefaultJob.OutputMode so a prompt entry is never "". Empty for a non-prompt entry
	// (sweep/self_improve carry no output mode).
	OutputMode string `json:"output_mode"`
	Prompt     string `json:"prompt"`
	// SelectorKind is a sweep entry's selector kind (PRD #767 M4): "label" (the
	// default) selects by Labels, "assigned" selects issues assigned to the
	// uzi-bot account (and carries no Labels). Empty/"label" for every non-assigned
	// entry, so the enable-UI/CLI can describe an assigned sweep honestly rather
	// than rendering its empty Labels as a label selector.
	SelectorKind string   `json:"selector_kind"`
	Labels       []string `json:"labels"`
	Guidance     string   `json:"guidance"`
	MaxIssues    int      `json:"max_issues"`
	AutoApprove  bool     `json:"auto_approve"`
	WaitOnLimit  bool     `json:"wait_on_limit"`
	// MrReworkEnabled is the per-schedule MR-rework override a default is seeded with (PRD
	// #841 M2): nil = inherit the owner default (D5, the catalog default), so the
	// enable-a-default UI reflects that a default job follows the user's global setting
	// unless explicitly set. *bool (tri-state), unlike WaitOnLimit's plain bool.
	MrReworkEnabled *bool `json:"mr_rework_enabled"`
}

// CatalogEnablementDTO records, for one (repo_id, slug) pair, that the owner already has a
// default schedule enabled (PRD #589) — surfacing the backing schedule id so the web can
// deep-link to it, and the enabled (pause) flag. Absence of a pair means "not enabled".
type CatalogEnablementDTO struct {
	RepoID     string `json:"repo_id"`
	Slug       string `json:"slug"`
	ScheduleID string `json:"schedule_id"`
	Enabled    bool   `json:"enabled"`
}

// ScheduleCatalogResponse is the GET /api/schedule-catalog view: the builtin catalog plus
// the caller's per-repo enablement state, so the web can render each default job and mark
// where the owner has already enabled it.
type ScheduleCatalogResponse struct {
	Entries     []CatalogEntryDTO      `json:"entries"`
	Enablements []CatalogEnablementDTO `json:"enablements"`
}

// ScheduleCloneRequest is the optional body for POST /api/schedules/{id}/clone (PRD #589
// M3). RepoID, when present and non-empty, clones the schedule into a DIFFERENT repo the
// caller owns (the replication path); an absent/nil RepoID (or an empty body) clones into
// the source schedule's own repo. It is a pointer so an omitted repo_id is distinguishable
// from an explicit one, though the two collapse to the same "source repo" behaviour.
type ScheduleCloneRequest struct {
	RepoID *string `json:"repo_id"`
}

// EnableCatalogRequest is the OPTIONAL body for POST /api/repos/{id}/schedule-catalog/{slug}
// (issue #660). Timezone, when present and a valid IANA name, overrides the catalog's baked
// zone so an enabled default fires in the caller's detected zone from the first fire; an
// absent/empty body keeps the catalog zone (UTC) — CLI/headless and older clients send none.
type EnableCatalogRequest struct {
	Timezone string `json:"timezone"`
}

// AddScheduleRepoRequest is the body for POST /api/schedules/{id}/add-repo (PRD #636 M1,
// Decision 5): the id of another repo the caller owns to replicate the source schedule's
// current config onto as a new sibling in the source's group. RepoID is required and
// non-empty (validated in the handler); the endpoint is owner-scoped and origin='user' only.
type AddScheduleRepoRequest struct {
	RepoID string `json:"repo_id"`
}

// LabelCheckRequest is the body for POST /api/repos/{id}/labels/check (PRD #589 M4): the
// selector labels to test against the repo's forge. The caller resolves them (a sweep
// default's catalog labels, or a custom sweep's form labels) and asks which are absent.
type LabelCheckRequest struct {
	Labels []string `json:"labels"`
}

// LabelCheckResponse reports which requested labels do NOT exist on the repo's forge,
// compared case-sensitively to how the forge names its labels (matching how EnsureLabels
// decides existence). An empty Missing means every requested label already exists. This is
// the sweep-label WARN primitive: a non-empty Missing is what the UI/CLI warns on.
type LabelCheckResponse struct {
	Missing []string `json:"missing"`
}

// LabelEnsureRequest is the body for POST /api/repos/{id}/labels/ensure (PRD #589 M4): the
// labels to create on the repo's forge if they do not already exist. Existing labels are
// left untouched (EnsureLabels is idempotent by name).
type LabelEnsureRequest struct {
	Labels []string `json:"labels"`
}

// LabelEnsureResponse reports the labels ensured to exist on the repo's forge — the
// deduped, non-blank set the caller asked for, now present after the EnsureLabels call.
// This is the sweep-label CONFIRM primitive.
type LabelEnsureResponse struct {
	Ensured []string `json:"ensured"`
}

// SchedulePreviewRequest asks for a live "next fires" preview from a timing spec that
// need not correspond to a stored schedule (the modal computes it as the user types).
// N is clamped to [1,10] by the handler (default 3).
type SchedulePreviewRequest struct {
	Timing   string     `json:"timing"`
	CronExpr string     `json:"cron_expr"`
	RunAt    *time.Time `json:"run_at"`
	Timezone string     `json:"timezone"`
	N        int        `json:"n"`
}

// SchedulePreviewResponse carries the computed fire instants (UTC), earliest first.
type SchedulePreviewResponse struct {
	Fires []time.Time `json:"fires"`
}

// RunNowResponse reports the outcome of a manual run-now fire (PRD #308 M3). Created and
// RunIDs are retained for back-compat (Created == len(Started), RunIDs are the started
// runs' ids) and are derivable from Started; the structured Matched/Capped/Started/Skips
// fields carry the full per-candidate outcome so a caller can render it without a second
// fetch. Started/Skips are non-nil empty slices, matching the persisted convention.
type RunNowResponse struct {
	Capacity *CapacityCheck `json:"capacity,omitempty"`
	Created  int            `json:"created"`
	RunIDs   []string       `json:"run_ids"`
	Matched  int            `json:"matched"`
	Capped   bool           `json:"capped"`
	// IneligibleMatched (issue #1543, label sweeps only) is the number of open issues that
	// match the sweep's selector but are not eligible (neither carrying the configured uzi
	// label nor assigned to the bot), over the whole selector backlog. Absent/nil (a
	// non-label-sweep fire, or an older server) means UNKNOWN, NOT zero.
	IneligibleMatched *int64            `json:"ineligible_matched,omitempty"`
	Started           []LastFireStarted `json:"started"`
	Skips             []LastFireSkip    `json:"skips"`
	// Notice is present only while instance maintenance mode is active and the fire started at
	// least one run: those runs are queued and start when maintenance ends (PRD #3454).
	Notice *string `json:"notice,omitempty"`
}
