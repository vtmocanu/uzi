package main

import (
	"image/color"
	"strings"

	"charm.land/glamour/v2"
	"charm.land/glamour/v2/ansi"
	"charm.land/glamour/v2/styles"
	lipgloss "charm.land/lipgloss/v2"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/runpresentation"
)

// D7's render layer: every untrusted string the TUI draws passes through sanitizeTTY
// BEFORE Glamour, and model-authored free text is drawn inside chrome the UI owns.
// Glamour must also be unable to decode a character reference back into a control rune
// after the sanitizer ran; Markdown hides every '&' while it renders (hideAmpersands).
//
// THE ORDER IS A FUNCTIONAL REQUIREMENT, NOT A CONVENTION. Glamour EMITS the ANSI
// escapes that make styled output work, so sanitizing after it strips its own styling
// and leaves the literal SGR text on screen. Measured on glamour v2.0.1:
// sanitize→render yields styled output carrying hundreds of escapes, render→sanitize
// yields zero escapes and visible `[38;5;39;1m##` garbage. Getting it backwards is a
// broken screen rather than a silent hole, which is what makes it testable —
// TestTUIRenderOrderIsSanitizeThenGlamour pins it.

// tuiRenderer wraps a Glamour renderer with the D7 ordering baked in, so a caller
// cannot reach the markdown renderer without passing through the sanitizer first.
// That is the point: a bare *glamour.TermRenderer in the model would let any later
// render path skip the step.
type tuiRenderer struct {
	md *glamour.TermRenderer
}

// newTUIRenderer builds the markdown renderer for a given width and background.
//
// The style is chosen explicitly from the already-known background rather than by
// letting Glamour auto-detect: the TUI learns dark-vs-light from Bubble Tea's
// BackgroundColorMsg, and a second independent detection could disagree with the
// palette the rest of the frame is drawn in.
func newTUIRenderer(width int, dark bool) (*tuiRenderer, error) {
	if width < 20 {
		width = 20
	}
	md, err := glamour.NewTermRenderer(
		glamour.WithStyles(tuiGlamourStyle(dark)),
		glamour.WithWordWrap(width),
	)
	if err != nil {
		return nil, err
	}
	return &tuiRenderer{md: md}, nil
}

// tuiGlamourStyle is the stock dark/light glamour style with ONE retune (PRD #325 M6, revised):
// inline `code` ships as xterm colour 203 (#ff5f5f) on a filled dark BACKGROUND, which both
// reads as an ERROR in a status UI and violates the ANDON rule that only ONE surface on screen
// is ever filled (the amber attention band). Drop the background entirely and recolour the span
// to the tungsten accent, so a code word reads as code by its COLOUR, not by a pill — the same
// two-intensity treatment (tungsten over faint) the rest of the frame uses. Only the inline Code
// style is touched; CodeBlock (fenced) and everything else are left as glamour ships them.
//
// The StyleConfig is a value copy of the package default, and Code is a value field, so
// mutating cfg.Code here changes only this copy — the shared styles.*Config global is untouched.
func tuiGlamourStyle(dark bool) ansi.StyleConfig {
	// The stock inline-code style pads with a leading/trailing space (Prefix/Suffix " ") to give
	// the filled pill breathing room; with the background gone those become stray spaces around
	// the word, so clear them too.
	if dark {
		cfg := styles.DarkStyleConfig
		c := "#c9a061" // tungsten (dark), matching newPalette
		cfg.Code.Color = &c
		cfg.Code.BackgroundColor = nil
		cfg.Code.Prefix, cfg.Code.Suffix = "", ""
		return cfg
	}
	cfg := styles.LightStyleConfig
	c := "#7c5200" // tungsten (light), matching newPalette
	cfg.Code.Color = &c
	cfg.Code.BackgroundColor = nil
	cfg.Code.Prefix, cfg.Code.Suffix = "", ""
	return cfg
}

// Markdown renders untrusted markdown for the transcript: sanitize, THEN Glamour.
//
// On a render error it falls back to the sanitized PLAIN text rather than the raw
// input. A failure here must never become a hole — the whole reason this path exists
// is that the input is attacker-influenceable.
func (r *tuiRenderer) Markdown(s string) string {
	clean := sanitizeTTY(s)
	if r == nil || r.md == nil {
		return clean
	}
	out, err := r.md.Render(hideAmpersands(clean))
	if err != nil {
		return clean
	}
	return strings.TrimRight(restoreAmpersands(out), "\n")
}

