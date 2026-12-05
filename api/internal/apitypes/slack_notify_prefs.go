package apitypes

// Slack notification preference wire types (PRD #4849, #4850). Each owner chooses, per
// informational event class, whether uzi pings them in Slack or only updates the live run card,
// and may set quiet hours during which pingable events wait for one "While you were away" summary.
// No saved row means every class pings and no quiet hours, which is the behaviour before
// preferences existed.

// The values a Slack notification class can take. Outcome, Progress and Health accept
// SlackNotifyPing and SlackNotifyCardOnly. Automation accepts SlackNotifyPing, SlackNotifyOff and
// SlackNotifyDigestOnly (automation updates are held for the daily digest; the store CHECK requires a
// digest time to be set while it is chosen, #4850 M2).
const (
	SlackNotifyPing       = "ping"
	SlackNotifyCardOnly   = "card_only"
	SlackNotifyOff        = "off"
	SlackNotifyDigestOnly = "digest_only"
)

// Where the time zone behind the quiet window came from (SlackNotifyPrefsDTO.TZSource): the zone
// Slack reported for the linked member, or UTC because Slack reported none (missing, invalid, not
// yet fetched, or fetched for a different Slack member). SlackTZSourceUTCFallback is also returned
// when the zone could not be read: a PUT whose save committed answers 200 with the saved
// preferences and the UTC fallback if its follow-up read fails. A client's "using UTC" line is
// therefore a best-effort description, not proof that Slack reported no zone.
const (
	SlackTZSourceSlack       = "slack"
	SlackTZSourceUTCFallback = "utc_fallback"
)

// SlackNotifyPrefsDTO is the body of GET and PUT /api/me/slack/prefs: the owner's choice for
// each configurable event class, their quiet hours and the zone those hours are read in. The
// classes no preference holds back (owner-action holds and account notices) have no field.
//
// QuietStart and QuietEnd are "HH:MM" wall-clock times in the owner's zone, both set or both ""
// (quiet hours off); the window may cross midnight. DecisionsRespectQuiet lets plan and question
// cards wait for the window to end too. ShowRunDetails (default false) makes active live run cards
// show the detailed view; unless it is true they stay compact. Terminal cards are unchanged. TZ and TZSource are read-only: the IANA zone the times are
// read in ("UTC" when TZSource is SlackTZSourceUTCFallback) and where it came from.
//
// DigestAt is the daily digest time, an "HH:MM" wall-clock time in the owner's zone, or nil (JSON
// null) when the digest is off. The key is always present in a response from this server; a client
// reading an older server sees it absent, which is not the same as off: the CLI prints no digest
// line and the web hides the digest row. It is set in a PUT with the same
// "HH:MM" form, cleared with null or "", and kept by omitting the key.
type SlackNotifyPrefsDTO struct {
	Outcome               string  `json:"outcome"`
	Progress              string  `json:"progress"`
	Health                string  `json:"health"`
	Automation            string  `json:"automation"`
	QuietStart            string  `json:"quiet_start"`
	QuietEnd              string  `json:"quiet_end"`
	DecisionsRespectQuiet bool    `json:"decisions_respect_quiet"`
	DigestAt              *string `json:"digest_at"`
	ShowRunDetails        bool    `json:"show_run_details"`
	TZ                    string  `json:"tz"`
	TZSource              string  `json:"tz_source"`
}

// DefaultSlackNotifyPrefs is what an owner with no saved preferences gets: every class pings, no
// quiet hours, and the UTC fallback zone (the handler overwrites the zone from the owner's Slack
// link when there is one).
func DefaultSlackNotifyPrefs() SlackNotifyPrefsDTO {
	return SlackNotifyPrefsDTO{
		Outcome:    SlackNotifyPing,
		Progress:   SlackNotifyPing,
		Health:     SlackNotifyPing,
		Automation: SlackNotifyPing,
		TZ:         "UTC",
		TZSource:   SlackTZSourceUTCFallback,
	}
}
