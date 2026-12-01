package apitypes

// Slack notification preference wire types (PRD #4849). Each owner chooses, per informational
// event class, whether uzi pings them in Slack or only updates the live run card. No saved row
// means every class pings, which is the behaviour before preferences existed.

// The values a Slack notification class can take. Outcome, Progress and Health accept
// SlackNotifyPing and SlackNotifyCardOnly. Automation accepts SlackNotifyPing and SlackNotifyOff;
// SlackNotifyDigestOnly is admitted by the store CHECK for the digest work (#4850) but the API
// refuses it until then.
const (
	SlackNotifyPing       = "ping"
	SlackNotifyCardOnly   = "card_only"
	SlackNotifyOff        = "off"
	SlackNotifyDigestOnly = "digest_only"
)

// SlackNotifyPrefsDTO is the body of GET and PUT /api/me/slack/prefs: the owner's choice for
// each configurable event class. The classes that always post (decisions, owner-action holds
// and account notices) have no field.
type SlackNotifyPrefsDTO struct {
	Outcome    string `json:"outcome"`
	Progress   string `json:"progress"`
	Health     string `json:"health"`
	Automation string `json:"automation"`
}

// DefaultSlackNotifyPrefs is what an owner with no saved preferences gets: every class pings.
func DefaultSlackNotifyPrefs() SlackNotifyPrefsDTO {
	return SlackNotifyPrefsDTO{
		Outcome:    SlackNotifyPing,
		Progress:   SlackNotifyPing,
		Health:     SlackNotifyPing,
		Automation: SlackNotifyPing,
	}
}