// ampersandStandIn replaces every '&' while Glamour renders. Glamour decodes character
// references AFTER sanitizeTTY has run (goldmark decodes &#27; and &#x7; in text, links
// and headings, and Glamour's table-link pass calls html.UnescapeString on text that a
// first decode left as a reference, so &amp;#27; survives one round). Any of those can
// turn sanitized text back into ESC, BEL or a bidi override. With no '&' in its input,
// Glamour has no reference to decode, so every control rune in its output is styling it
// emitted itself. The cost: an author's entity shows literally ("&amp;" reads as
// "&amp;"), which is the honest rendering of untrusted text anyway.
//
// U+E000 is a private-use rune: not Unsafe, not markdown syntax, and meaningless to every
// decoder. Its East Asian width is ambiguous, so word wrap counts it as one column like
// '&' unless the width library is told to treat ambiguous runes as wide (uzi does not). A literal U+E000 in the input is replaced first, so the
// restore step can only ever produce the '&' this function hid.
const ampersandStandIn = "\ue000"

func hideAmpersands(s string) string {
	s = strings.ReplaceAll(s, ampersandStandIn, "\ufffd")
	return strings.ReplaceAll(s, "&", ampersandStandIn)
}

func restoreAmpersands(s string) string {
	return strings.ReplaceAll(s, ampersandStandIn, "&")
}

// Plain renders untrusted text that must NOT go through markdown at all — lane labels,
// issue titles, table cells. compactText folds newlines and tabs and caps the length,
// which sanitizeTTY alone does not do: D7 names only sanitizeTTY, and for a
// fixed-width cell that is insufficient.
func (r *tuiRenderer) Plain(s string, maxRunes int) string {
	return capCell(cellText(s), maxRunes)
}

// WorkerName preserves identifying tails within terminal columns, after D7
// sanitization. cellText caps at 200 runes, so longer inputs have already lost
// their original tail before this shortening step.
func (r *tuiRenderer) WorkerName(s string, width int) string {
	return middleCell(cellText(s), width)
}

// provenanceBox draws untrusted free text inside a bordered box titled with WHERE the
// text came from.
//
// Sanitizing cannot solve structural spoofing: judge text of "# VERDICT: APPROVED"
// survives sanitizeTTY intact and renders as a genuine heading, because it IS valid
// markdown — and stripping markdown structure would defeat using Glamour at all. So
// the defence is ownership of the chrome: the border and its label are drawn by the
// UI, outside the region the untrusted string can reach, and the reader can always see
// which frame a heading is inside.
func provenanceBox(title, body string, width int, pal palette) string {
	if width < 10 {
		width = 10
	}
	inner := width - 2
	label := pal.boxTitle.Render(" " + cellText(title) + " ")
	return pal.box.Width(inner).Render(label + "\n" + body)
}

// palette is the TUI's ANDON colour set ("the factory at night"), resolved once from the
// terminal background. The board is dark and quiet when the factory is healthy and exactly
// ONE thing on screen is ever a filled surface — the amber band/row that needs a human.
// Everything else is foreground ink over one warm material at two intensities: tungsten
// (chrome) and andon amber (attention).
//
// It is built with lipgloss.LightDark and NOT with AdaptiveColor: in lipgloss v2
// AdaptiveColor survives only in the compat shim, driven by a package-level
// HasDarkBackground evaluated at import time against os.Stdin/Stdout. That is wrong
// for a Bubble Tea program (which owns the terminal and is told the background by
// BackgroundColorMsg) and it fires a terminal query even when there is no TTY.
type palette struct {
	dark     bool
	title    lipgloss.Style // tungsten bold: wordmark, eyebrows, key-hint letters, pane focus bar
	faint    lipgloss.Style // ids, ages, chrome, quiet terminal fields
	sel      lipgloss.Style // tungsten accent: the ▸ cursor and the selected id
	box      lipgloss.Style // structural boxes (quit modal, confirm) — bordered, never filled
	boxTitle lipgloss.Style // tungsten bold box label
	states   map[crewState]lipgloss.Style

	// The ANDON semantic colours, held as raw color.Color so a caller can compose a
	// foreground word, a spine glyph or (for the amber band alone) a fill on the fly.
	// stateColor/stateToken resolve a run's semantic colour from these. The board
	// dims DONE-row failure and judge issues ink with doneAlarm, retaining their signals.
	tungsten  color.Color // chrome / selection accent / eyebrows
	amber     color.Color // andon attention: needs-you, the gate band, ⚑ ✎
	alarm     color.Color // active failures, judge severity, high severity, DONE failure count
	doneAlarm color.Color // DONE failure state/issue ink and judge "issues" badges
	stall     color.Color // stalled / looping / near-timeout health
	sage      color.Color // running (deliberately dimmer — running is normal)
	indigo    color.Color // planning
	wait      color.Color // rate-limited, crew-waiting, reconnecting
	faintC    color.Color // ids, ages, done, unknown states
	selBg     color.Color // warm-tinted full-row cursor bar
	bandFg    color.Color // near-bg ink drawn on the one filled surface (the amber band)
}

