package workersvc

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/autoselect"
	"github.com/vtmocanu/uzi/api/internal/autoselectrow"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Anthropic usage-limit park (PRD #35): the server's half of the rate_limit_type
// vocabulary.
//
// The worker reports `rate_limit_type` as UNTRUSTED free text — it is whatever the
// SDK frame carried, forwarded verbatim on purpose so the authoritative copy of the
// vocabulary lives on this side of the wire rather than in the agent. Everything
// that reaches the database, a DTO, the run feed or Slack passes through
// CoerceRateLimitType first.
//
// WHY THE ALLOWLIST IS THE WHOLE SANITIZER. The state path has no
// sanitizeSelfReported (that is the register path's), and this field deliberately
// does not get stripNULParam either. It does not need it: an allowlist that maps
// everything outside a seven-member set to the literal "unknown" is strictly
// stronger than any stripping filter, because no worker-controlled byte survives it
// at all. Length caps, control characters, NUL, and injection are closed in one
// move rather than four.
//
// WHY THIS LIVES IN workersvc RATHER THAN IN ITS OWN PACKAGE, unlike
// autoselect.Reason, whose comment argues the opposite for a superficially similar
// vocabulary. Reason has THREE enumerating guards (workersvc's, cmd/uzi's, and the
// web's), two of which must not import the server, so a shared home was the only
// way to stop it drifting. rate_limit_type has exactly one producer — this package,
// on the state path — and no consumer that must enumerate it: the DTO, the CLI and
// the Slack line all render whatever string they are handed, and are required to
// render an unrecognised one honestly rather than dropping it. One producer, one
// home.
//
// 🔴 THE TRIGGER FOR REVISITING THAT, WRITTEN DOWN SO IT IS A DECIDABLE RULE RATHER
// THAN A JUDGEMENT CALL: if a consumer ever needs to ENUMERATE this vocabulary, it
// moves to its own package rather than being mirrored. `slacksvc` deliberately holds
// no workersvc import (stated twice in slacksvc/gate.go), so the single consumer this
// PRD schedules — M5's Slack line — is precisely the package that could not import
// this home if it ever needed the set rather than the string. And the repo has
// already paid that cost once for exactly this shape: slacksvc/health.go hand-mirrors
// workersvc's reasonPersistFailing, pinned by a drift test whose failure message has
// to tell you to update both. Mirroring is the outcome to avoid; a speculative
// package for a single producer is worse than this comment; so the line is drawn at
// enumeration.

// RateLimitTypeUnknown is what every unrecognised report becomes. It is a real
// member of the stored vocabulary (migration 00091's CHECK admits it), not a NULL:
// "the run was rejected by a window we could not name" and "the run never parked"
// are different facts and a support query must be able to tell them apart.
const RateLimitTypeUnknown = "unknown"

// RateLimitTypeProviderGatewayLimit is the park type of a provider-bound run that hit
// a persistent gateway 429/529 (PRD #4320 M6). It names no subscription window.
const RateLimitTypeProviderGatewayLimit = "provider_gateway_limit"

// rateLimitTypes is the closed set the newest runs_rate_limit_type_check migration
// enforces (00091, widened by 00488): the six members of SDKRateLimitInfo.rateLimitType
// at the pinned @anthropic-ai/claude-agent-sdk (sdk.d.ts), plus RateLimitTypeUnknown and
// RateLimitTypeProviderGatewayLimit.
//
// An SDK pin bump adding a seventh member is the ONE thing that moves this list,
// and it must move 00091 in the same commit — TestRateLimitTypeVocabularyMatchesCheck
// parses the CHECK out of the migration file and compares, so forgetting either
// half reddens at `go test` instead of raising 23514 on a user's run.
var rateLimitTypes = []string{
	"five_hour",
	"seven_day",
	"seven_day_opus",
	"seven_day_sonnet",
	"seven_day_overage_included",
	"overage",
	RateLimitTypeUnknown,
	// PRD #4320 M6: the provider-bound gateway-limit park (migration 00488). The worker
	// reports it when a provider run hits a persistent gateway 429/529.
	RateLimitTypeProviderGatewayLimit,
}

// rateLimitTypeSet is the lookup form. Built once; rateLimitTypes stays the
// declaration so the vocabulary reads as a list in source order.
var rateLimitTypeSet = func() map[string]bool {
	m := make(map[string]bool, len(rateLimitTypes))
	for _, t := range rateLimitTypes {
		m[t] = true
	}
	return m
}()

// AllRateLimitTypes returns the whole vocabulary, in a form a guard can enumerate.
//
// Returns a fresh slice for the same reason autoselect.AllReasons does: a
// package-level var would let one caller's append corrupt every other reader's view
// of a CLOSED set.
func AllRateLimitTypes() []string {
	out := make([]string, len(rateLimitTypes))
	copy(out, rateLimitTypes)
	return out
}

// CoerceRateLimitType maps a worker-reported rate_limit_type onto the stored
// vocabulary.
//
// Absent (nil) stays absent — a report that carried no type must not invent
// "unknown", because a NULL column and an "unknown" column mean different things
// (see RateLimitTypeUnknown). Present-but-unrecognised becomes "unknown", never an
// error: per the design brief's §7.8 constraint, a terminal report is NEVER failed
// on a technicality, mirroring runningStateParams' stated principle rather than
// departing from it.
func CoerceRateLimitType(reported *string) *string {
	if reported == nil {
		return nil
	}
	if rateLimitTypeSet[*reported] {
		return reported
	}
	unknown := RateLimitTypeUnknown
	return &unknown
}

// -------------------------------------------------------------------------
// The park computation (PRD #35 M2, Decisions 4, 5, 6e and 8)
// -------------------------------------------------------------------------

// Jitter bounds for retry_not_before.
//
// 🔴 THIS IS LOAD-BEARING, NOT STAMPEDE-AVOIDANCE GARNISH (ADR-35 D4). It is the
// ONLY mechanism that spreads a promoted wave across a user's credential pool. Do
// not remove it as redundant with the sweeper tick — that reasoning is exactly
// backwards, because PromoteLimitWaitRuns is a SINGLE UPDATE that releases every
// eligible row in one tick. The tick does not stagger anything; it is what makes the
// staggering necessary.
//
// How it composes with the in-flight bias, which is the part that is easy to miss:
// the claim path is ClaimRun → assembleClaim → autoChoice → rank →
// recordRunCredential, so a run that claimed earlier has already RECORDED its pick
// before a later run ranks, and ListAutoSelectCandidates' load counter then sees it.
// Jitter separates the promotions; claims serialize; each pick lands before the next
// ranking reads it. The jitter and the counter are ONE mechanism, not two — which is
// also why the counter must not be widened to count parked runs (see
// deadCredentialReset's note below and ADR-35 D4).
//
// Accepted residual: two promotions closer together than one claim round-trip can
// still converge on the same credential. That race predates this PRD — PRD #111
// accepted it in the in-flight bias' own comment — and D4 makes it likelier by
// correlating promotions. If it fires and the token has real headroom, both runs
// simply run; only if the token is near-empty does the second re-park, costing one
// unit of RUN_LIMIT_MAX_WAITS. IF IT EVER BITES, THE KNOB IS THIS RANGE, NOT THE
// COUNTER. The signal is SweepResult.LimitPromoted > 1 on a single tick, which is
// already reported and needs no new instrumentation.
//
// The floor is non-zero on purpose: it is also the clamp applied when the computed
// stamp lands at or before `now`, so a park can never produce a stamp the very next
// promotion pass already satisfies.
const (
	limitParkJitterMin = 60 * time.Second
	limitParkJitterMax = 180 * time.Second
)

// The EXPONENTIAL fallback schedule used when NOTHING says when the window reopens:
// the worker reported no usable reset, the gauge has none either (or the credential
// is unknown), and no pooled alternative contributes.
//
// WHY A FALLBACK EXISTS AT ALL. The classifier's PRIMARY signal is `terminal_reason`,
// which names the cause outright and carries NO timestamp of its own — so "a limit
// death with no reset" is an ordinary outcome rather than a malformed report, and
// something has to be the base. It is also not a rare corner: on any deployment with
// UZI_USAGE_POLL_INTERVAL=0 nothing refreshes synced_at, so every candidate
// classifies stale, `Measured` is false, and the worker report, the gauge cross-check
// and the pool leg ALL go silent together — this becomes that deployment's usual
// path. (The e2e overlay sets exactly that, so M6 exercises this branch by
// construction.)
//
// 🔴 WHY EXPONENTIAL AND NOT FLAT, WHICH IS THE WHOLE POINT: the error of a doubling
// schedule is RECOVERABLE IN ONE DIRECTION AND FATAL IN THE OTHER, and it errs on the
// recoverable side. If the window actually reopened early, the first resume succeeds
// and the schedule never advances — the pessimism costs nothing. If the window is
// genuinely long, the schedule buys the hours. A FLAT CONSTANT INVERTS EXACTLY THAT:
// free when the guess was pessimistic, fatal when optimistic. Concretely, a flat 15m
// at RUN_LIMIT_MAX_WAITS=5 exhausts the entire budget in ~75 minutes, so a run that
// hit a FIVE-HOUR window — this PRD's headline case — dies inside the first 75
// minutes, which is the exact failure the feature exists to prevent.
//
// The base and the cap are a CONSTANT and not env knobs: this is the answer to "we
// know nothing", and an operator with something to say about their limits has
// RUN_LIMIT_MAX_WAITS and RUN_LIMIT_MAX_PARK to say it with.
const (
	limitParkFallbackBase = 15 * time.Minute
	// The cap does NOT bind at the default budget — the fifth park is exactly 4h — so
	// it constrains nothing today and exists to guard an operator who raises
	// RUN_LIMIT_MAX_WAITS.
	limitParkFallbackCap = 4 * time.Hour
	// limitParkFallbackMaxShift bounds the doubling so it can never overflow
	// time.Duration (an int64 of NANOSECONDS). 15m << 20 is roughly a decade and still
	// fits; the cap is reached at shift 4, so every value at or above this bound is
	// capped anyway and the guard costs nothing. Without it a large priorParks — which
	// is operator-reachable through RUN_LIMIT_MAX_WAITS — shifts past 63 bits and
	// yields a NEGATIVE duration, i.e. a stamp in the past and a park loop.
	limitParkFallbackMaxShift = 20
)

// limitParkFallbackFor returns the fallback wait for a park, given how many times
// this run has ALREADY parked.
//
// 🔴 THE ARGUMENT IS THE PRIOR COUNT, WHICH IS 0 ON THE FIRST PARK, AND THAT IS WHY
// THIS IS A SHIFT BY priorParks RATHER THAN THE PRD'S LITERAL `2^(n−1)`.
// runs.limit_wait_count is incremented by SetRunLimitWait in the same statement as
// the transition, so the value this code sees is the count BEFORE the park — the
// budget guard reads `LimitWaitCount >= MaxWaits` for the same reason. Decision 4's
// exponent is written for a 1-based attempt number; applying it literally to a
// 0-based field yields 2^(-1) and a 7.5-minute first park. Both readings agree that
// the FIRST park waits 15 minutes, which is the invariant to check a change against.
//
//	priorParks:  0     1     2    3    4    5+
//	wait:       15m   30m   1h   2h   4h   4h (capped)
func limitParkFallbackFor(priorParks int32) time.Duration {
	if priorParks <= 0 {
		return limitParkFallbackBase
	}
	if priorParks >= limitParkFallbackMaxShift {
		return limitParkFallbackCap
	}
	d := limitParkFallbackBase << uint(priorParks)
	if d > limitParkFallbackCap {
		return limitParkFallbackCap
	}
	return d
}

// reportedResetBounds brackets a worker-reported limit_resets_at, which arrives as
// epoch MILLISECONDS (the worker normalizes the SDK's unit-less number before
// sending; see agent/src/limit.ts normalizeResetsAt).
//
// The range check is not hygiene, it is the thing that stops the park loop. An
// out-of-range value — zero, negative, a seconds value mistaken for milliseconds, a
// wrapped or overflowed epoch — converts to an instant in 1970 or in the year 50000.
// The first gives retry_not_before <= now, so the very next promotion pass requeues
// the run straight back into the exhausted window, it re-parks, and the cycle burns
// RUN_LIMIT_MAX_WAITS in seconds. The second is caught by the RUN_LIMIT_MAX_PARK
// ceiling, but only after it has been through time.UnixMilli, which is why both ends
// are checked HERE, before conversion, rather than relying on the clamp downstream.
//
// The window is deliberately wide (2001-09-09 to 2100) rather than "near now": this
// is a plausibility filter on the UNIT and the encoding, not a policy on how far out
// a reset may be. That policy is RUN_LIMIT_MAX_PARK's, and keeping the two separate
// is what lets the ceiling be an operator knob while this stays a constant.
const (
	reportedResetMinMs int64 = 1_000_000_000_000 // 2001-09-09; below this it is not milliseconds
	reportedResetMaxMs int64 = 4_102_444_800_000 // 2100-01-01; above this it is not a real reset
)

// validReportedReset converts a worker-reported epoch-millisecond reset, or reports
// that there is none to be had. Absent and implausible collapse to the same answer on
// purpose: both mean "the worker told us nothing usable", and the caller's fallback
// is identical for the two.
func validReportedReset(ms *int64) (time.Time, bool) {
	if ms == nil || *ms < reportedResetMinMs || *ms > reportedResetMaxMs {
		return time.Time{}, false
	}
	return time.UnixMilli(*ms).UTC(), true
}

// limitParkInput is everything the park decision reads. It is a struct rather than
// twelve arguments because the decision is PURE and its test fixtures are built by
// varying one field at a time.
type limitParkInput struct {
	// Harness is authoritative run identity, never worker-reported.
	Harness string
	// WaitOnLimit is the run's own opt-in, read from the row — never from the report.
	WaitOnLimit bool
	// LimitWaitCount is how many times this run has ALREADY parked.
	LimitWaitCount int32
	// DeadSecretID is the credential the run was spending, from runs.anthropic_secret_id.
	// uuid.Nil for a run that predates PRD #111 or whose credential recording failed;
	// NextAvailable refuses that case rather than letting the dead credential vote for
	// its own replacement.
	DeadSecretID uuid.UUID
	// ReportedResetMs and ReportedType are the worker's UNTRUSTED report.
	ReportedResetMs *int64
	ReportedType    *string
	// Candidates is this user's pool as ListAutoSelectCandidates returns it, including
	// the dead credential (which carries the gauge row the Decision 4 cross-check
	// reads). Empty is legal and means "no pool information".
	Candidates []autoselect.Candidate
	// NextClaimMode is effectiveNextClaimMode for the run whose next claim this park
	// precedes (PRD #1247 gap 3): the bind mode that will actually resolve the resumed
	// run's credential — BindModeAuto / BindModePinned / BindModeDefault, or
	// effectiveClaimModeUnknown. It GATES Decision 6e below: only an `auto` next claim
	// can SPEND a pooled alternative, so only it may lower the park to one. A
	// pinned/default/unknown next claim keeps its own reset — lowering it to a token it
	// will not spend just guarantees an immediate re-park (burning RUN_LIMIT_MAX_WAITS).
	NextClaimMode string
	Policy        autoselect.Policy
	MaxWaits      int
	MaxPark       time.Duration
	// Jitter is supplied by the caller so this function has no clock and no
	// randomness of its own, which is what makes every case below assertable.
	Jitter time.Duration
	Now    time.Time
}

// limitParkDecision is the answer: park until RetryNotBefore, or fail with Reason.
//
// LimitResetsAt and RateLimitType are the SANITIZED report and are populated on BOTH
// outcomes — the park stores them on the row, and the failure path uses them to
// compose Reason. They are nil when the worker reported nothing usable.
type limitParkDecision struct {
	Park           bool
	RetryNotBefore time.Time
	LimitResetsAt  *time.Time
	RateLimitType  *string
	Reason         string
}

// decideLimitPark is the WHOLE park policy, and it is pure: no clock, no randomness,
// no database. The caller fetches the candidates, reads the clock, rolls the jitter
// and executes the resulting statement.
//
// # The three ways a park becomes a failure, and why none of them is a REFUSAL
//
// A refusal (0 rows) maps to 409, and the worker treats 409 as "the server already
// moved on" and stops — so a refused report VANISHES: no failure reason, no feed
// line, and the run rots at `running` until RUN_TIMEOUT. Every one of these three is
// therefore a server-side FAIL with a composed reason, delivered as a 200 whose body
// carries status "failed", which the worker can see and act on:
//
//   - the run opted out (WaitOnLimit false). The worker's own opt-out path is to
//     report `failed` directly and is the normal one; this is the guard behind it,
//     for a stale worker or a bug.
//   - the retry budget is spent (LimitWaitCount >= MaxWaits). MaxWaits == 0 is the
//     operator's "never park" switch and lands here on the first limit, which is
//     exactly today's behaviour with a better reason.
//   - the computed stamp is further out than MaxPark. Waiting is not free — a parked
//     run holds its issue's one-active lock and its worker's disk — so past the
//     ceiling, failing honestly beats holding both for weeks.
//
// # Where the base comes from, in order
//
//  1. the worker's reported reset, if it survives validReportedReset;
//  2. cross-checked against the DEAD credential's own gauge row (Decision 4): when
//     that candidate is Measured, take max(worker, gauge) for the window the
//     rate_limit_type names. Both describe the SAME window, so promoting before the
//     later of them guarantees a re-park. The window mapping is what stops `max` from
//     over-delaying by days — a 5-hour limit is never compared against a 7-day
//     rollover;
//  3. lowered to autoselect.NextAvailable's floor when the user has a pooled
//     alternative that is spendable sooner (Decision 6e);
//  4. the EXPONENTIAL fallback (limitParkFallbackFor) when steps 1 and 2 produced
//     nothing and step 3 did not fire — 15m doubling per prior park, capped at 4h.
//
// Then jitter is added and the result is floored at Now+Jitter, so a stamp that would
// land in the past cannot spin the promotion pass.
func decideLimitPark(in limitParkInput) limitParkDecision {
	d := limitParkDecision{RateLimitType: CoerceRateLimitType(in.ReportedType)}
	// provider_gateway_limit belongs to provider-bound runs only (decideProviderLimitPark). A vendor
	// run that reports it is reporting something no vendor window means, so it stores as unknown:
	// otherwise the web would offer the owner a Resume the server refuses for a vendor park.
	if d.RateLimitType != nil && *d.RateLimitType == RateLimitTypeProviderGatewayLimit {
		unknown := RateLimitTypeUnknown
		d.RateLimitType = &unknown
	}
	if reset, ok := validReportedReset(in.ReportedResetMs); ok {
		d.LimitResetsAt = &reset
	}

	if !in.WaitOnLimit {
		d.Reason = limitFailureReason(in.Harness, d.RateLimitType, d.LimitResetsAt, "")
		return d
	}
	if int(in.LimitWaitCount) >= in.MaxWaits {
		d.Reason = limitFailureReason(in.Harness, d.RateLimitType, d.LimitResetsAt,
			fmt.Sprintf("usage-limit retry budget exhausted after %d attempt(s)", in.LimitWaitCount))
		return d
	}

	base, haveBase := in.Now, false
	if d.LimitResetsAt != nil {
		base, haveBase = *d.LimitResetsAt, true
	}
	if gauge, ok := deadCredentialReset(in.Candidates, in.DeadSecretID, in.Policy, d.RateLimitType, in.Now); ok {
		if !haveBase || gauge.After(base) {
			base, haveBase = gauge, true
		}
	}
	// Decision 6e, gated by the effective next-claim mode (PRD #1247 gap 3). Only ever
	// LOWERS the base — a pooled alternative cannot make the wait longer, and
	// NextAvailable's own contract is a floor on "something is spendable", not a
	// promise. But it fires ONLY when the next claim resolves through the `auto`
	// selector: a pinned, default or unknown next claim would ignore the pooled
	// alternative and re-park on the same credential, so lowering the base for it just
	// guarantees an immediate re-park. Steps 1-2 (or the exponential fallback) stand for
	// those modes.
	if in.NextClaimMode == BindModeAuto {
		if alt, ok := autoselect.NextAvailable(in.Candidates, in.DeadSecretID, in.Policy, in.Now); ok {
			if !haveBase || alt.Before(base) {
				base, haveBase = alt, true
			}
		}
	}
	if !haveBase {
		base = in.Now.Add(limitParkFallbackFor(in.LimitWaitCount))
	}

	retry := base.Add(in.Jitter)
	// The floor. A reset already in the past is not an error to reject — it is a
	// window that reopened while the report was in flight, and the right answer is
	// "retry shortly", not "fail the run".
	if floor := in.Now.Add(in.Jitter); !retry.After(floor) {
		retry = floor
	}
	if retry.Sub(in.Now) > in.MaxPark {
		d.Reason = limitFailureReason(in.Harness, d.RateLimitType, d.LimitResetsAt,
			fmt.Sprintf("the window reopens further out than the %s maximum park", in.MaxPark))
		return d
	}

	d.Park, d.RetryNotBefore = true, retry
	return d
}

// deadCredentialReset is the Decision 4 cross-check: the DEAD credential's own gauge
// reading of the window that rejected the run.
//
// It reads the row ListAutoSelectCandidates already returned, so there is no second
// fetch. Only a MEASURED candidate contributes — Measured implies fresh and both
// windows present, which is precisely the condition under which the gauge is worth
// believing against the worker's report.
//
// The window mapping is the load-bearing half. seven_day_opus, seven_day_sonnet and
// seven_day_overage_included are all seven-day windows under different names, so they
// map to the same column. `overage` and `unknown` have NO gauge column at all
// (anthropic_rate_limits stores the five-hour and seven-day windows only), and they
// return false rather than falling back to some other window: cross-checking a
// 5-hour reading against an overage rejection would produce a confidently wrong
// answer, which is worse than no cross-check.
func deadCredentialReset(cands []autoselect.Candidate, dead uuid.UUID, p autoselect.Policy, rateLimitType *string, now time.Time) (time.Time, bool) {
	if dead == uuid.Nil || rateLimitType == nil {
		return time.Time{}, false
	}
	for _, c := range cands {
		if c.SecretID != dead {
			continue
		}
		if !autoselect.Classify(c, p, now).Measured {
			return time.Time{}, false
		}
		var col *time.Time
		switch limitWindowFor(rateLimitType) {
		case windowFiveHour:
			col = c.FiveResetsAt
		case windowSevenDay:
			col = c.SevenResetsAt
		default: // overage, unknown, nil — no gauge column names this window
			return time.Time{}, false
		}
		if col == nil {
			return time.Time{}, false
		}
		return *col, true
	}
	return time.Time{}, false
}

// limitWindow names the gauge window a rate_limit_type maps to. The four seven-day
// spellings collapse to one window (they are the same underlying window under
// different names); `overage`, `unknown` and nil map to windowNone because
// anthropic_rate_limits stores only the five-hour and seven-day windows and no column
// names those.
type limitWindow int

const (
	windowNone limitWindow = iota
	windowFiveHour
	windowSevenDay
)

// limitWindowFor is the ONE window mapping, shared by deadCredentialReset (the park's
// cross-check) and setLimitWait's park-time gauge write (PRD #217 M1). They MUST stay
// in lockstep — a divergence would let the write mark down a different window than the
// cross-check reads back — so the mapping lives here rather than being copied into
// both switches.
func limitWindowFor(rateLimitType *string) limitWindow {
	if rateLimitType == nil {
		return windowNone
	}
	switch *rateLimitType {
	case "five_hour":
		return windowFiveHour
	case "seven_day", "seven_day_opus", "seven_day_sonnet", "seven_day_overage_included":
		return windowSevenDay
	default: // overage, unknown — no gauge column names this window
		return windowNone
	}
}

// limitFailureReason composes Decision 8's sentence SERVER-SIDE, from the allowlisted
// enum and the validated timestamp.
//
// 🔴 THE WORKER MUST NOT COMPOSE THIS. If it did, the enum would live worker-side and
// receive only sanitizeFailureReason (stripNUL plus a rune cap), and the Success
// Criterion "a compromised worker cannot smuggle a non-enum rate_limit_type past the
// server" would be false on exactly the path that renders it to a human. One
// allowlist, both the park path and the failed path.
//
// Each part is omitted rather than defaulted when it is unknown, so the sentence
// never claims a fact the server does not have: no type means no parenthetical, no
// reset means no "resets at" clause.
func limitFailureReason(harness string, rateLimitType *string, resetsAt *time.Time, detail string) string {
	if rateLimitType != nil && *rateLimitType == RateLimitTypeProviderGatewayLimit {
		// A provider gateway has no vendor usage window and no reset time: name the gateway, not Anthropic.
		if detail != "" {
			return providerGatewayLimitReason + "; " + detail
		}
		return providerGatewayLimitReason
	}
	s := "Anthropic usage limit"
	if harness == "codex" {
		s = "Codex usage limit"
	}
	if rateLimitType != nil {
		s += " (" + *rateLimitType + ")"
	}
	s += " reached"
	if resetsAt != nil {
		s += "; resets at " + resetsAt.UTC().Format(time.RFC3339)
	}
	if detail != "" {
		s += "; " + detail
	}
	return s
}

// The provider gateway-limit schedule (PRD #4320 module 5, D11). A provider-bound run that hits a
// persistent gateway 429/529 has no subscription window and no reset time, so the park does not
// invent one: it waits a fixed capped backoff keyed on runs.model_provider_limit_streak (the number
// of gateway parks since the owner last resumed the run), read BEFORE this park's increment:
//
//	streak before:  0     1     2     3+
//	retry in:       1m    5m    15m   never (the owner Resumes or Cancels)
//
// There is deliberately NO jitter: the jitter on a vendor park spreads a promoted wave across one
// user's credential pool, and a provider run has no pool. limit_wait_count still bumps in
// SetRunLimitWait (history), but RUN_LIMIT_MAX_WAITS and RUN_LIMIT_MAX_PARK do not apply: the fourth
// park is an indefinite owner wait BY DESIGN, and failing the run at the budget or ceiling would
// discard the work the owner is being asked to resume.
var providerGatewayLimitBackoff = [...]time.Duration{1 * time.Minute, 5 * time.Minute, 15 * time.Minute}

// providerGatewayRetryNotBefore returns the park's retry_not_before for a run whose streak is
// streakBefore, or the zero value and false when the park waits for the owner.
func providerGatewayRetryNotBefore(streakBefore int32, now time.Time) (time.Time, bool) {
	if streakBefore < 0 || int(streakBefore) >= len(providerGatewayLimitBackoff) {
		return time.Time{}, false
	}
	return now.Add(providerGatewayLimitBackoff[streakBefore]), true
}

// providerGatewayLimitReason is the failure sentence of a provider run that hit a gateway limit
// without waiting: composed by decideProviderLimitPark and, for a `failed` report carrying the
// provider_gateway_limit type, by limitFailureReason (the opt-out arrives through either).
const providerGatewayLimitReason = "Provider gateway rate limit reached; this run is not set to wait on rate limits"

// decideProviderLimitPark is the whole policy for a provider-bound run's limit report. Pure.
//
// The reported rate_limit_type and reset are IGNORED, not merely sanitized: a provider run has no
// vendor window, so whatever the worker sent (a vendor-style type from a gateway that proxies one, or
// nothing) is recorded as provider_gateway_limit with no resets_at. Only the run's own opt-out
// (WaitOnLimit false) fails it, with the same server-composed failure the vendor path uses.
// RetryNotBefore is the zero value when the park waits for the owner; callers store it as NULL.
func decideProviderLimitPark(waitOnLimit bool, streakBefore int32, now time.Time) limitParkDecision {
	t := RateLimitTypeProviderGatewayLimit
	d := limitParkDecision{RateLimitType: &t}
	if !waitOnLimit {
		d.Reason = providerGatewayLimitReason
		return d
	}
	d.Park = true
	d.RetryNotBefore, _ = providerGatewayRetryNotBefore(streakBefore, now)
	return d
}

// limitParkJitter rolls one jitter value. The ONLY nondeterminism in the park path,
// isolated to this call so decideLimitPark stays pure and every case in its test is
// an exact-value assertion rather than a range check.
//
// math/rand rather than crypto/rand deliberately: this is stampede avoidance, not a
// secret. An attacker who could predict it would learn when their own run resumes.
func limitParkJitter() time.Duration {
	return limitParkJitterMin + time.Duration(rand.Int63n(int64(limitParkJitterMax-limitParkJitterMin+1))) //nolint:gosec // G404: retry jitter spreads promotion waves; not a security token
}

// setLimitWait is SetState's `limit_wait` arm: the impure half of the park.
//
// It returns the row count SetState maps to `applied`, and it NEVER returns an
// applied=false for a policy decision. That distinction is the whole reason this
// function exists rather than the SQL being called inline:
//
//	0 rows  the SQL guard refused (not `running`, wrong worker, a judge run, or a
//	        re-delivery). SetState maps that to 409, which the worker treats as
//	        "the server already moved on" and stops. Correct for those causes: the
//	        run really did move, and the worker's cleanup carve-out keys off the
//	        RETURNED STATUS, so a 409 carrying anything other than "limit_wait"
//	        makes it clean up rather than leak.
//	1 row   either the park landed, or the run was FAILED here on purpose. Both are
//	        200s carrying the resulting status, which is what lets the worker tell
//	        "parked, keep the disk" from "failed, clean up" — the discrimination an
//	        `applied`-keyed branch would get wrong on the three most common causes.
//
// 🔴 THE OPT-OUT COERCION IS THE POINT, NOT A NICETY. If a worker reports
// limit_wait for a run with wait_on_limit=false (a stale worker, a bug), refusing it
// would produce 0 rows → 409 → the worker treats it as success and exits, and the
// park VANISHES: no failure reason, no feed line, and the run rots at `running`
// until RUN_TIMEOUT fails it with something misleading. So the report is coerced to
// a server-composed failure instead of refused. Same branch point as the budget cap.
func (s *Service) setLimitWait(ctx context.Context, run store.Run, wkr store.Worker, req StateRequest, sessionID pgtype.Text) (int64, error) {
	locked, current, tx, err := s.beginClaimMutation(ctx, wkr, run.ID, req.ClaimGeneration)
	if err != nil {
		return 0, err
	}
	if tx != nil {
		defer func() { _ = tx.Rollback(ctx) }()
	}
	rows, err := locked.setLimitWaitLocked(ctx, current, wkr, req, sessionID)
	if err != nil {
		return 0, err
	}
	if tx != nil {
		if err := tx.Commit(ctx); err != nil {
			return 0, err
		}
	}
	return rows, nil
}

func (s *Service) setLimitWaitLocked(ctx context.Context, run store.Run, wkr store.Worker, req StateRequest, sessionID pgtype.Text) (int64, error) {
	// PRD #4320 module 5: a provider-bound run never reads or writes a vendor pool. It skips the
	// candidate fetch, the exhausted-window gauge write and the pooled-alternative lowering, and
	// parks on the fixed gateway schedule instead. A vendor run takes the unchanged path below.
	providerBound := run.ModelProviderKeyMode.Valid
	var d limitParkDecision
	dead := uuid.Nil
	if providerBound {
		d = decideProviderLimitPark(run.WaitOnLimit, run.ModelProviderLimitStreak, s.now())
	} else {
		var err error
		d, dead, err = s.decideVendorLimitPark(ctx, run, wkr, req)
		if err != nil {
			return 0, err
		}
	}

	if !d.Park {
		rows, err := s.q.SetRunFailed(ctx, store.SetRunFailedParams{
			FailureReason: pgconv.TextOrNull(d.Reason),
			// PRD #69 M7a: this failure is definitionally rate-limit-caused — the run hit
			// a provider usage limit and decided NOT to park (opt-out, or the wait budget
			// is spent). Stamp the class as a server-side literal rather than trusting the
			// worker's fail_origin, since the server owns the fact that this is the limit path.
			FailOrigin: pgconv.TextOrNull("rate_limited"),
			SessionID:  sessionID,
			ID:         run.ID,
			WorkerID:   pgconv.UUID(wkr.ID),
			// PRD #1247 M5a-1 rework (m6): limit_wait skips the outer FOR UPDATE fence, so fence
			// this fail per-query on the reported generation (nil-guarded internally by Int8Ptr).
			// A late gen-G opt-out cannot fail a run already released (claim_released_at set) or
			// reclaimed to G+1 by the same worker; matches the SetRunLimitWait fence below.
			ClaimGeneration: pgconv.Int8Ptr(req.ClaimGeneration),
			// Like the failed report arm, a late opt-out cannot end a publication auth hold.
			RefusePublicationAuthHold: pgtype.Bool{Bool: true, Valid: true},
			// Issue #5233: nor can it end an interactive task that the owner's Extend left queued
			// at its planning-wall marker (the paused wall park is already refused in SQL).
			RefusePlanningWallQueued: pgtype.Bool{Bool: true, Valid: true},
		})
		if err != nil {
			return rows, err
		}
		// PRD #634 follow-up (issue #640 P2): a rate-limit opt-out is a terminal failure of
		// the run; if it carried a scope directive, settle the pending scope audit row
		// 'declined' so it does not render "active" forever. Best-effort (must never fail the
		// terminal transition) and guarded on the run carrying a directive (a 0-row no-op
		// otherwise) and on the transition actually applying (rows > 0).
		if rows > 0 && run.ScopeCeiling.Valid {
			if _, setErr := s.q.SettleScopeInputDisposition(ctx, store.SettleScopeInputDispositionParams{
				RunID:       run.ID,
				Disposition: pgconv.TextOrNull("declined"),
			}); setErr != nil {
				slog.Warn("settle scope input disposition (rate-limit opt-out)", "run", run.ID, "error", setErr)
			}
		}
		return rows, nil
	}

	// PARK: record the dead credential's exhausted window in the gauge (PRD #217 M1,
	// D1) so every subsequent claim, for every run, sees the exhaustion through the one
	// classifier (autoselect.Classify) with no new concept. The window is mapped from
	// the COERCED type d.RateLimitType via limitWindowFor — the SAME mapping
	// deadCredentialReset uses above, so `overage`/`unknown`/nil write nothing by
	// construction and the two cannot drift.
	//
	// UPDATE-only, so a zero-row result is success (a token never polled has no gauge
	// row, D7). A write error is surfaced like the surrounding DB errors rather than
	// swallowed: the park has already been DECIDED from candidates fetched at the top of
	// this function (before decideLimitPark), so this write cannot perturb that decision
	// and failing the whole report — which the worker then retries — is consistent with
	// how this path handles a DB failure. It runs before SetRunLimitWait, whose returned
	// row count remains this function's return value.
	if !providerBound && run.AnthropicSecretID.Valid {
		switch limitWindowFor(d.RateLimitType) {
		case windowFiveHour:
			if _, err := s.q.MarkFiveHourExhausted(ctx, dead); err != nil {
				return 0, fmt.Errorf("mark five-hour exhausted: %w", err)
			}
		case windowSevenDay:
			if _, err := s.q.MarkSevenDayExhausted(ctx, dead); err != nil {
				return 0, fmt.Errorf("mark seven-day exhausted: %w", err)
			}
		}
	}

	// A zero RetryNotBefore is the provider owner-wait row (streak 3+): store NULL, which the
	// sweeper's `retry_not_before <= now` promotion can never match.
	retryNotBefore := pgconv.Time(d.RetryNotBefore)
	if d.RetryNotBefore.IsZero() {
		retryNotBefore = pgtype.Timestamptz{}
	}
	limitDeadSecret := run.AnthropicSecretID
	if providerBound {
		limitDeadSecret = pgtype.UUID{}
	}
	return s.q.SetRunLimitWait(ctx, store.SetRunLimitWaitParams{
		ID:             run.ID,
		WorkerID:       pgconv.UUID(wkr.ID),
		LimitResetsAt:  pgconv.TimePtr(d.LimitResetsAt),
		RateLimitType:  pgconv.TextPtr(d.RateLimitType),
		RetryNotBefore: retryNotBefore,
		// PRD #1247 M5a-1 rework (reviewer NB1): thread the reported generation to the per-query
		// fence. A capability worker stamps it; a stale/reclaimed old flight's park matches 0 rows
		// and cannot clobber the reclaiming run. The outer locked claim guard permits nil
		// only for unreconciled legacy runs.
		ClaimGeneration: pgconv.Int8Ptr(req.ClaimGeneration),
		// PRD #217 M2: record the credential this run was spending so its NEXT claim
		// excludes it (runs.limit_dead_secret_id). Passed straight through from the run
		// row — an invalid/NULL AnthropicSecretID writes NULL, i.e. no exclusion, which
		// is the honest answer for a run that never recorded a credential.
		LimitDeadSecretID: limitDeadSecret,
		SessionID:         sessionID,
	})
}

// decideVendorLimitPark is the vendor (non-provider) half of setLimitWaitLocked: the pool read and
// the pure decision. dead is the credential the run was spending, uuid.Nil when none was recorded.
func (s *Service) decideVendorLimitPark(ctx context.Context, run store.Run, wkr store.Worker, req StateRequest) (limitParkDecision, uuid.UUID, error) {
	// The candidate pool is fetched ONLY when the run names the credential it was
	// spending. Without that id there is nothing to exclude, and NextAvailable would
	// have to be trusted not to let the dead credential vote for its own replacement
	// — a query saved is beside the point; this is the correctness half.
	var cands []autoselect.Candidate
	dead := uuid.Nil
	if run.AnthropicSecretID.Valid {
		dead = uuid.UUID(run.AnthropicSecretID.Bytes)
		rows, err := s.q.ListAutoSelectCandidates(ctx, run.UserID)
		if err != nil {
			return limitParkDecision{}, uuid.Nil, fmt.Errorf("auto-select candidates: %w", err)
		}
		cands = make([]autoselect.Candidate, 0, len(rows))
		for _, row := range rows {
			cands = append(cands, autoselectrow.FromCandidateRow(row))
		}
	}

	// The effective next-claim mode gates Decision 6e (PRD #1247 gap 3): only an `auto`
	// resume can spend a pooled alternative, so only it may lower the park to one. The
	// reporting worker `wkr` IS this run's recorded worker (it holds the running claim),
	// so it is the right row for effectiveNextClaimMode's worker rung. ownerJudgeMode is
	// consulted only for a self_improve run (which follows the owner's judge binding);
	// every other kind passes "" without a read.
	ownerJudgeMode := ""
	if run.Kind == runkind.SelfImprove {
		m, err := s.ownerJudgeBindMode(ctx, run.UserID)
		if err != nil {
			return limitParkDecision{}, uuid.Nil, err
		}
		ownerJudgeMode = m
	}

	d := decideLimitPark(limitParkInput{
		Harness:         run.Harness,
		WaitOnLimit:     run.WaitOnLimit,
		LimitWaitCount:  run.LimitWaitCount,
		DeadSecretID:    dead,
		ReportedResetMs: req.LimitResetsAt,
		ReportedType:    req.RateLimitType,
		Candidates:      cands,
		NextClaimMode:   effectiveNextClaimMode(run, ownerJudgeMode, wkr),
		Policy:          s.p.Autoselect,
		MaxWaits:        s.p.RunLimitMaxWaits,
		MaxPark:         s.p.RunLimitMaxPark,
		Jitter:          limitParkJitter(),
		Now:             s.now(),
	})
	return d, dead, nil
}

// limitAwareFailureReason is the `failed` arm's half of the same rule (§7.8): a
// worker that opts out of parking reports `failed` directly and sends the structured
// limit fields alongside, and the server composes the sentence from its own enum.
//
// Two constraints, both deliberate:
//   - a terminal report is NEVER failed on a technicality. An unrecognised type
//     coerces to "unknown"; an implausible timestamp is dropped. Neither rejects the
//     report.
//   - the replacement fires ONLY when the fields are present. Absent, this falls
//     straight through to sanitizeFailureReason and no other failure path in the
//     product changes behaviour.
func limitAwareFailureReason(harness string, req StateRequest) pgtype.Text {
	if req.RateLimitType == nil && req.LimitResetsAt == nil {
		return sanitizeFailureReason(req.FailureReason)
	}
	var resetsAt *time.Time
	if t, ok := validReportedReset(req.LimitResetsAt); ok {
		resetsAt = &t
	}
	return pgconv.TextOrNull(limitFailureReason(harness, CoerceRateLimitType(req.RateLimitType), resetsAt, ""))
}

// providerJudgeGatewayLimitReason is the failure sentence of a provider-bound judge that reports a
// limit: a judge never parks or waits, so it fails terminally with the limit recorded (PRD #4322 D-G).
const providerJudgeGatewayLimitReason = "Provider gateway rate limit reached; a provider judge does not wait on rate limits"

// providerJobGatewayLimitReason is the same for a provider-bound job (PRD #4322 M1b): a job never
// parks or waits (PRD #1908 D-E), so a reported limit fails it terminally with this sentence.
const providerJobGatewayLimitReason = "Provider gateway rate limit reached; a provider job does not wait on rate limits"

// failedReportReason is the `failed` arm's failure reason. A provider-bound JUDGE or JOB that reports any
// limit fact has its report coerced to the provider gateway limit with no reset (whatever type or reset
// the worker sent is ignored, as decideProviderLimitPark ignores them for a provider run), so the
// recorded text never claims a vendor window. Every other run, an ordinary provider run and a vendor
// judge or job included, takes limitAwareFailureReason unchanged; a provider judge or job report
// without limit facts stays on that plain path too.
func failedReportReason(owned store.Run, req StateRequest) pgtype.Text {
	if providerBoundRun(owned) && (req.RateLimitType != nil || req.LimitResetsAt != nil) {
		switch owned.Kind {
		case runkind.Judge:
			return pgconv.TextOrNull(providerJudgeGatewayLimitReason)
		case runkind.Job:
			return pgconv.TextOrNull(providerJobGatewayLimitReason)
		}
	}
	return limitAwareFailureReason(owned.Harness, req)
}

// resolveWaitOnLimit answers "does THIS new run park on a usage limit" (PRD #35
// Decision 7): the caller's explicit choice when it made one, else the owner's
// users.wait_on_limit default.
//
// It lives in the SERVICE layer rather than as a SQL DEFAULT because the defaulting
// has to be visible at every creation site. A DEFAULT clause would make a creation
// path added later silently opt its users out with nothing going red — and note that
// Go does NOT save you here either: sqlc's params are a struct literal, so an
// unstamped call site compiles and yields false. Measured while wiring this: adding
// the column and regenerating left `go build ./...` green with all three call sites
// unstamped. The real guard is a per-path test, and there is one.
//
// A FAILED USER LOOKUP RESOLVES TO false, NOT AN ERROR, and the direction matters:
// false is today's behaviour exactly (the run fails on a limit, now with a better
// reason), whereas failing the creation would turn a preference lookup into a run
// that never exists. A user row is also always present here — every creation path
// has already proven ownership of a repo or an issue by this point — so this is the
// fallback for a torn read, not a routine branch.
func (s *Service) resolveWaitOnLimit(ctx context.Context, userID uuid.UUID, requested *bool) bool {
	if requested != nil {
		return *requested
	}
	u, err := s.q.GetUserByID(ctx, userID)
	if err != nil {
		return false
	}
	return u.WaitOnLimit
}
