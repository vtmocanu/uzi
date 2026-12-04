package slacksvc

import (
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Event classes for Slack notification preferences (PRD #4849). Every post the notifier makes
// belongs to one class; the owner's choice for the configurable classes (outcome, progress,
// health, automation) decides whether a post pings or is held back. The functions here are pure
// classifiers: they read the same facts the renderers read and decide nothing about delivery.
//
// The producer audit that this file implements is the table in PRD #4849
// ("Event classes"). notifyclass_test.go pins one row per producer; notifyclass_kinds_test.go
// pins that every notifications.kind published in the tree is accounted for; and
// notifyclass_sites_test.go pins that every Post/PostBlocks call site in this package is either
// classified or deliberately exempt.

// notifyClass is the preference class of one Slack post.
type notifyClass int

const (
	// classDecision is a plan or question card: an owner decision is needed. No preference holds
	// it back; quiet hours defer it only when the owner opted decisions in (PRD #4850).
	classDecision notifyClass = iota
	// classAttention is anything an owner must act on (a hold, a pause that does not clear
	// itself) or must read (a terminal reply carrying a cross-check advisory). No preference holds
	// it back; quiet hours can defer it (PRD #4850).
	classAttention
	// classOutcome is a terminal thread reply without an advisory. Configurable.
	classOutcome
	// classProgress is milestone lines and self-resuming pause and resume lines. Configurable.
	classProgress
	// classHealth is a run-health nudge. Configurable.
	classHealth
	// classAutomation is an automation notification (see automationKinds). Configurable.
	classAutomation
	// classAccount is everything else addressed to the owner as an account notice, including
	// every kind the map does not know. No preference holds it back and quiet hours never defer it.
	classAccount
)

// String names the class for logs and test output.
func (c notifyClass) String() string {
	switch c {
	case classDecision:
		return "decision"
	case classAttention:
		return "attention"
	case classOutcome:
		return "outcome"
	case classProgress:
		return "progress"
	case classHealth:
		return "health"
	case classAutomation:
		return "automation"
	case classAccount:
		return "account"
	default:
		return "unknown"
	}
}

// automationKinds is the whole set of notifications.kind values that classify as automation, in
// one map. The producers are: schedule_error (schedsvc/scheduler.go), selfimprove_skipped
// (schedsvc/self_improve.go), ci_autofix_halted (poller/ci_autofix.go), mr_rework_halted
// (poller/mr_review_watch.go) and judge_review (handler/judge_worker.go). Those producers keep
// their kind as an unexported constant or a literal in a package slacksvc does not import, so the
// literals are repeated here; notifyclass_kinds_test.go fails if a producer's kind drifts from
// this set or from its fixture.
var automationKinds = map[string]struct{}{
	"schedule_error":      {},
	"selfimprove_skipped": {},
	"ci_autofix_halted":   {},
	"mr_rework_halted":    {},
	"judge_review":        {},
}

// classOfKind classifies a notifications.kind. The automation kinds are automation; every other
// kind, the empty kind and a kind this version has never heard of is account, which posts
// (loud, today's behaviour), never Off and never deferred by quiet hours.
func classOfKind(kind string) notifyClass {
	if _, ok := automationKinds[kind]; ok {
		return classAutomation
	}
	return classAccount
}

// classOfTerminal classifies a terminal thread reply (renderThreadBlocks: completed, failed
// including needs-landing, cancelled, and plan_rejected via slackHumanStopReason). A scope-capped
// completion is attention (D-l); a completion that carries the code cross-check advisory is
// attention (#3813), and so is a completion whose advisory could not be read, since the reader
// cannot tell the absent advisory from a check that failed. Every other terminal reply is outcome.
//
// advisory is the text codeCrossCheckAdvisoryErr returned and advisoryErr reports that read
// failing; both are ignored for a status other than completed, matching where the advisory is
// attached.
func classOfTerminal(rc store.GetSlackRunContextRow, advisory string, advisoryErr bool) notifyClass {
	switch slackHumanStopReason(rc) {
	case "cancelled", "plan_rejected":
		return classOutcome
	}
	if rc.Status != "completed" {
		return classOutcome
	}
	if rc.StopKind.Valid && rc.StopKind.String == "scope_capped" {
		return classAttention
	}
	if advisory != "" || advisoryErr {
		return classAttention
	}
	return classOutcome
}

// classOfParkReply classifies the non-terminal thread arms of renderThreadBlocks and
// publicationThreadBlocks.
//
//   - A publication park (pp non-nil) is attention when it is an owner hold and progress when it
//     is a timed wait that retries on its own.
//   - limit_wait is attention when the owner must act: a provider gateway park with no retry time
//     (D-f), or a park carrying a weekly-limit block (weeklyLimitSuffix, D-h). Any other
//     limit_wait resumes by itself and is progress.
//   - paused is attention in every arm: iteration hold, provider hold, weekly reserve, and the
//     generic pause (D-a).
//
// Any other status has no thread reply today; it classifies as attention so a future arm that is
// not classified here posts rather than silently vanishes.
func classOfParkReply(rc store.GetSlackRunContextRow, pp *publicationPark, wl *apitypes.WeeklyLimitDTO) notifyClass {
	if pp != nil {
		if pp.hold {
			return classAttention
		}
		return classProgress
	}
	switch rc.Status {
	case "limit_wait":
		if providerGatewayPark(rc) && !rc.RetryNotBefore.Valid {
			return classAttention
		}
		if weeklyLimitSuffix(wl, "") != "" {
			return classAttention
		}
		return classProgress
	case "paused":
		return classAttention
	default:
		return classAttention
	}
}

// classOfResume classifies a resume line (handleLimitResume). A resume that names a credential
// switch is attention (D-n): the owner changed or was moved to another credential and should see
// which. Every other resume is progress (D-b).
func classOfResume(switchedTo string) notifyClass {
	if switchedTo != "" {
		return classAttention
	}
	return classProgress
}

// The fixed classes of the remaining thread producers.
const (
	// classOfMilestone is the class of a milestone line (handleMilestone).
	classOfMilestone = classProgress
	// classOfHealthNudge is the class of a health nudge (handleHealth).
	classOfHealthNudge = classHealth
	// classOfGate is the class of the plan body and gate card (handleGate).
	classOfGate = classDecision
	// classOfQuestion is the class of the question card (handleQuestion).
	classOfQuestion = classDecision
)

// notifyPrefs is an owner's choice for each configurable class, as the apitypes.SlackNotify*
// values. The classes no preference holds back have no field.
type notifyPrefs struct {
	outcome    string
	progress   string
	health     string
	automation string
}

// defaultNotifyPrefs is what an owner with nothing saved gets: every class pings, which is what
// the notifier did before preferences existed.
func defaultNotifyPrefs() notifyPrefs {
	d := apitypes.DefaultSlackNotifyPrefs()
	return notifyPrefs{outcome: d.Outcome, progress: d.Progress, health: d.Health, automation: d.Automation}
}