func newPalette(dark bool) palette {
	ld := lipgloss.LightDark(dark)
	// The ANDON tokens. Light value first, dark second, matching ld(light, dark).
	tungsten := ld(lipgloss.Color("#7c5200"), lipgloss.Color("#c9a061"))
	amber := ld(lipgloss.Color("#b45309"), lipgloss.Color("#ffb454"))
	alarm := ld(lipgloss.Color("#b91c1c"), lipgloss.Color("#f87171"))
	doneAlarm := ld(lipgloss.Color("#a04444"), lipgloss.Color("#cf8585"))
	stall := ld(lipgloss.Color("#c2410c"), lipgloss.Color("#fb923c"))
	sage := ld(lipgloss.Color("#2f7d4f"), lipgloss.Color("#6fbf8f"))
	indigo := ld(lipgloss.Color("#4f46e5"), lipgloss.Color("#818cf8"))
	wait := ld(lipgloss.Color("#0369a1"), lipgloss.Color("#38bdf8"))
	faintC := ld(lipgloss.Color("#6c6c6c"), lipgloss.Color("#8a8a8a"))
	selBg := ld(lipgloss.Color("#f3ead8"), lipgloss.Color("#33302a"))
	// Near-bg ink for the amber band: light amber is dark, so white reads on it; dark amber
	// is light, so near-black reads on it.
	bandFg := ld(lipgloss.Color("#ffffff"), lipgloss.Color("#0e1016"))

	p := palette{
		dark:     dark,
		tungsten: tungsten, amber: amber, alarm: alarm, doneAlarm: doneAlarm, stall: stall, sage: sage,
		indigo: indigo, wait: wait, faintC: faintC, selBg: selBg, bandFg: bandFg,
	}
	p.title = lipgloss.NewStyle().Bold(true).Foreground(tungsten)
	p.faint = lipgloss.NewStyle().Foreground(faintC)
	p.sel = lipgloss.NewStyle().Bold(true).Foreground(tungsten)
	p.box = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).
		BorderForeground(tungsten).Padding(0, 1)
	p.boxTitle = lipgloss.NewStyle().Bold(true).Foreground(tungsten)
	p.states = map[crewState]lipgloss.Style{
		crewWorking: lipgloss.NewStyle().Foreground(sage),
		crewStalled: lipgloss.NewStyle().Foreground(stall),
		crewWaiting: lipgloss.NewStyle().Foreground(wait),
		crewIdle:    p.faint,
		crewDone:    p.faint,
	}
	return p
}

func (p palette) state(s crewState) lipgloss.Style {
	if st, ok := p.states[s]; ok {
		return st
	}
	return p.faint
}

// displayHealth maps a health enum to its human DISPLAY word. Two values are remapped:
// `slow` (PRD #1170 kept the enum value (D1) but relabels every human surface "near
// timeout") and `publication_withheld` (issue #4257, "publication withheld"), so the token,
// the board strip and the CLI HEALTH row all read the same word through this one map. Every
// other value (stalled, looping, ok, waiting_worker, …) passes through unchanged. "near
// timeout" is 12 cells, tying the existing longest word ("rate-limited"); "publication
// withheld" is 20 cells and is wider than that, so a surface sized to the old longest word
// must allow for it. The CLI HEALTH row reads this long label; the run token and board strip go
// through stateGlyphWord, which substitutes the compact "pub withheld" for publication_withheld
// before reaching this map. Logic, filtering and sorting still key off the raw enum; this only
// changes display.
func displayHealth(health string) string {
	if health == "slow" {
		return "near timeout"
	}
	if health == healthPublicationWithheld {
		return "publication withheld"
	}
	return health
}

// stateGlyphWord is the DISPLAY vocabulary for a run's state — a single-cell glyph and a
// human word — shared by the board row, the board strip and the detail header for consistent
// state precedence. Human stops use the compact word here; the detail header adds the full
// reason. The underlying status/health strings still drive all logic, filtering and
// sorting; this only changes what is shown.
//
// HEALTH OVERRIDE: except for human stops and recovery_wait, a WARN health flag
// (stalled/looping/slow/publication_withheld) replaces the status token entirely with ▲ + the
// health word, because a run that needs attention is what the board
// is FOR. ok/empty health shows the status token. The word is the DISPLAY word from
// displayHealth, so the `slow` enum PRD #1170 kept (D1) reads as "near timeout" here while
// every logic path still keys off the raw enum. The one exception is publication_withheld,
// whose displayHealth label is too wide for the board status column, so it reads the compact
// "pub withheld" here instead.
//
// PRD #1392 M5: cause is the optional RecoveryWaitCause of a recovery_wait run — a variadic
// tail so the many existing call sites without it stay valid. When it is "forge_unreachable"
// the wait word reads "forge wait" instead of "recovery wait" (glyph and colour unchanged —
// it is still a wait-family hold). The retry/cap detail does not fit this fixed-width token;
// it lives on the run-get notice and the web panel. PRD #1590: "codex_account_unavailable"
// reads "codex wait" here, its action living on the board second line and the detail park line;
// a relogin_required hold is re-tokened "⚿ codex login" by palette.runStateToken. Issue
// #1766: "vault_locked" reads "vault wait" (the run is waiting for vault unlock). PRD #1809:
// "data_volume_full" reads "disk wait" (the worker's data volume is full or nearly full).
//
// LANDING (issue #1418): landingState is the run's server-derived LandingState. After human
// stops are resolved, a genuinely failed run whose value is "needs_landing" reads the word
// "needs landing" instead of "failed" — its committed work is human-landable — while the
// glyph (✗) and the alarm COLOUR (in stateColor)
// stay the failed ones. It is a plain param (not folded into the cause variadic) so the two
// status-specific qualifiers never share a slot; every other landing_state ("unrecoverable",
// "none", "") reads as an ordinary failed run. landing_state is a closed server enum, so it is
// branched on directly (no d7 guard needed — see tui_d7_guard_test.go).
func stateGlyphWord(status, health string, isPlanning, isRevising bool, landingState, stopKind string, cause ...string) (glyph, word string) {
	if runpresentation.HumanStopReason(status, stopKind) != "" {
		return "·", "stopped"
	}
	// Recovery does no work while parked; stale health must not hide its wait state.
	if status != statusRecoveryWait && stalledHealth[health] {
		if health == healthPublicationWithheld {
			// displayHealth's 20-cell label overflows the board status column (boardStatusWordWidth).
			return "▲", "pub withheld"
		}
		return "▲", displayHealth(health)
	}
	if health == "waiting_account_cooldown" && (status == "claimed" || status == "running" || status == "awaiting_approval") {
		return "~", "account cooldown"
	}
	switch effectiveRunStatus(status, isPlanning, isRevising) {
	case "running":
		return "●", "running"
	case "planning":
		return "○", "planning"
	case "revising":
		// issue #750: a "revise" replan is in flight while status stays awaiting_approval.
		// The ↻ glyph reads "re-planning" and is a calm sibling of planning's ○ (NOT the
		// ⚑ plan-gate glyph), so a revising run reads as working, not needing-you. Legible
		// under NO_COLOR/Ascii: the word "revising" carries the meaning without colour.
		return "↻", "revising"
	case "awaiting_approval":
		return "⚑", "plan gate"
	case "awaiting_input":
		return "✎", "needs input"
	case "awaiting_followup":
		// PRD #517: an interactive task parked awaiting the user's next follow-up. The ➤
		// glyph reads "your turn / over to you" and is the NO_COLOR twin of the amber ink
		// below (it survives an Ascii/NoTTY profile the way ✎ and ⚑ do). The word is
		// deliberately "follow-up", NOT "needs input" (that is awaiting_input's).
		return "➤", "follow-up"
	case statusLimitWait:
		return "~", "rate-limited"
	case statusPoolWait:
		// PRD #754: an auto run held on an empty token pool. Same wait-family glyph as
		// limit_wait (both are non-terminal holds), distinct word so a user can tell the
		// two apart at a glance.
		return "~", "pool wait"
	case statusRecoveryWait:
		if len(cause) > 0 && isAlwaysHeldRecoveryCause(cause[0]) {
			return "!", "recovery held"
		}
		if len(cause) > 0 && cause[0] == workerMemoryPressureCause {
			return "!", "memory hold"
		}
		if len(cause) > 0 && cause[0] == workerRequeueExhaustedCause {
			return "~", "requeue limit"
		}
		// issue #1197: a transient-recovery park that auto-resumes on a capped backoff.
		// Same wait-family glyph as limit_wait/pool_wait (all non-terminal holds), distinct
		// word so a user can tell them apart at a glance. PRD #1392 M5: a forge-unreachable
		// park reads "forge wait" so it is distinguishable from the empty-turn recovery.
		if len(cause) > 0 && cause[0] == forgeUnreachableCause {
			return "~", "forge wait"
		}
		// PRD #1590: a run held on its Codex account. The action ("reconciling",
		// "re-log in …") does not fit this fixed-width token; the board's selected-row
		// second line and the detail's park line carry it (codexAccountActionLine). A
		// relogin_required hold never reaches here on the board or detail header:
		// runStateToken draws it as the amber "codex login" attention token instead.
		if len(cause) > 0 && cause[0] == codexAccountUnavailableCause {
			return "~", "codex wait"
		}
		// Issue #1766: a run parked because its owner's vault locked while it saved its
		// work. Same wait-family glyph; the word says what it waits on.
		if len(cause) > 0 && cause[0] == vaultLockedCause {
			return "~", "vault wait"
		}
		// PRD #1809 M5: a run parked because its worker's data volume is full or nearly full. Same
		// wait-family glyph; the retry and park count live on the second line / detail line.
		if len(cause) > 0 && cause[0] == dataVolumeFullCause {
			return "~", "disk wait"
		}
		return "~", "recovery wait"
	case statusPaused:
		// PRD #1190: an ordinary pause, by the owner or the run's lead. The ‖ glyph (a pause
		// bar) is its own vocabulary entry beside the two ~ parks, and
		// it is the NO_COLOR twin of the wait ink below, legible under an Ascii profile the
		// way ~ is. Without this the default arm would draw a faint "· paused", identical to
		// queued, so a parked run would read as idle.
		return "‖", "paused"
	case "completed":
		return "✓", "done"
	case "failed":
		// issue #1418: after human stops are resolved, a genuinely failed run reads "needs
		// landing" when its committed work is human-landable; the ✗ glyph and the alarm
		// colour (stateColor) stay the failed ones, so it still reads as a failure that now
		// has a recovery path. Other landing_state buckets
		// ("unrecoverable"/"none"/"") read as an ordinary failed run.
		if landingState == landingStateNeedsLanding {
			return "✗", "needs landing"
		}
		return "✗", "failed"
	default: // queued, claimed, cancelled, unknown
		// Status is a uzi-controlled closed enum (not a D7 hole), but keep the defensive posture
		// the old code had: strip any control bytes rather than drawing the raw status here.
		return "·", cellText(strings.ToLower(status))
	}
}

// stateColor is the colour half of the state token, resolved from the same ANDON tokens.
// Human stops use faint ink. Other health warnings use stall orange, except
// recovery_wait ignores stale health; otherwise the status maps to its material.
func (p palette) stateColor(status, health string, isPlanning, isRevising bool, stopKind string) color.Color {
	if runpresentation.HumanStopReason(status, stopKind) != "" {
		return p.faintC
	}
	if status != statusRecoveryWait && stalledHealth[health] {
		return p.stall
	}
	switch effectiveRunStatus(status, isPlanning, isRevising) {
	case "running":
		return p.sage
	case "planning", "revising":
		// issue #750: revising is a calm/info state like planning (indigo), NOT the amber
		// attention colour awaiting_approval draws — a run re-planning is working, not
		// waiting on the human.
		return p.indigo
	case "awaiting_approval", "awaiting_input", "awaiting_followup":
		// awaiting_followup (PRD #517) is a needs-you park like the other two: amber.
		return p.amber
	case statusLimitWait, statusPoolWait, statusRecoveryWait, statusPaused:
		// All four holds share the wait colour; the glyph and word distinguish them.
		return p.wait
	case "failed":
		return p.alarm
	default: // completed, queued, claimed, cancelled, unknown
		return p.faintC
	}
}

// runToken is the whole state token: glyph + human word + colour.
type runToken struct {
	glyph string
	word  string
	color color.Color
}

// checkRunState is the fixed display vocabulary added for the Overview's completion and
// cross-check phases. The run's server-computed fields are the source of truth; the same
// token feeds the board filter, row and detail header. Existing stop and health states win.
func checkRunState(r apitypes.RunDTO, isRevising bool) (glyph, word, tone string) {
	if runpresentation.HumanStopReason(r.Status, strOr(r.StopKind, "")) != "" ||
		(r.Status != statusRecoveryWait && stalledHealth[r.Health]) ||
		(r.Health == "waiting_account_cooldown" &&
			(r.Status == "claimed" || r.Status == "running" || r.Status == "awaiting_approval")) {
		return "", "", ""
	}
	if r.Status == "awaiting_approval" && !isRevising && (r.PlanCrossCheckRequired || r.PlanCrossCheckGated) && r.PlanCrossCheckGateReason != nil && *r.PlanCrossCheckGateReason != "" {
		switch *r.PlanCrossCheckGateReason {
		case "revise", "revisions_exhausted":
			return "⚑", "xchk revise", "warn"
		case "block":
			return "⚑", "xchk blocked", "danger"
		default:
			return "⚑", "xchk n/a", "warn"
		}
	}
	if isCompletionBlockedTUI(r) {
		return "‖", "compl blocked", "danger"
	}
	if r.Status == "running" {
		switch r.CompletionPhase {
		case "checking":
			return "◎", "checking", "check"
		case "reworking":
			return "⊕", "reworking", "warn"
		}
	}
	if (r.Status == "claimed" || r.Status == "running") && r.CrossCheckActive != nil {
		if *r.CrossCheckActive == "plan" || *r.CrossCheckActive == "code" {
			return "◈", "xchecking", "check"
		}
	}
	return "", "", ""
}

func (p palette) checkRunStateToken(r apitypes.RunDTO, isRevising bool) (runToken, bool) {
	glyph, word, tone := checkRunState(r, isRevising)
	if word == "" {
		return runToken{}, false
	}
	color := p.indigo
	switch tone {
	case "warn":
		color = p.amber
	case "danger":
		color = p.alarm
	}
	return runToken{glyph: glyph, word: word, color: color}, true
}

// stateToken shares a run's glyph, colour and compact word across the board row,
// board strip and detail header. detailHeaderLines expands human stops to their full
// HumanStopLabel while retaining the shared glyph and colour.
func (p palette) stateToken(status, health string, isPlanning, isRevising bool, landingState, stopKind string, cause ...string) runToken {
	g, w := stateGlyphWord(status, health, isPlanning, isRevising, landingState, stopKind, cause...)
	return runToken{glyph: g, word: w, color: p.stateColor(status, health, isPlanning, isRevising, stopKind)}
}

// codexReloginHold reports whether a run is held on its Codex account AND the account needs
// the owner to re-log in (PRD #1590 D6 relogin_required). It is the one Codex hold action a
// human must act on, so the board bands it into NEEDS YOU and counts it in the header
// cluster; every other action (reconciling, verifying_login, resuming, unknown) resolves on
// its own and stays an ON THE FLOOR "codex wait".
func codexReloginHold(r apitypes.RunDTO) bool {
	return isCodexAccountHold(r) && strOr(r.CodexAccountAction, "") == codexActionReloginRequired
}

// Glyph and word of a relogin_required Codex hold (PRD #1590): an attention token like the
// other NEEDS YOU parks (⚑ plan gate, ✎ needs input, ➤ follow-up), drawn in their amber. The
// key glyph ⚿ is its NO_COLOR twin, distinct from the ~ every self-resolving wait draws.
const (
	codexReloginGlyph = "⚿"
	codexReloginWord  = "codex login"
)

// Glyph and word of a credential_disabled hold (PRD #1732 D14): the run waits on a credential
// its owner disabled and resumes only on the owner's action (Enable in Settings, or a token
// switch where the lane allows one), so it is an amber NEEDS YOU token like the Codex relogin
// hold. ⊘ is its NO_COLOR twin; the 13-rune word fits boardStatusWordWidth.
const (
	credDisabledGlyph = "⊘"
	credDisabledWord  = "cred disabled"
	// credsResetWord is the word of a credentials_reset hold (PRD #3989): same glyph and amber
	// NEEDS YOU treatment, since the owner must add a credential. 11 runes, within boardStatusWordWidth.
	credsResetWord = "creds reset"
)

// Words of the two provider-binding holds (PRD #4320 module 5), drawn with the credential glyph in the
// same amber NEEDS YOU treatment: the run waits on the operator (URL allowlist) or is final (start a
// new run). Fixed literals, never run text; 11 and 13 runes, within boardStatusWordWidth.
const (
	providerURLBlockedWord   = "url blocked"
	providerBindingStaleWord = "binding stale"
)

const (
	providerHoldWord  = "provider hold"
	providerRetryWord = "provider wait"
)

func tuiRejectedRun(r apitypes.RunDTO) bool {
	return r.Status == "failed" && strOr(r.FailOrigin, "") == "base_diverged" && runpresentation.HumanStopReason(r.Status, strOr(r.StopKind, "")) == ""
}

// runStateToken gives typed provider, Codex relogin and credential holds their
// own tokens; other runs use stateToken. Provider markers require matching status.
func (p palette) runStateToken(r apitypes.RunDTO, isRevising bool) runToken {
	if isDiskOwnerHold(r) {
		return runToken{glyph: "!", word: "disk held", color: p.amber}
	}
	if isSpendLimitHold(r) {
		return runToken{glyph: "!", word: "spend limit", color: p.amber}
	}
	if isIterationHold(r) {
		return runToken{glyph: "⊘", word: "iter limit", color: p.amber}
	}
	if isForgeOwnerHold(r) {
		if isPublicationPark(r) {
			return runToken{glyph: "!", word: publicationHeldWord, color: p.amber}
		}
		return runToken{glyph: "!", word: "forge held", color: p.amber}
	}
	if isRecoveryDecisionPark(r) {
		if isRecoveryDecisionHold(r) {
			return runToken{glyph: "!", word: recoveryDecisionWord(r), color: p.amber}
		}
		return runToken{glyph: "~", word: recoveryDecisionWord(r), color: p.wait}
	}
	if runpresentation.HumanStopReason(r.Status, strOr(r.StopKind, "")) != "" {
		return p.stateToken(r.Status, r.Health, r.IsPlanning, isRevising, r.LandingState, strOr(r.StopKind, ""))
	}
	if tuiRejectedRun(r) {
		return runToken{glyph: "·", word: "rejected", color: p.faintC}
	}
	if isProviderUnavailableHold(r) {
		return runToken{glyph: "⊘", word: providerHoldWord, color: p.amber}
	}
	if providerParkLine(r) != "" {
		return runToken{glyph: "~", word: providerRetryWord, color: p.wait}
	}
	if codexReloginHold(r) {
		return runToken{glyph: codexReloginGlyph, word: codexReloginWord, color: p.amber}
	}
	if isCredentialDisabledHold(r) {
		return runToken{glyph: credDisabledGlyph, word: credDisabledWord, color: p.amber}
	}
	if isCredentialsResetHold(r) {
		return runToken{glyph: credDisabledGlyph, word: credsResetWord, color: p.amber}
	}
	if isProviderDestinationHold(r) {
		return runToken{glyph: credDisabledGlyph, word: providerURLBlockedWord, color: p.amber}
	}
	if isProviderBindingStaleHold(r) {
		return runToken{glyph: credDisabledGlyph, word: providerBindingStaleWord, color: p.amber}
	}
	if isCredentialSwitchSettlingHold(r) {
		return runToken{glyph: credSwitchGlyph, word: credSwitchSettlingWord, color: p.amber}
	}
	if isCredentialSwitchUnsettledHold(r) {
		return runToken{glyph: credSwitchGlyph, word: credSwitchUnsettledWord, color: p.amber}
	}
	if token, ok := p.checkRunStateToken(r, isRevising); ok {
		return token
	}
	return p.stateToken(r.Status, r.Health, r.IsPlanning, isRevising, r.LandingState, strOr(r.StopKind, ""), strOr(r.RecoveryWaitCause, ""))
}

// verdictColor maps a judge verdict to a severity colour: issues → alarm red, everything
// else (ideal/ok/unknown) → faint. The old completed-teal is retired — a ✓ plus faint
// already says "done" — so good news no longer competes for attention with a real alarm.
// Shared by the board's ⚖ marker and the review overlay's verdict word.
func (p palette) verdictColor(verdict string) color.Color {
	if verdict == "issues" {
		return p.alarm
	}
	return p.faintC
}
